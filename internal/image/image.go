// Package image builds the disk image desktops run from.
//
// Nothing here needs root on the host, Docker or loop devices. An empty ext4 file is
// created with mke2fs; a builder machine boots with that file as its disk, writable; the
// host reads a root filesystem archive and sends its entries to the agent inside, which
// creates them as root there; then a setup script installs the desktop from within.
package image

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/JustVugg/bunshin/internal/agent"
	"github.com/JustVugg/bunshin/internal/engine"
	"github.com/JustVugg/bunshin/internal/proxy"
)

//go:embed files/boot
var bootScript []byte

//go:embed files/setup.sh
var setupScript []byte

const builderName = "image-builder"

// DefaultPath is where the desktop image lives.
func DefaultPath() string { return filepath.Join(engine.Home(), "images", "desktop.ext4") }

// Options describes an image build.
type Options struct {
	Output  string // image file to create
	Tar     string // root filesystem archive (.tar or .tar.gz); "" downloads Debian
	Setup   string // setup script to run instead of the built-in one; "-" for none
	SizeMB  int
	MemMiB  int
	CPUs    int
	Kernel  string
	Private bool // let the builder reach local addresses (a package mirror on this computer)
	Log     func(string)
}

// Format creates an empty ext4 image. No journal: desktops keep their writes in private
// memory, where a journal would only cost pages. Inode tables are written now, so no
// machine has to finish that job after every boot.
func Format(path string, sizeMB int) error {
	mke2fs, err := exec.LookPath("mke2fs")
	if err != nil {
		for _, p := range []string{"/usr/sbin/mke2fs", "/sbin/mke2fs"} {
			if _, e := os.Stat(p); e == nil {
				mke2fs, err = p, nil
			}
		}
	}
	if err != nil {
		return errors.New("mke2fs not found: install e2fsprogs")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	os.Remove(path)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(sizeMB) << 20); err != nil {
		f.Close()
		return err
	}
	f.Close()
	out, err := exec.Command(mke2fs, "-q", "-F", "-t", "ext4", "-b", "4096", "-m", "0", "-L", "bunshin", "-O", "^has_journal",
		"-E", "lazy_itable_init=0,root_owner=0:0", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mke2fs: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func openTar(path string) (*tar.Reader, io.Closer, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(f, 1<<20)
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		return tar.NewReader(gz), f, nil
	}
	return tar.NewReader(br), f, nil
}

// Unpack sends every entry of an archive to the agent, which creates it in the machine.
func Unpack(ctx context.Context, c *agent.Client, tr *tar.Reader, log func(string)) error {
	const chunk = 4 << 20
	buf := make([]byte, chunk)
	count := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the archive: %w", err)
		}
		name := "/" + strings.TrimPrefix(filepath.Clean("/"+h.Name), "/")
		if name == "/" {
			continue
		}
		base := filepath.Base(name)
		if strings.HasPrefix(base, ".wh.") { // a layer saying "this file was deleted"
			if base != ".wh..wh..opq" {
				c.FS(ctx, agent.FSOp{Op: agent.FSRemove, Path: filepath.Join(filepath.Dir(name), strings.TrimPrefix(base, ".wh."))})
			}
			continue
		}
		op := agent.FSOp{Path: name, Mode: uint32(h.Mode) & 0o7777, UID: uint32(h.Uid), GID: uint32(h.Gid)}
		switch h.Typeflag {
		case tar.TypeDir:
			op.Op = agent.FSMkdir
		case tar.TypeSymlink:
			op.Op, op.Target = agent.FSSymlink, h.Linkname
		case tar.TypeLink:
			op.Op, op.Target = agent.FSLink, "/"+strings.TrimPrefix(filepath.Clean("/"+h.Linkname), "/")
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			op.Op = agent.FSNode
			kind := map[byte]uint32{tar.TypeChar: 0o020000, tar.TypeBlock: 0o060000, tar.TypeFifo: 0o010000}[h.Typeflag]
			op.Mode |= kind
			op.Rdev = uint32(h.Devmajor)<<16 | uint32(h.Devminor)&0xffff
		case tar.TypeReg:
			op.Op = agent.FSFile
			for first := true; ; first = false {
				n, rerr := io.ReadFull(tr, buf)
				if n > 0 || first {
					op.Data = buf[:n]
					if err := c.FS(ctx, op); err != nil {
						return err
					}
					op.Op = agent.FSAppend
				}
				if rerr != nil {
					break
				}
			}
			count++
			continue
		default:
			continue
		}
		if err := c.FS(ctx, op); err != nil {
			return err
		}
		count++
		if count%2000 == 0 {
			log(fmt.Sprintf("unpacked %d entries", count))
		}
	}
	log(fmt.Sprintf("unpacked %d entries", count))
	return nil
}

// Build creates a desktop image.
func Build(ctx context.Context, o Options) (err error) {
	if o.Log == nil {
		o.Log = func(string) {}
	}
	if o.SizeMB == 0 {
		o.SizeMB = 3072
	}
	if o.MemMiB == 0 {
		o.MemMiB = 2048
	}
	if o.CPUs == 0 {
		o.CPUs = 2
	}
	if engine.Alive(builderName) {
		return errors.New("an image build is already running")
	}
	if o.Tar == "" {
		o.Log("downloading the Debian base system")
		o.Tar = filepath.Join(engine.Home(), "images", "debian-base.tar.gz")
		if err := FetchDebian(ctx, o.Tar, o.Log); err != nil {
			return err
		}
	}
	tr, closer, err := openTar(o.Tar)
	if err != nil {
		return err
	}
	defer closer.Close()

	tmp := o.Output + ".building"
	o.Log(fmt.Sprintf("creating a %d MB image", o.SizeMB))
	if err := Format(tmp, o.SizeMB); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	o.Log("starting the builder machine")
	if err := engine.Start(engine.Options{Name: builderName, Kernel: o.Kernel, Disk: tmp, DiskShared: true, MemMiB: o.MemMiB, CPUs: o.CPUs}); err != nil {
		return err
	}
	stopped := false
	defer func() {
		if !stopped {
			engine.Stop(builderName)
		}
	}()
	policy := &proxy.Policy{Private: o.Private}
	c, err := agent.Dial(builderName, func(s *agent.Stream) { policy.Serve(s) })
	if err != nil {
		return err
	}
	defer c.Close()
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = c.Ping(pctx)
	cancel()
	if err != nil {
		return fmt.Errorf("the builder machine did not answer: %w", err)
	}
	o.Log("unpacking the root filesystem")
	if err := Unpack(ctx, c, tr, o.Log); err != nil {
		return err
	}
	script := setupScript
	if o.Setup == "-" { // the archive is a finished system, boot script included
		script = nil
	} else if err := c.WriteFile(ctx, "/etc/bunshin/boot", bootScript, 0o755); err != nil {
		return err
	}
	if o.Setup != "" && o.Setup != "-" {
		if script, err = os.ReadFile(o.Setup); err != nil {
			return err
		}
	}
	if script != nil {
		o.Log("installing the desktop (this downloads packages and takes a few minutes)")
		if err := c.WriteFile(ctx, "/root/setup.sh", script, 0o755); err != nil {
			return err
		}
		// The script runs detached and logs to a file, so progress can be shown as it goes.
		if _, err := c.Exec(ctx, agent.ExecRequest{Background: true,
			Argv: []string{"/bin/sh", "-c", "/bin/sh /root/setup.sh >/root/setup.log 2>&1; echo $? >/root/setup.status"}}); err != nil {
			return err
		}
		shown := 0
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			if data, err := c.ReadFile(ctx, "/root/setup.log"); err == nil && len(data) > shown {
				for _, line := range strings.Split(strings.TrimRight(string(data[shown:]), "\n"), "\n") {
					o.Log("  " + line)
				}
				shown = len(data)
			}
			if status, err := c.ReadFile(ctx, "/root/setup.status"); err == nil {
				if s := strings.TrimSpace(string(status)); s != "0" {
					return fmt.Errorf("the setup script failed with status %s", s)
				}
				break
			}
		}
		c.Shell(ctx, "rm -f /root/setup.sh /root/setup.log /root/setup.status", 10*time.Second)
	}
	o.Log("closing the image")
	c.Exec(ctx, agent.ExecRequest{Argv: []string{"/bin/sync"}, Timeout: time.Minute})
	c.Poweroff()
	for i := 0; i < 600 && engine.Alive(builderName); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	stopped = !engine.Alive(builderName)
	if !stopped {
		engine.Stop(builderName)
		stopped = true
	}
	os.RemoveAll(engine.Dir(builderName))
	if err := os.Rename(tmp, o.Output); err != nil {
		return err
	}
	o.Log("image ready: " + o.Output)
	return nil
}
