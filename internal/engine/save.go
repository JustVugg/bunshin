package engine

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A saved machine is its whole memory: every password typed, every page open. With
// BUNSHIN_SAVE_KEY set, the daemon encrypts it as it arrives from the engine, so it
// never touches the disk in the clear. Format: a header line, a salt, then chunks of up to
// 1 MiB, each sealed with AES-256-GCM under a key derived from the passphrase.
const (
	encMagic  = "BUNSHIN-SEALED1\n"
	saveMagic = "BUNSHIN-MACHINE\x01"
	chunkSize = 1 << 20
)

var endRecord = append(bytes.Repeat([]byte{0xff}, 8), make([]byte, 8)...)

func saveKey() string { return os.Getenv("BUNSHIN_SAVE_KEY") }

func sealer(pass string, salt []byte) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, pass, salt, 200_000, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func nonce(n uint64, last bool) []byte {
	b := make([]byte, 12)
	binary.LittleEndian.PutUint64(b, n)
	if last {
		b[11] = 1 // the final chunk is marked, so a file cut at a chunk boundary is noticed
	}
	return b
}

// SavedPath is where a stopped machine is kept.
func SavedPath(name string) string { return filepath.Join(Home(), "saved", name+".cvm") }

// Save asks a machine for its state and writes it to its file. The machine keeps
// running. It returns the size written and whether it was encrypted.
func Save(name string) (size int64, encrypted bool, err error) {
	if err := os.MkdirAll(filepath.Dir(SavedPath(name)), 0o700); err != nil {
		return 0, false, err
	}
	c, err := net.DialTimeout("unix", ctlPath(name), 2*time.Second)
	if err != nil {
		return 0, false, fmt.Errorf("no running machine named %s", name)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "SAVE\n"); err != nil {
		return 0, false, err
	}
	tmp := SavedPath(name) + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, false, err
	}
	fail := func(err error) (int64, bool, error) {
		f.Close()
		os.Remove(tmp)
		return 0, false, err
	}
	in := bufio.NewReaderSize(c, chunkSize)
	out := bufio.NewWriterSize(f, chunkSize)
	head, err := in.Peek(16)
	if err != nil || string(head) != saveMagic {
		line, _ := in.ReadString('\n') // an older or sealed engine answers with a line
		return fail(fmt.Errorf("machine %s did not send its state: %s", name, strings.TrimSpace(line)))
	}
	var aead cipher.AEAD
	if pass := saveKey(); pass != "" {
		salt := make([]byte, 16)
		rand.Read(salt)
		if aead, err = sealer(pass, salt); err != nil {
			return fail(err)
		}
		out.WriteString(encMagic)
		out.Write(salt)
	}
	// One chunk is always held back, so the last one can be marked as last and the end
	// record at the tail of the stream can be checked before the file is accepted.
	buf, prev := make([]byte, chunkSize), []byte(nil)
	var n uint64
	flush := func(chunk []byte, last bool) {
		if aead == nil {
			out.Write(chunk)
			return
		}
		sealed := aead.Seal(nil, nonce(n, last), chunk, nil)
		binary.Write(out, binary.LittleEndian, uint32(len(sealed)))
		out.Write(sealed)
		n++
	}
	tail := make([]byte, 0, 16)
	for {
		k, rerr := io.ReadFull(in, buf)
		if k > 0 {
			if prev != nil {
				flush(prev, false)
			}
			prev = append(prev[:0], buf[:k]...)
			tail = append(tail, buf[max(0, k-16):k]...)
			tail = tail[max(0, len(tail)-16):]
		}
		if rerr != nil {
			break
		}
	}
	if !bytes.Equal(tail, endRecord) {
		return fail(fmt.Errorf("machine %s stopped sending before its state was complete", name))
	}
	flush(prev, true)
	if err := out.Flush(); err != nil {
		return fail(err)
	}
	st, _ := f.Stat()
	if err := f.Close(); err != nil {
		return fail(err)
	}
	return st.Size(), aead != nil, os.Rename(tmp, SavedPath(name))
}

// openSaved returns the saved state of a machine as a plain stream, decrypting if needed.
func openSaved(name string) (io.ReadCloser, error) {
	f, err := os.Open(SavedPath(name))
	if err != nil {
		return nil, err
	}
	in := bufio.NewReaderSize(f, chunkSize)
	head, _ := in.Peek(len(encMagic))
	if string(head) != encMagic {
		return struct {
			io.Reader
			io.Closer
		}{in, f}, nil
	}
	pass := saveKey()
	if pass == "" {
		f.Close()
		return nil, fmt.Errorf("the saved desktop %s is encrypted: set BUNSHIN_SAVE_KEY to the passphrase it was saved with and restart the daemon", name)
	}
	in.Discard(len(encMagic))
	salt := make([]byte, 16)
	if _, err := io.ReadFull(in, salt); err != nil {
		f.Close()
		return nil, err
	}
	aead, err := sealer(pass, salt)
	if err != nil {
		f.Close()
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		defer f.Close()
		var n uint64
		for {
			var size uint32
			if err := binary.Read(in, binary.LittleEndian, &size); err != nil || size > chunkSize+64 {
				pw.CloseWithError(errors.New("the saved desktop is cut short or damaged"))
				return
			}
			sealed := make([]byte, size)
			if _, err := io.ReadFull(in, sealed); err != nil {
				pw.CloseWithError(errors.New("the saved desktop is cut short"))
				return
			}
			_, peekErr := in.Peek(1)
			last := peekErr != nil
			plain, err := aead.Open(nil, nonce(n, last), sealed, nil)
			if err != nil {
				pw.CloseWithError(errors.New("wrong passphrase (BUNSHIN_SAVE_KEY), or the saved desktop was altered"))
				return
			}
			if _, err := pw.Write(plain); err != nil {
				return
			}
			n++
			if last {
				pw.Close()
				return
			}
		}
	}()
	return pr, nil
}

// Restore starts a saved machine again. Its state reaches the engine on standard input,
// so an encrypted one is only ever in the clear in memory.
func Restore(name string) error {
	vmm, err := VMMPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(name), 0o700); err != nil {
		return err
	}
	state, err := openSaved(name)
	if err != nil {
		return err
	}
	defer state.Close()
	// Check the first bytes here, where a wrong passphrase can be reported in words.
	in := bufio.NewReaderSize(state, chunkSize)
	if head, err := in.Peek(16); err != nil || string(head) != saveMagic {
		if err != nil && err != io.EOF {
			return err
		}
		return fmt.Errorf("%s is not a saved desktop", SavedPath(name))
	}
	return launch(vmm, name, []string{"restore", "--name", name, "--file", "-"}, in)
}

// ListSaved returns the names of machines kept on disk, sorted.
func ListSaved() []string {
	entries, _ := os.ReadDir(filepath.Join(Home(), "saved"))
	var names []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".cvm"); ok && ValidName(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}
