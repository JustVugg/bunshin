// Package engine starts bunshin-vmm processes and talks to their control sockets.
package engine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// ValidName reports whether s can name a machine: 1 to 40 lowercase letters, digits or
// dashes, not starting or ending with a dash.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// Home is the directory holding everything bunshin keeps: machines, images, logs.
func Home() string {
	if h := os.Getenv("BUNSHIN_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/tmp"
	}
	return filepath.Join(home, ".local", "state", "bunshin")
}

// Dir is the directory of one machine.
func Dir(name string) string { return filepath.Join(Home(), "vms", name) }

// VMMPath finds the engine binary: $BUNSHIN_VMM, next to this program, or on PATH.
func VMMPath() (string, error) {
	if p := os.Getenv("BUNSHIN_VMM"); p != "" {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "bunshin-vmm")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("bunshin-vmm"); err == nil {
		return p, nil
	}
	return "", errors.New("bunshin-vmm not found: keep it next to bunshin or set BUNSHIN_VMM")
}

// DefaultKernel finds a guest kernel: $BUNSHIN_KERNEL, one installed in Home, or the
// kernel that ships with WSL2.
func DefaultKernel() (string, error) {
	candidates := []string{os.Getenv("BUNSHIN_KERNEL"), filepath.Join(Home(), "kernel"),
		"/mnt/c/Program Files/WSL/tools/kernel", "/mnt/c/Windows/System32/lxss/tools/kernel"}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", errors.New("no guest kernel found: set BUNSHIN_KERNEL to a Linux bzImage (see docs/kernel.md)")
}

// Options describes a machine to start.
type Options struct {
	Name       string
	Kernel     string
	Disk       string // ext4 image, "" for none
	DiskShared bool   // writes reach the image file
	MemMiB     int
	CPUs       int
	Append     string
}

// Start launches a machine and returns once its control socket answers.
func Start(o Options) error {
	if !ValidName(o.Name) {
		return fmt.Errorf("invalid name %q: use 1 to 40 lowercase letters, digits or dashes", o.Name)
	}
	if Alive(o.Name) {
		return fmt.Errorf("a machine named %s is already running", o.Name)
	}
	vmm, err := VMMPath()
	if err != nil {
		return err
	}
	if o.Kernel == "" {
		if o.Kernel, err = DefaultKernel(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(Dir(o.Name), 0o700); err != nil {
		return err
	}
	args := []string{"run", "--name", o.Name, "--kernel", o.Kernel}
	if o.Disk != "" {
		args = append(args, "--disk", o.Disk)
		if o.DiskShared {
			args = append(args, "--disk-shared")
		}
	}
	if o.MemMiB > 0 {
		args = append(args, "--mem", strconv.Itoa(o.MemMiB))
	}
	if o.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(o.CPUs))
	}
	args = append(args, "--append", strings.TrimSpace("bunshin.name="+o.Name+" "+o.Append))
	return launch(vmm, o.Name, args, nil)
}

// launch runs the engine detached and waits until the machine answers.
func launch(vmm, name string, args []string, stdin io.Reader) error {
	logPath := filepath.Join(Dir(name), "vmm.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(vmm, args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Stdin = stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // the machine outlives this command
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			msg, _ := os.ReadFile(logPath)
			return fmt.Errorf("the machine did not start: %s", strings.TrimSpace(string(msg)))
		default:
		}
		if Alive(name) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the machine did not start in time")
}

func ctlPath(name string) string { return filepath.Join(Dir(name), "ctl.sock") }

// AgentSocket is where the machine's agent port is served on the host.
func AgentSocket(name string) string { return filepath.Join(Dir(name), "agent.sock") }

// Alive reports whether a machine answers on its control socket.
func Alive(name string) bool {
	c, err := net.DialTimeout("unix", ctlPath(name), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Ctl sends one command (STATUS, PAUSE, RESUME, STOP, CLONE name) and returns the
// key=value pairs of the answer.
func Ctl(name, command string) (map[string]string, error) {
	c, err := net.DialTimeout("unix", ctlPath(name), 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("no running machine named %s", name)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(120 * time.Second))
	if _, err := fmt.Fprintf(c, "%s\n", command); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil && line == "" {
		return nil, fmt.Errorf("machine %s closed the control connection", name)
	}
	line = strings.TrimSpace(line)
	if rest, ok := strings.CutPrefix(line, "ERR "); ok {
		return nil, errors.New(rest)
	}
	out := map[string]string{}
	for _, f := range strings.Fields(strings.TrimPrefix(line, "OK")) {
		if k, v, ok := strings.Cut(f, "="); ok {
			out[k] = v
		}
	}
	return out, nil
}

// Status is what a machine reports about itself.
type Status struct {
	Name       string  `json:"name"`
	PID        int     `json:"pid"`
	State      string  `json:"state"` // running or paused
	CPUs       int     `json:"cpus"`
	MemMiB     int     `json:"mem_mib"`
	RSSKB      int64   `json:"rss_kb"`
	PSSKB      int64   `json:"pss_kb"`      // its fair share of memory shared with copies
	PrivateKB  int64   `json:"private_kb"`  // memory it alone has written
	ReturnedKB int64   `json:"returned_kb"` // memory given back to the host so far
	Agent      bool    `json:"agent"`
	UptimeS    float64 `json:"uptime_s"`
}

// GetStatus asks a machine for its status.
func GetStatus(name string) (Status, error) {
	m, err := Ctl(name, "STATUS")
	if err != nil {
		return Status{}, err
	}
	i := func(k string) int64 { v, _ := strconv.ParseInt(m[k], 10, 64); return v }
	// The engine is confined and cannot read /proc; its memory figures are read here.
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", i("pid"))); err == nil {
		kb := func(key string) int64 {
			for _, line := range strings.Split(string(data), "\n") {
				if rest, ok := strings.CutPrefix(line, key); ok {
					v, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
					return v
				}
			}
			return 0
		}
		m["rss_kb"] = strconv.FormatInt(kb("Rss:"), 10)
		m["pss_kb"] = strconv.FormatInt(kb("Pss:"), 10)
		m["private_kb"] = strconv.FormatInt(kb("Private_Dirty:")+kb("Private_Clean:"), 10)
	}
	up, _ := strconv.ParseFloat(m["uptime_ms"], 64)
	return Status{Name: m["name"], PID: int(i("pid")), State: m["state"], CPUs: int(i("cpus")), MemMiB: int(i("mem_mib")),
		RSSKB: i("rss_kb"), PSSKB: i("pss_kb"), PrivateKB: i("private_kb"), ReturnedKB: i("returned_kb"), Agent: m["agent"] == "1", UptimeS: up / 1000}, nil
}

// Clone makes a live copy of a running machine.
func Clone(from, name string) (map[string]string, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid name %q: use 1 to 40 lowercase letters, digits or dashes", name)
	}
	return Ctl(from, "CLONE "+name)
}

// Stop turns a machine off and removes its directory.
func Stop(name string) error {
	_, err := Ctl(name, "STOP")
	for i := 0; i < 200 && Alive(name); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	os.RemoveAll(Dir(name))
	return err
}

// List returns the names of running machines, sorted.
func List() []string {
	entries, _ := os.ReadDir(filepath.Join(Home(), "vms"))
	var names []string
	for _, e := range entries {
		if e.IsDir() && ValidName(e.Name()) && Alive(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// Meta reads the small description the engine writes next to each machine.
func Meta(name string) map[string]string {
	out := map[string]string{}
	data, _ := os.ReadFile(filepath.Join(Dir(name), "meta"))
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}
