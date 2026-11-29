// Package fleet manages desktops: machines copied from one running template. It keeps
// them within the computer's memory, pauses the idle ones, wakes them on the next action
// and records what agents and people do on them.
package fleet

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JustVugg/bunshin/internal/agent"
	"github.com/JustVugg/bunshin/internal/engine"
	"github.com/JustVugg/bunshin/internal/proxy"
)

// TemplateName is the machine every desktop is copied from.
const TemplateName = "template"

// Config holds the limits. FromEnv fills it from BUNSHIN_* variables.
type Config struct {
	ReserveMB   int           // memory always left free for the computer itself
	DesktopMB   int           // memory budgeted for each desktop
	MaxDesktops int           // hard cap on running desktops, 0 for none
	IdlePause   time.Duration // pause desktops idle this long, 0 to never pause
	IdleStop    time.Duration // save to disk and stop desktops idle this long, 0 to never
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v >= 0 {
		return v
	}
	return def
}

// FromEnv reads the configuration from the environment.
func FromEnv() Config {
	c := Config{ReserveMB: envInt("BUNSHIN_RESERVE_MB", 2048), DesktopMB: envInt("BUNSHIN_DESKTOP_MB", 512),
		MaxDesktops: envInt("BUNSHIN_MAX_DESKTOPS", 0), IdlePause: 10 * time.Minute}
	if d, err := time.ParseDuration(os.Getenv("BUNSHIN_IDLE_STOP")); err == nil && d > 0 {
		c.IdleStop = d
	}
	if v := os.Getenv("BUNSHIN_IDLE_PAUSE"); v != "" {
		if v == "0" {
			c.IdlePause = 0
		} else if d, err := time.ParseDuration(v); err == nil {
			c.IdlePause = d
		}
	}
	return c
}

// Desktop is one machine of the fleet.
type Desktop struct {
	Name    string
	Created time.Time

	mu         sync.Mutex
	client     *agent.Client
	lastActive time.Time
	actingTill time.Time // an agent acted on it a moment ago
	humanTill  time.Time // a person has taken control
	lastAction string
	lastJPEG   []byte // latest picture, shown while the desktop is paused
	lastHash   uint64
	cpuTicks   int64
	cpuAt      time.Time
	cpuPct     float64
}

// Fleet is the set of desktops on this computer.
type Fleet struct {
	Config   Config
	Policy   *proxy.Policy
	Activity *Activity

	mu       sync.Mutex
	desktops map[string]*Desktop
}

// New adopts the machines already running, so a restarted daemon picks up where the
// previous one left off.
func New(cfg Config, policy *proxy.Policy) *Fleet {
	f := &Fleet{Config: cfg, Policy: policy, Activity: newActivity(), desktops: map[string]*Desktop{}}
	f.sync()
	go f.idleLoop()
	go f.guard()
	return f
}

func (f *Fleet) adopt(name string) *Desktop {
	created := time.Now()
	if st, err := os.Stat(engine.Dir(name)); err == nil {
		created = st.ModTime()
	}
	d := &Desktop{Name: name, Created: created, lastActive: time.Now()}
	f.mu.Lock()
	f.desktops[name] = d
	f.mu.Unlock()
	// Connect right away: the desktop's network runs over this connection, and a browser
	// inside must not wait for somebody to act on the desktop first.
	go f.conn(d)
	return d
}

// sync makes the fleet match the machines that are really there: it adopts the ones it
// did not know (started by another daemon) and forgets the ones that are gone.
func (f *Fleet) sync() {
	alive := map[string]bool{}
	for _, name := range engine.List() {
		alive[name] = true
		f.mu.Lock()
		_, known := f.desktops[name]
		f.mu.Unlock()
		if !known && (name == TemplateName || engine.Meta(name)["parent"] != "") {
			f.adopt(name)
		}
	}
	for _, d := range f.snapshot() {
		if !alive[d.Name] {
			f.forget(d.Name)
		}
	}
}

func (f *Fleet) get(name string) (*Desktop, error) {
	if !engine.ValidName(name) { // names become file paths: nothing else gets through
		return nil, fmt.Errorf("invalid desktop name %q: use 1 to 40 lowercase letters, digits or dashes", name)
	}
	f.mu.Lock()
	d := f.desktops[name]
	f.mu.Unlock()
	if d == nil && engine.Alive(name) && (name == TemplateName || engine.Meta(name)["parent"] != "") {
		d = f.adopt(name)
	}
	if d == nil || !engine.Alive(name) {
		if d != nil {
			f.forget(name)
		}
		if f.isStopped(name) {
			return nil, errStopped
		}
		if name == TemplateName {
			return nil, errors.New("the template is not running: run 'bunshin init' first")
		}
		return nil, fmt.Errorf("there is no desktop named %q (list_desktops shows the ones that exist)", name)
	}
	return d, nil
}

func (f *Fleet) forget(name string) {
	f.mu.Lock()
	d := f.desktops[name]
	delete(f.desktops, name)
	f.mu.Unlock()
	if d != nil {
		d.mu.Lock()
		if d.client != nil {
			d.client.Close()
		}
		d.mu.Unlock()
	}
}

var errStopped = errors.New("the desktop is stopped")

func (f *Fleet) isStopped(name string) bool {
	_, err := os.Stat(engine.SavedPath(name))
	return err == nil && !engine.Alive(name)
}

// Stop saves a desktop to disk and turns it off. It uses no memory and no CPU until it
// is started again, and it survives a restart of the computer. Once started again it no
// longer shares memory with the template: it is a machine of its own.
func (f *Fleet) Stop(ctx context.Context, name string) (string, error) {
	if name == TemplateName {
		return "", errors.New("the template is not a desktop: use 'bunshin template stop'")
	}
	d, err := f.get(name)
	if err != nil {
		if errors.Is(err, errStopped) {
			return "already stopped", nil
		}
		return "", err
	}
	st, err := engine.GetStatus(name)
	if err != nil {
		return "", err
	}
	if st.State == "running" {
		// Shed what can be shed first, so the file is as small as it can be.
		if c, err := f.conn(d); err == nil {
			tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if c.Trim(tctx) == nil {
				time.Sleep(2500 * time.Millisecond) // the guest reports free memory a moment later
			}
			cancel()
			wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			f.WatchJPEG(wctx, name, 0)
			cancel()
		}
		if _, err := engine.Ctl(name, "PAUSE"); err != nil {
			return "", err
		}
	}
	size, encrypted, err := engine.Save(name)
	if err != nil {
		return "", fmt.Errorf("cannot save %s: %w", name, err)
	}
	d.mu.Lock()
	jpg := d.lastJPEG
	d.mu.Unlock()
	if jpg != nil {
		os.WriteFile(engine.SavedPath(name)+".jpg", jpg, 0o600)
	}
	f.forget(name)
	engine.Stop(name)
	how := ""
	if encrypted {
		how = ", encrypted"
	}
	return fmt.Sprintf("saved in %d MB%s", size>>20, how), nil
}

// wake starts a stopped desktop again from its file.
func (f *Fleet) wake(ctx context.Context, name string) error {
	if err := f.room(1); err != nil {
		return fmt.Errorf("cannot start %s: %w", name, err)
	}
	if err := engine.Restore(name); err != nil {
		return err
	}
	if _, err := engine.Ctl(name, "SEAL"); err != nil {
		engine.Stop(name)
		return fmt.Errorf("the desktop could not be sealed: %w", err)
	}
	d := f.adopt(name)
	c, err := f.conn(d)
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := c.SetTime(sctx, time.Now()); err != nil {
		return fmt.Errorf("the desktop did not answer after starting: %w", err)
	}
	os.Remove(engine.SavedPath(name))
	os.Remove(engine.SavedPath(name) + ".jpg")
	return nil
}

// conn returns the agent connection of a desktop, opening it when needed.
func (f *Fleet) conn(d *Desktop) (*agent.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client != nil {
		select {
		case <-d.client.Done():
			d.client = nil
		default:
			return d.client, nil
		}
	}
	c, err := agent.Dial(d.Name, func(s *agent.Stream) { f.Policy.Serve(s) })
	if err != nil {
		return nil, err
	}
	d.client = c
	return c, nil
}

// Agent returns the agent of a desktop for an action: it wakes the desktop if it is
// paused and counts as activity.
func (f *Fleet) Agent(ctx context.Context, name string) (*agent.Client, error) {
	// Whatever happens in the template is in every desktop copied from it afterwards: a
	// login, a cookie, a file. So nobody acts on the template: not agents, not people.
	if name == TemplateName {
		return nil, errors.New("the template cannot be used as a desktop: create one with create_desktop and work there")
	}
	d, err := f.get(name)
	if errors.Is(err, errStopped) {
		if err = f.wake(ctx, name); err == nil {
			d, err = f.get(name)
		}
	}
	if err != nil {
		return nil, err
	}
	st, err := engine.GetStatus(name)
	if err != nil {
		return nil, err
	}
	if st.State == "paused" {
		if name != TemplateName {
			if err := f.room(1); err != nil {
				return nil, fmt.Errorf("cannot wake %s: %w", name, err)
			}
		}
		if _, err := engine.Ctl(name, "RESUME"); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	d.lastActive = time.Now()
	d.mu.Unlock()
	return f.conn(d)
}

// ---- template

// TemplateOptions describes the template machine.
type TemplateOptions struct {
	Image  string
	Kernel string
	MemMiB int
	CPUs   int
}

// StartTemplate boots the template from a disk image and waits until its desktop has
// settled. The template is then paused: it only exists to be copied.
func (f *Fleet) StartTemplate(ctx context.Context, o TemplateOptions, progress func(string)) error {
	if engine.Alive(TemplateName) {
		return errors.New("the template is already running ('bunshin template stop' turns it off)")
	}
	if o.MemMiB == 0 {
		o.MemMiB = 2048
	}
	if o.CPUs == 0 {
		o.CPUs = 2
	}
	progress("starting the template machine")
	if err := engine.Start(engine.Options{Name: TemplateName, Kernel: o.Kernel, Disk: o.Image, MemMiB: o.MemMiB, CPUs: o.CPUs}); err != nil {
		return err
	}
	d := f.adopt(TemplateName)
	fail := func(err error) error {
		f.forget(TemplateName)
		engine.Stop(TemplateName)
		return err
	}
	c, err := f.conn(d)
	if err != nil {
		return fail(err)
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = c.Ping(pctx)
	cancel()
	if err != nil {
		return fail(fmt.Errorf("the agent in the template did not answer: %w", err))
	}
	progress("waiting for the desktop to settle")
	// Ready means: the screen can be captured and has stopped changing for a while.
	var last uint64
	stable, deadline := 0, time.Now().Add(120*time.Second)
	for stable < 8 {
		if time.Now().After(deadline) {
			if last == 0 {
				return fail(errors.New("no screen appeared in the template: does the image start an X server on display :1?"))
			}
			break // a screen that keeps changing (a clock, an animation) is still a desktop
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		s, _, err := c.Screenshot(sctx, 0)
		cancel()
		if err != nil {
			continue
		}
		if s.Hash == last {
			stable++
		} else {
			stable, last = 0, s.Hash
		}
	}
	if _, err := engine.Ctl(TemplateName, "PAUSE"); err != nil {
		return fail(err)
	}
	progress("the template is ready")
	return nil
}

// StopTemplate turns the template off. Desktops already copied from it keep running.
func (f *Fleet) StopTemplate() error {
	f.forget(TemplateName)
	return engine.Stop(TemplateName)
}

// ---- memory

func memAvailableMB() int {
	data, _ := os.ReadFile("/proc/meminfo")
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			kb, _ := strconv.Atoi(strings.Fields(rest)[0])
			return kb / 1024
		}
	}
	return 0
}

// headroomMB is the memory that can still be promised to new desktops: what is free,
// minus the reserve, minus what running desktops may still grow into. A fresh copy uses
// almost nothing and grows as it works, so counting only what is used today would
// overbook the computer.
func (f *Fleet) headroomMB() (free, running int) {
	free = memAvailableMB() - f.Config.ReserveMB
	for _, d := range f.snapshot() {
		if d.Name == TemplateName {
			continue
		}
		st, err := engine.GetStatus(d.Name)
		if err != nil || st.State != "running" {
			continue
		}
		running++
		if grow := f.Config.DesktopMB - int(st.PrivateKB/1024); grow > 0 {
			free -= grow
		}
	}
	return free, running
}

// room checks that n more running desktops fit.
func (f *Fleet) room(n int) error {
	free, running := f.headroomMB()
	if f.Config.MaxDesktops > 0 && running+n > f.Config.MaxDesktops {
		return fmt.Errorf("the limit of %d running desktops is reached (BUNSHIN_MAX_DESKTOPS): pause or delete one first",
			f.Config.MaxDesktops)
	}
	if free < n*f.Config.DesktopMB {
		return fmt.Errorf("not enough free memory: %d MB can be given to desktops and %d MB are needed. "+
			"Pause or delete desktops you no longer need", max(free, 0), n*f.Config.DesktopMB)
	}
	return nil
}

// ---- lifecycle

// Create makes a new desktop by copying the template.
func (f *Fleet) Create(ctx context.Context, name string) (time.Duration, error) {
	start := time.Now()
	if !engine.ValidName(name) {
		return 0, fmt.Errorf("invalid name %q: use 1 to 40 lowercase letters, digits or dashes", name)
	}
	if name == TemplateName {
		return 0, errors.New("\"template\" is reserved: choose another name")
	}
	if engine.Alive(name) || f.isStopped(name) {
		return 0, fmt.Errorf("a desktop named %q already exists", name)
	}
	if !engine.Alive(TemplateName) {
		return 0, errors.New("the template is not running: run 'bunshin init' first")
	}
	if err := f.room(1); err != nil {
		return 0, err
	}
	if _, err := engine.Clone(TemplateName, name); err != nil {
		return 0, err
	}
	d := f.adopt(name)
	fail := func(err error) (time.Duration, error) {
		f.forget(name)
		engine.Stop(name)
		return 0, err
	}
	// A copy of a paused template is born paused.
	if _, err := engine.Ctl(name, "RESUME"); err != nil {
		return fail(err)
	}
	c, err := f.conn(d)
	if err != nil {
		return fail(err)
	}
	entropy := make([]byte, 64)
	rand.Read(entropy)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := c.Cloned(cctx, name, entropy); err != nil {
		return fail(fmt.Errorf("the new desktop did not answer: %w", err))
	}
	// A desktop makes no copies, so its engine gives up the sight of its siblings' files.
	if _, err := engine.Ctl(name, "SEAL"); err != nil {
		return fail(fmt.Errorf("the new desktop could not be sealed: %w", err))
	}
	return time.Since(start), nil
}

// Delete stops a desktop and removes everything it had.
func (f *Fleet) Delete(name string) error {
	if name == TemplateName {
		return errors.New("the template is not a desktop: use 'bunshin template stop'")
	}
	if _, err := f.get(name); err != nil {
		if errors.Is(err, errStopped) {
			os.Remove(engine.SavedPath(name) + ".jpg")
			return os.Remove(engine.SavedPath(name))
		}
		return err
	}
	f.forget(name)
	return engine.Stop(name)
}

// Pause freezes a desktop: no CPU, everything kept.
func (f *Fleet) Pause(name string) error {
	if _, err := f.get(name); err != nil {
		if errors.Is(err, errStopped) {
			return nil
		}
		return err
	}
	// Keep a last picture: it is what the console shows while the desktop sleeps.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	f.WatchJPEG(ctx, name, 0)
	cancel()
	_, err := engine.Ctl(name, "PAUSE")
	return err
}

// Resume wakes a paused desktop.
func (f *Fleet) Resume(ctx context.Context, name string) error {
	_, err := f.Agent(ctx, name)
	return err
}

func (f *Fleet) snapshot() []*Desktop {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*Desktop, 0, len(f.desktops))
	for _, d := range f.desktops {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// guard keeps the computer alive when desktops grow past what was budgeted for them. A
// desktop may use up to all the memory of its machine, and a page gone wrong (or a hostile
// one) will. When free memory falls under half the reserve, the largest running desktop
// is paused, then the next, until the computer breathes again. Paused, a desktop keeps
// what it has but takes no more.
func (f *Fleet) guard() {
	// A machine can dirty a gigabyte or two each second. Looking five times a second, and
	// acting while half the reserve is still free, leaves a wide margin before the computer
	// itself feels it.
	for range time.Tick(200 * time.Millisecond) {
		for memAvailableMB() < f.Config.ReserveMB/2 {
			var worst string
			var size int64
			for _, d := range f.snapshot() {
				if d.Name == TemplateName {
					continue
				}
				if st, err := engine.GetStatus(d.Name); err == nil && st.State == "running" && st.PrivateKB > size {
					worst, size = d.Name, st.PrivateKB
				}
			}
			if worst == "" {
				break
			}
			if _, err := engine.Ctl(worst, "PAUSE"); err != nil {
				break
			}
			f.Activity.Add(worst, "fleet", "pause", fmt.Sprintf("the computer is short of memory (this desktop holds %d MB)", size/1024))
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func (f *Fleet) idleLoop() {
	for range time.Tick(15 * time.Second) {
		if f.Config.IdlePause == 0 && f.Config.IdleStop == 0 {
			continue
		}
		for _, d := range f.snapshot() {
			if d.Name == TemplateName {
				continue
			}
			d.mu.Lock()
			idle := time.Since(d.lastActive)
			d.mu.Unlock()
			if f.Config.IdleStop > 0 && idle >= f.Config.IdleStop {
				if _, err := f.Stop(context.Background(), d.Name); err == nil {
					f.Activity.Add(d.Name, "fleet", "stop", "idle for "+f.Config.IdleStop.String())
				}
				continue
			}
			if f.Config.IdlePause == 0 || idle < f.Config.IdlePause {
				continue
			}
			if st, err := engine.GetStatus(d.Name); err == nil && st.State == "running" {
				// Before it sleeps, the desktop hands back the memory it is not using.
				if c, err := f.conn(d); err == nil {
					tctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					if c.Trim(tctx) == nil {
						time.Sleep(2500 * time.Millisecond)
					}
					cancel()
				}
				if err := f.Pause(d.Name); err == nil {
					f.Activity.Add(d.Name, "fleet", "pause", "idle for "+f.Config.IdlePause.String())
				}
			}
		}
	}
}

// ---- information

// Info describes a desktop.
type Info struct {
	Name       string  `json:"name"`
	State      string  `json:"state"`
	MemoryMB   float64 `json:"memory_mb"`   // memory it alone uses
	SharedMB   float64 `json:"shared_mb"`   // its share of memory common to the fleet
	ReturnedMB float64 `json:"returned_mb"` // memory it has given back to the host
	DiskMB     float64 `json:"disk_mb"`     // size on disk, for a stopped desktop
	CPUPercent float64 `json:"cpu_percent"`
	AgeS       int     `json:"age_s"`
	IdleS      int     `json:"idle_s"`
	Acting     bool    `json:"acting"`
	Human      bool    `json:"human"`
	LastAction string  `json:"last_action,omitempty"`
}

func procTicks(pid int) int64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(data)
	if i := strings.LastIndexByte(s, ')'); i >= 0 {
		fields := strings.Fields(s[i+1:])
		if len(fields) > 13 {
			u, _ := strconv.ParseInt(fields[11], 10, 64)
			k, _ := strconv.ParseInt(fields[12], 10, 64)
			return u + k
		}
	}
	return 0
}

func (f *Fleet) info(d *Desktop) (Info, bool) {
	st, err := engine.GetStatus(d.Name)
	if err != nil {
		f.forget(d.Name)
		return Info{}, false
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if ticks := procTicks(st.PID); !d.cpuAt.IsZero() && now.Sub(d.cpuAt) > 500*time.Millisecond {
		d.cpuPct = float64(ticks-d.cpuTicks) / now.Sub(d.cpuAt).Seconds() // ticks are 1/100 s: this is percent of a core
		d.cpuTicks, d.cpuAt = ticks, now
	} else if d.cpuAt.IsZero() {
		d.cpuTicks, d.cpuAt = ticks, now
	}
	return Info{Name: d.Name, State: st.State, ReturnedMB: float64(st.ReturnedKB) / 1024, MemoryMB: float64(st.PrivateKB) / 1024, SharedMB: float64(st.PSSKB-st.PrivateKB) / 1024,
		CPUPercent: d.cpuPct, AgeS: int(now.Sub(d.Created).Seconds()), IdleS: int(now.Sub(d.lastActive).Seconds()),
		Acting: now.Before(d.actingTill), Human: now.Before(d.humanTill), LastAction: d.lastAction}, true
}

// List describes every desktop. The template is not one of them.
func (f *Fleet) List() []Info {
	f.sync()
	out := []Info{}
	for _, d := range f.snapshot() {
		if d.Name == TemplateName {
			continue
		}
		if i, ok := f.info(d); ok {
			out = append(out, i)
		}
	}
	for _, name := range engine.ListSaved() {
		if !engine.Alive(name) {
			i := Info{Name: name, State: "stopped"}
			if st, err := os.Stat(engine.SavedPath(name)); err == nil {
				i.DiskMB = float64(st.Size()) / (1 << 20)
				i.IdleS = int(time.Since(st.ModTime()).Seconds())
			}
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

// Status is the room this computer has for desktops.
type Status struct {
	Template      string  `json:"template"` // ready, or missing
	Running       int     `json:"running"`
	Paused        int     `json:"paused"`
	Stopped       int     `json:"stopped"`
	MoreFit       int     `json:"more_fit"`
	FreeMemoryMB  int     `json:"free_memory_mb"`
	ReserveMB     int     `json:"reserve_mb"`
	DesktopMB     int     `json:"desktop_mb"`
	MaxDesktops   int     `json:"max_desktops"`
	IdlePause     string  `json:"idle_pause"`
	FleetMemoryMB float64 `json:"fleet_memory_mb"` // memory used by all desktops and the template
	CPUs          int     `json:"cpus"`
}

// GetStatus reports the room for desktops.
func (f *Fleet) GetStatus() Status {
	s := Status{Template: "missing", FreeMemoryMB: memAvailableMB(), ReserveMB: f.Config.ReserveMB, DesktopMB: f.Config.DesktopMB,
		MaxDesktops: f.Config.MaxDesktops, IdlePause: f.Config.IdlePause.String(), CPUs: hostCPUs()}
	if f.Config.IdlePause == 0 {
		s.IdlePause = "off"
	}
	f.sync()
	for _, d := range f.snapshot() {
		st, err := engine.GetStatus(d.Name)
		if err != nil {
			continue
		}
		s.FleetMemoryMB += float64(st.PSSKB) / 1024
		switch {
		case d.Name == TemplateName:
			s.Template = "ready"
		case st.State == "paused":
			s.Paused++
		default:
			s.Running++
		}
	}
	for _, name := range engine.ListSaved() {
		if !engine.Alive(name) {
			s.Stopped++
		}
	}
	free, running := f.headroomMB()
	if f.Config.DesktopMB > 0 {
		s.MoreFit = max(free/f.Config.DesktopMB, 0)
	}
	if f.Config.MaxDesktops > 0 {
		s.MoreFit = max(min(s.MoreFit, f.Config.MaxDesktops-running), 0)
	}
	return s
}

func hostCPUs() int { return runtime.NumCPU() }

// ---- screen

func toImage(s *agent.Screen) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, s.Width, s.Height))
	n := s.Width * s.Height * 4
	src, dst := s.Pixels[:n], img.Pix[:n]
	for i := 0; i < n; i += 4 {
		dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i+2], src[i+1], src[i], 0xff
	}
	return img
}

// ScreenshotPNG captures a desktop for an agent: it wakes it and counts as activity.
func (f *Fleet) ScreenshotPNG(ctx context.Context, name string) ([]byte, error) {
	c, err := f.Agent(ctx, name)
	if err != nil {
		return nil, err
	}
	s, _, err := c.Screenshot(ctx, 0)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, toImage(s)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ScreenshotJPEG captures a desktop as a JPEG of the given quality (1 to 100).
func (f *Fleet) ScreenshotJPEG(ctx context.Context, name string, quality int) ([]byte, error) {
	c, err := f.Agent(ctx, name)
	if err != nil {
		return nil, err
	}
	s, _, err := c.Screenshot(ctx, 0)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, toImage(s), &jpeg.Options{Quality: min(max(quality, 1), 100)}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Exists reports whether a desktop exists, in any state.
func (f *Fleet) Exists(name string) bool {
	_, err := f.get(name)
	return err == nil || errors.Is(err, errStopped)
}

// WatchJPEG is the console's view of a desktop. It never wakes a paused desktop and is
// not activity: watching must not keep desktops awake. known is the hash of the picture
// the viewer already has; when nothing changed it returns nil.
func (f *Fleet) WatchJPEG(ctx context.Context, name string, known uint64) ([]byte, uint64, error) {
	d, err := f.get(name)
	if errors.Is(err, errStopped) {
		if known == 1 {
			return nil, 1, nil
		}
		jpg, rerr := os.ReadFile(engine.SavedPath(name) + ".jpg")
		if rerr != nil {
			return nil, 1, nil
		}
		return jpg, 1, nil
	}
	if err != nil {
		return nil, 0, err
	}
	cached := func() ([]byte, uint64, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.lastHash == known && known != 0 {
			return nil, known, nil
		}
		return d.lastJPEG, d.lastHash, nil
	}
	st, err := engine.GetStatus(name)
	if err != nil {
		return nil, 0, err
	}
	if st.State != "running" {
		return cached()
	}
	c, err := f.conn(d)
	if err != nil {
		return nil, 0, err
	}
	d.mu.Lock()
	have := d.lastHash
	d.mu.Unlock()
	s, same, err := c.Screenshot(ctx, have)
	if err != nil {
		return nil, 0, err
	}
	if same {
		return cached()
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, toImage(s), &jpeg.Options{Quality: 80}); err != nil {
		return nil, 0, err
	}
	d.mu.Lock()
	d.lastJPEG, d.lastHash = buf.Bytes(), s.Hash
	d.mu.Unlock()
	return buf.Bytes(), s.Hash, nil
}

// ---- who is acting

// MarkAction records an action for the console and the activity log.
func (f *Fleet) MarkAction(name, source, action, detail string) {
	f.mu.Lock()
	d := f.desktops[name]
	f.mu.Unlock()
	if d != nil {
		d.mu.Lock()
		d.lastAction = strings.TrimSpace(action + " " + detail)
		if source != "human" {
			d.actingTill = time.Now().Add(2 * time.Second)
		}
		d.mu.Unlock()
	}
	f.Activity.Add(name, source, action, detail)
}

// TakeControl gives a desktop to a person, or back to the agents. While a person is in
// control, agents can look but not touch.
func (f *Fleet) TakeControl(name string, on bool) error {
	d, err := f.get(name)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if on {
		d.humanTill = time.Now().Add(2 * time.Minute)
	} else {
		d.humanTill = time.Time{}
	}
	d.mu.Unlock()
	if on {
		f.Activity.Add(name, "human", "take_control", "")
	} else {
		f.Activity.Add(name, "human", "release_control", "")
	}
	return nil
}

// HumanInput forwards a person's mouse and keyboard, keeping their control alive.
func (f *Fleet) HumanInput(ctx context.Context, name string, in *agent.Input) error {
	c, err := f.Agent(ctx, name)
	if err != nil {
		return err
	}
	f.mu.Lock()
	d := f.desktops[name]
	f.mu.Unlock()
	if d != nil {
		d.mu.Lock()
		d.humanTill = time.Now().Add(2 * time.Minute)
		d.mu.Unlock()
	}
	return c.SendInput(ctx, in)
}

// HumanInControl reports whether a person currently controls the desktop.
func (f *Fleet) HumanInControl(name string) bool {
	f.mu.Lock()
	d := f.desktops[name]
	f.mu.Unlock()
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return time.Now().Before(d.humanTill)
}
