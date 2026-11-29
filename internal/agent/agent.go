// Package agent is the host side of the conversation with the agent running inside a
// machine: run a command, read or write files, grab the screen, send mouse and keyboard
// input, and carry the machine's network connections.
//
// Frames: u32 length, then u8 type, u32 id and a payload, all little endian. Requests and
// their answers share an id. The full description is in docs/protocol.md.
package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/JustVugg/bunshin/internal/engine"
)

const (
	tHello       = 0x01
	tPing        = 0x02
	tPong        = 0x03
	tExec        = 0x10
	tExecDone    = 0x11
	tWriteFile   = 0x12
	tReadFile    = 0x13
	tFileData    = 0x14
	tFSOp        = 0x15
	tResult      = 0x1f
	tScreenshot  = 0x20
	tFrame       = 0x21
	tInput       = 0x22
	tCursor      = 0x23
	tCursorPos   = 0x24
	tStreamOpen  = 0x30
	tStreamData  = 0x31
	tStreamClose = 0x32
	tCloned      = 0x40
	tTrim        = 0x41
	tSetTime     = 0x42
	tPoweroff    = 0x50

	frameMax = 64 << 20

	maxStreams = 512 // network connections one machine may hold open at once
)

type frame struct {
	typ     byte
	payload []byte
}

// Client is one connection to a machine's agent. It is safe for concurrent use.
type Client struct {
	conn     net.Conn
	wmu      sync.Mutex
	mu       sync.Mutex
	pending  map[uint32]chan frame
	streams  map[uint32]*Stream
	nextID   uint32
	closed   chan struct{}
	err      error
	onStream func(*Stream)
}

// Dial connects to the agent of a running machine. onStream, if not nil, is called in a
// new goroutine for every network connection a program inside the machine opens.
func Dial(name string, onStream func(*Stream)) (*Client, error) {
	conn, err := net.DialTimeout("unix", engine.AgentSocket(name), 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the agent of %s: %w", name, err)
	}
	c := &Client{conn: conn, pending: map[uint32]chan frame{}, streams: map[uint32]*Stream{}, nextID: 1,
		closed: make(chan struct{}), onStream: onStream}
	go c.readLoop()
	return c, nil
}

// Close drops the connection. Requests in flight fail.
func (c *Client) Close() { c.conn.Close() }

// Done is closed when the connection is gone.
func (c *Client) Done() <-chan struct{} { return c.closed }

func (c *Client) readLoop() {
	head := make([]byte, 9)
	var err error
	for {
		if _, err = io.ReadFull(c.conn, head); err != nil {
			break
		}
		n := binary.LittleEndian.Uint32(head)
		if n < 5 || n > frameMax {
			err = errors.New("broken frame from the agent")
			break
		}
		payload := make([]byte, n-5)
		if _, err = io.ReadFull(c.conn, payload); err != nil {
			break
		}
		typ, id := head[4], binary.LittleEndian.Uint32(head[5:])
		switch typ {
		case tHello:
		case tStreamOpen:
			s := &Stream{c: c, id: id, in: make(chan []byte, 64), gone: make(chan struct{})}
			c.mu.Lock()
			_, dup := c.streams[id]
			full := len(c.streams) >= maxStreams
			if !dup && !full {
				c.streams[id] = s
			}
			c.mu.Unlock()
			if dup || full { // more connections than any honest machine opens: refuse
				c.send(tStreamClose, id, nil)
				break
			}
			if c.onStream != nil {
				go c.onStream(s)
			} else {
				s.Close()
			}
		case tStreamData:
			c.mu.Lock()
			s := c.streams[id]
			c.mu.Unlock()
			if s != nil {
				select {
				case s.in <- payload:
				case <-s.gone:
				}
			}
		case tStreamClose:
			c.mu.Lock()
			s := c.streams[id]
			delete(c.streams, id)
			c.mu.Unlock()
			if s != nil {
				s.remoteClosed()
			}
		default:
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- frame{typ, payload}
			}
		}
	}
	c.mu.Lock()
	c.err = err
	streams := c.streams
	c.streams = map[uint32]*Stream{}
	c.mu.Unlock()
	for _, s := range streams {
		s.remoteClosed()
	}
	close(c.closed)
	c.conn.Close()
}

func (c *Client) send(typ byte, id uint32, payload []byte) error {
	buf := make([]byte, 9, 9+len(payload))
	binary.LittleEndian.PutUint32(buf, uint32(5+len(payload)))
	buf[4] = typ
	binary.LittleEndian.PutUint32(buf[5:], id)
	buf = append(buf, payload...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.conn.Write(buf)
	return err
}

func (c *Client) call(ctx context.Context, typ byte, payload []byte) (frame, error) {
	ch := make(chan frame, 1)
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	c.pending[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	if err := c.send(typ, id, payload); err != nil {
		forget()
		return frame{}, fmt.Errorf("the agent connection is closed: %w", err)
	}
	select {
	case f := <-ch:
		return f, nil
	case <-ctx.Done():
		forget()
		return frame{}, fmt.Errorf("the machine did not answer in time: %w", ctx.Err())
	case <-c.closed:
		return frame{}, errors.New("the machine went away")
	}
}

// ---- payload encoding

type enc struct{ b []byte }

func (e *enc) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *enc) str(s string) { e.u32(uint32(len(s))); e.b = append(e.b, s...) }
func (e *enc) bytes(p []byte) {
	e.u32(uint32(len(p)))
	e.b = append(e.b, p...)
}

type dec struct {
	b   []byte
	bad bool
}

func (d *dec) u32() uint32 {
	if len(d.b) < 4 {
		d.bad = true
		return 0
	}
	v := binary.LittleEndian.Uint32(d.b)
	d.b = d.b[4:]
	return v
}

func (d *dec) bytes() []byte {
	n := d.u32()
	if d.bad || uint32(len(d.b)) < n {
		d.bad = true
		return nil
	}
	p := d.b[:n]
	d.b = d.b[n:]
	return p
}

func resultError(f frame) error {
	if f.typ != tResult {
		return fmt.Errorf("unexpected answer from the agent (type 0x%02x)", f.typ)
	}
	d := dec{b: f.payload}
	status, msg := d.u32(), string(d.bytes())
	if d.bad {
		return errors.New("malformed answer from the agent")
	}
	if status != 0 {
		return errors.New(msg)
	}
	return nil
}

// ---- requests

// Ping checks that the agent answers.
func (c *Client) Ping(ctx context.Context) error {
	f, err := c.call(ctx, tPing, nil)
	if err == nil && f.typ != tPong {
		err = errors.New("unexpected answer to ping")
	}
	return err
}

// ExecRequest is a command to run inside the machine.
type ExecRequest struct {
	Argv       []string
	Env        []string // extra KEY=value pairs
	User       string   // "" is root
	Dir        string   // "" is the user's home
	Stdin      []byte
	Timeout    time.Duration // 0: no limit
	Background bool          // do not wait: returns as soon as it has started
}

// ExecResult is what a finished command left behind.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// Exec runs a command and waits for it, unless Background is set.
func (c *Client) Exec(ctx context.Context, r ExecRequest) (ExecResult, error) {
	var e enc
	e.u32(uint32(r.Timeout / time.Millisecond))
	if r.Background {
		e.u32(1)
	} else {
		e.u32(0)
	}
	e.str(r.User)
	e.str(r.Dir)
	e.u32(uint32(len(r.Argv)))
	for _, a := range r.Argv {
		e.str(a)
	}
	e.u32(uint32(len(r.Env)))
	for _, a := range r.Env {
		e.str(a)
	}
	e.bytes(r.Stdin)
	f, err := c.call(ctx, tExec, e.b)
	if err != nil {
		return ExecResult{}, err
	}
	if f.typ == tResult {
		return ExecResult{}, resultError(f)
	}
	if f.typ != tExecDone {
		return ExecResult{}, errors.New("unexpected answer to exec")
	}
	d := dec{b: f.payload}
	res := ExecResult{ExitCode: int(int32(d.u32()))}
	res.Stdout = string(d.bytes())
	res.Stderr = string(d.bytes())
	if d.bad {
		return ExecResult{}, errors.New("malformed answer to exec")
	}
	return res, nil
}

// Shell runs a command line with sh -c.
func (c *Client) Shell(ctx context.Context, command string, timeout time.Duration) (ExecResult, error) {
	return c.Exec(ctx, ExecRequest{Argv: []string{"/bin/sh", "-c", command}, Timeout: timeout})
}

// WriteFile creates or replaces a file, creating missing directories.
func (c *Client) WriteFile(ctx context.Context, path string, data []byte, mode uint32) error {
	var e enc
	e.str(path)
	e.u32(mode)
	e.bytes(data)
	f, err := c.call(ctx, tWriteFile, e.b)
	if err != nil {
		return err
	}
	return resultError(f)
}

// ReadFile returns the contents of a file.
func (c *Client) ReadFile(ctx context.Context, path string) ([]byte, error) {
	var e enc
	e.str(path)
	f, err := c.call(ctx, tReadFile, e.b)
	if err != nil {
		return nil, err
	}
	d := dec{b: f.payload}
	status, data := d.u32(), d.bytes()
	if d.bad || f.typ != tFileData {
		return nil, errors.New("malformed answer to read")
	}
	if status != 0 {
		return nil, fmt.Errorf("%s: %s", path, data)
	}
	return data, nil
}

// File tree operations, used to unpack an archive into a machine.
const (
	FSMkdir   = 1
	FSFile    = 2
	FSAppend  = 3
	FSSymlink = 4
	FSLink    = 5
	FSNode    = 6
	FSRemove  = 7
)

// FSOp is one step of building a file tree inside the machine.
type FSOp struct {
	Op       uint32
	Path     string
	Mode     uint32 // permission bits; for FSNode the full mode with the file type
	UID, GID uint32
	Rdev     uint32 // major<<16 | minor
	Target   string // symlink or hard link target
	Data     []byte
}

// FS performs one file tree operation.
func (c *Client) FS(ctx context.Context, o FSOp) error {
	var e enc
	e.u32(o.Op)
	e.str(o.Path)
	e.u32(o.Mode)
	e.u32(o.UID)
	e.u32(o.GID)
	e.u32(o.Rdev)
	e.str(o.Target)
	e.bytes(o.Data)
	f, err := c.call(ctx, tFSOp, e.b)
	if err != nil {
		return err
	}
	if err := resultError(f); err != nil {
		return fmt.Errorf("%s: %w", o.Path, err)
	}
	return nil
}

// Screen is a captured screen: 4 bytes per pixel (blue, green, red, unused), row by row.
type Screen struct {
	Width, Height int
	Hash          uint64
	Pixels        []byte
}

// Screenshot grabs the screen. When known is the hash of a picture the caller already
// has and the screen has not changed, it returns nil pixels and same = true.
func (c *Client) Screenshot(ctx context.Context, known uint64) (s *Screen, same bool, err error) {
	f, err := c.call(ctx, tScreenshot, binary.LittleEndian.AppendUint64(nil, known))
	if err != nil {
		return nil, false, err
	}
	if f.typ != tFrame || len(f.payload) < 16 {
		return nil, false, errors.New("malformed answer to screenshot")
	}
	p := f.payload
	status := binary.LittleEndian.Uint32(p)
	s = &Screen{Width: int(binary.LittleEndian.Uint16(p[4:])), Height: int(binary.LittleEndian.Uint16(p[6:])),
		Hash: binary.LittleEndian.Uint64(p[8:])}
	switch status {
	case 0:
		s.Pixels = p[16:]
		if len(s.Pixels) < s.Width*s.Height*4 {
			return nil, false, errors.New("short screenshot from the agent")
		}
		return s, false, nil
	case 1:
		return s, true, nil
	}
	return nil, false, errors.New(string(p[16:]))
}

// Input is a list of mouse and keyboard operations performed in order, in one request.
type Input struct{ b []byte }

// Move puts the pointer at x, y.
func (in *Input) Move(x, y int) *Input {
	in.b = append(in.b, 1)
	in.b = binary.LittleEndian.AppendUint16(in.b, uint16(int16(x)))
	in.b = binary.LittleEndian.AppendUint16(in.b, uint16(int16(y)))
	return in
}

// Button presses or releases a mouse button: 1 left, 2 middle, 3 right, 4 to 7 the wheel.
func (in *Input) Button(button int, down bool) *Input {
	in.b = append(in.b, 2, byte(button), b2b(down))
	return in
}

// Click presses and releases a button.
func (in *Input) Click(button int) *Input { return in.Button(button, true).Button(button, false) }

// Key presses or releases the key that produces an X11 keysym.
func (in *Input) Key(keysym uint32, down bool) *Input {
	in.b = append(in.b, 3)
	in.b = binary.LittleEndian.AppendUint32(in.b, keysym)
	in.b = append(in.b, b2b(down))
	return in
}

// Text types a string.
func (in *Input) Text(s string) *Input {
	in.b = append(in.b, 4)
	in.b = binary.LittleEndian.AppendUint32(in.b, uint32(len(s)))
	in.b = append(in.b, s...)
	return in
}

// Delay waits between operations.
func (in *Input) Delay(d time.Duration) *Input {
	in.b = append(in.b, 5)
	in.b = binary.LittleEndian.AppendUint16(in.b, uint16(d/time.Millisecond))
	return in
}

func b2b(v bool) byte {
	if v {
		return 1
	}
	return 0
}

// SendInput performs the operations.
func (c *Client) SendInput(ctx context.Context, in *Input) error {
	f, err := c.call(ctx, tInput, in.b)
	if err != nil {
		return err
	}
	return resultError(f)
}

// Cursor returns the pointer position and the screen size.
func (c *Client) Cursor(ctx context.Context) (x, y, w, h int, err error) {
	f, err := c.call(ctx, tCursor, nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if f.typ != tCursorPos || len(f.payload) < 8 {
		return 0, 0, 0, 0, resultError(f)
	}
	p := f.payload
	return int(int16(binary.LittleEndian.Uint16(p))), int(int16(binary.LittleEndian.Uint16(p[2:]))),
		int(binary.LittleEndian.Uint16(p[4:])), int(binary.LittleEndian.Uint16(p[6:])), nil
}

// Cloned tells a fresh copy who it is: a new host name and fresh randomness.
func (c *Client) Cloned(ctx context.Context, name string, entropy []byte) error {
	var e enc
	e.str(name)
	e.bytes(entropy)
	f, err := c.call(ctx, tCloned, e.b)
	if err != nil {
		return err
	}
	return resultError(f)
}

// Trim asks the machine to let go of cached files and gather its free memory, so the
// engine can give it back to the host.
func (c *Client) Trim(ctx context.Context) error {
	f, err := c.call(ctx, tTrim, nil)
	if err != nil {
		return err
	}
	return resultError(f)
}

// SetTime sets the machine's clock, after it has been asleep on disk.
func (c *Client) SetTime(ctx context.Context, t time.Time) error {
	f, err := c.call(ctx, tSetTime, binary.LittleEndian.AppendUint64(nil, uint64(t.UnixNano())))
	if err != nil {
		return err
	}
	return resultError(f)
}

// Poweroff asks the machine to shut down cleanly. No answer comes back.
func (c *Client) Poweroff() error { return c.send(tPoweroff, 0, nil) }

// ---- streams

// Stream is a network connection opened by a program inside the machine.
type Stream struct {
	c    *Client
	id   uint32
	in   chan []byte
	rest []byte
	gone chan struct{}
	once sync.Once
}

func (s *Stream) remoteClosed() { s.once.Do(func() { close(s.gone) }) }

func (s *Stream) Read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case s.rest = <-s.in:
		case <-s.gone:
			select { // deliver what arrived before the close
			case s.rest = <-s.in:
			default:
				return 0, io.EOF
			}
		}
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func (s *Stream) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		select {
		case <-s.gone:
			return total, io.ErrClosedPipe
		default:
		}
		n := min(len(p), 256<<10)
		if err := s.c.send(tStreamData, s.id, p[:n]); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

// Close ends the connection on both sides.
func (s *Stream) Close() error {
	s.c.mu.Lock()
	_, open := s.c.streams[s.id]
	delete(s.c.streams, s.id)
	s.c.mu.Unlock()
	if open {
		s.c.send(tStreamClose, s.id, nil)
	}
	s.remoteClosed()
	return nil
}

// RawInput returns the encoded operations, for tests.
func RawInput(in *Input) []byte { return in.b }
