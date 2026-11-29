package agent

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// client returns a Client whose other end the test plays: the machine's side.
func client(t testing.TB) (*Client, net.Conn) {
	host, guest := net.Pipe()
	c := &Client{conn: host, pending: map[uint32]chan frame{}, streams: map[uint32]*Stream{}, nextID: 1, closed: make(chan struct{}),
		onStream: func(s *Stream) { s.Close() }}
	go c.readLoop()
	return c, guest
}

func frameBytes(typ byte, id uint32, payload []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(5+len(payload)))
	b = append(b, typ)
	b = binary.LittleEndian.AppendUint32(b, id)
	return append(b, payload...)
}

func TestScreenshotThatLiesAboutItsSize(t *testing.T) {
	c, guest := client(t)
	defer c.Close()
	go func() {
		buf := make([]byte, 64)
		guest.Read(buf) // the request; its id is 1
		head := make([]byte, 16)
		binary.LittleEndian.PutUint16(head[4:], 65535) // claims a huge picture
		binary.LittleEndian.PutUint16(head[6:], 65535)
		guest.Write(frameBytes(tFrame, 1, append(head, 1, 2, 3)))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := c.Screenshot(ctx, 0); err == nil {
		t.Fatal("a picture shorter than it claims must be refused")
	}
}

func TestStreamsAreCapped(t *testing.T) {
	c, guest := client(t)
	c.onStream = func(s *Stream) {} // never closes them: the worst case
	defer c.Close()
	go func() {
		for i := uint32(1); i <= maxStreams+50; i++ {
			guest.Write(frameBytes(tStreamOpen, i, nil))
		}
	}()
	refused := 0
	buf := make([]byte, 9)
	guest.SetReadDeadline(time.Now().Add(3 * time.Second))
	for refused < 50 {
		if _, err := guest.Read(buf); err != nil {
			t.Fatalf("expected 50 refusals, saw %d", refused)
		}
		if buf[4] == tStreamClose {
			refused++
		}
	}
	c.mu.Lock()
	n := len(c.streams)
	c.mu.Unlock()
	if n != maxStreams {
		t.Errorf("%d streams held open, the cap is %d", n, maxStreams)
	}
}

// FuzzAgentStream feeds the host side whatever a hostile machine might send on the agent
// port. Nothing it sends may crash the daemon or make it hang.
func FuzzAgentStream(f *testing.F) {
	f.Add(frameBytes(tHello, 0, []byte("0.1.0")))
	f.Add(frameBytes(tExecDone, 1, []byte{0, 0, 0, 0, 255, 255, 255, 255}))
	f.Add(frameBytes(tFrame, 1, make([]byte, 16)))
	f.Add(append(frameBytes(tStreamOpen, 7, nil), frameBytes(tStreamData, 7, []byte("GET / HTTP/1.1"))...))
	f.Add([]byte{255, 255, 255, 255, 1, 2, 3})
	f.Fuzz(func(t *testing.T, data []byte) {
		c, guest := client(t)
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := guest.Read(buf); err != nil {
					return
				}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		go func() { // requests in flight, so answers have somewhere to land
			c.Screenshot(ctx, 0)
			c.Exec(ctx, ExecRequest{Argv: []string{"true"}})
			c.Cursor(ctx)
			c.ReadFile(ctx, "/x")
		}()
		guest.SetWriteDeadline(time.Now().Add(time.Second))
		guest.Write(data)
		guest.Close()
		select {
		case <-c.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("the client did not notice the machine going away")
		}
		cancel()
	})
}
