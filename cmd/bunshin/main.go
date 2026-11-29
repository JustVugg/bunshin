// bunshin: a fleet of Linux desktops for AI agents, on your own computer.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	agents "github.com/JustVugg/bunshin/internal/connect"
	"github.com/JustVugg/bunshin/internal/daemon"
	"github.com/JustVugg/bunshin/internal/engine"
	"github.com/JustVugg/bunshin/internal/fleet"
	"github.com/JustVugg/bunshin/internal/image"
	"github.com/JustVugg/bunshin/internal/mcp"
	"github.com/JustVugg/bunshin/internal/tools"
	"github.com/JustVugg/bunshin/skills"
)

const version = "0.1.0"

const usage = `bunshin ` + version + ` - a fleet of Linux desktops for AI agents

Getting ready
  doctor                         check this computer: KVM, kernel, engine, image
  init [--image FILE] [--mem MIB] [--cpus N]
                                 start the template every desktop is copied from
                                 (builds the desktop image first if there is none)
  image build [--tar FILE] [--size MB] [-o FILE]
                                 build the desktop image (downloads Debian packages)

Desktops
  create NAME...                 new desktops, each a live copy of the template
  list                           desktops and their state
  status                         room for more desktops on this computer
  pause NAME... | start NAME...  freeze a desktop, or wake it
  stop NAME...                   save a desktop to disk and turn it off; start brings it back
  rm NAME...                     delete desktops

Acting on a desktop
  screenshot NAME [-o FILE]      save the screen as a PNG
  click NAME X Y [--button right] [--double]
  move NAME X Y                  move the pointer
  drag NAME X1 Y1 X2 Y2
  scroll NAME X Y [up|down|left|right] [AMOUNT]
  type NAME TEXT                 type text into the focused window
  key NAME KEYS                  press keys: Return, ctrl+l, alt+Left ...
  exec NAME COMMAND...           run a shell command inside the desktop

For agents and people
  allow [SITE...]                with BUNSHIN_NET=ask: sites waiting for approval; approve some
  connect [AGENT...]             add bunshin to an agent's configuration (no name: list them)
  disconnect AGENT...            take it out again
  mcp [--http ADDR]              serve the tools over MCP (standard input/output, or HTTP)
  console [--addr ADDR]          watch every desktop live and take control
  cua-server [--addr ADDR] [--token T]
                                 serve the desktops through the Cua computer-server API
  skill                          print the skill that teaches an agent to use the fleet

Housekeeping
  template stop                  turn the template off (desktops keep running)
  daemon stop                    stop the background service (machines keep running)
  version
`

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "bunshin: "+format+"\n", a...)
	os.Exit(1)
}

// flags pulls --name value options (and bare --flags) out of the arguments.
func flags(argv []string, boolean ...string) (rest []string, opts map[string]string) {
	opts = map[string]string{}
	isBool := map[string]bool{}
	for _, b := range boolean {
		isBool[b] = true
	}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			return append(rest, argv[i+1:]...), opts
		}
		if a == "-o" {
			a = "--output"
		}
		if !strings.HasPrefix(a, "--") {
			rest = append(rest, a)
			continue
		}
		key := strings.TrimPrefix(a, "--")
		if k, v, ok := strings.Cut(key, "="); ok {
			opts[k] = v
		} else if isBool[key] {
			opts[key] = "true"
		} else if i+1 < len(argv) {
			opts[key] = argv[i+1]
			i++
		} else {
			fatal("option %s needs a value", a)
		}
	}
	return rest, opts
}

func atoi(s, what string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		fatal("%s must be a number, not %q", what, s)
	}
	return n
}

func need(args []string, n int, form string) {
	if len(args) < n {
		fatal("usage: bunshin %s", form)
	}
}

func connect() *daemon.Client {
	c, err := daemon.Connect()
	if err != nil {
		fatal("%v", err)
	}
	return c
}

// call runs a tool and prints its text. Returns the result for commands that want more.
func call(ctx context.Context, tool string, args map[string]any) tools.Result {
	res := connect().Call(ctx, "cli", tool, args)
	if res.IsError {
		fatal("%s", res.Text)
	}
	return res
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	cmd, argv := os.Args[1], os.Args[2:]
	noShot := map[string]any{"screenshot": false}
	with := func(base map[string]any, extra map[string]any) map[string]any {
		for k, v := range extra {
			base[k] = v
		}
		return base
	}

	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "version", "--version":
		fmt.Println(version)
	case "doctor":
		os.Exit(doctor())
	case "daemon":
		if len(argv) > 0 && argv[0] == "stop" {
			if !daemon.Running() {
				fmt.Println("no daemon is running")
				return
			}
			if err := connect().Shutdown(ctx); err != nil {
				fatal("%v", err)
			}
			fmt.Println("daemon stopped; machines keep running")
			return
		}
		if err := daemon.Run(ctx, version); err != nil {
			fatal("%v", err)
		}
	case "image":
		need(argv, 1, "image build [--tar FILE] [--size MB] [-o FILE]")
		if argv[0] != "build" {
			fatal("unknown image command %q", argv[0])
		}
		_, o := flags(argv[1:], "private")
		opts := image.Options{Output: o["output"], Tar: o["tar"], Setup: o["setup"], Kernel: o["kernel"], Private: o["private"] != "",
			Log: func(s string) { fmt.Println(s) }}
		if opts.Output == "" {
			opts.Output = image.DefaultPath()
		}
		if o["size"] != "" {
			opts.SizeMB = atoi(o["size"], "--size")
		}
		if o["mem"] != "" {
			opts.MemMiB = atoi(o["mem"], "--mem")
		}
		if err := image.Build(ctx, opts); err != nil {
			fatal("%v", err)
		}
	case "init":
		_, o := flags(argv)
		opts := fleet.TemplateOptions{Image: o["image"], Kernel: o["kernel"]}
		if o["mem"] != "" {
			opts.MemMiB = atoi(o["mem"], "--mem")
		}
		if o["cpus"] != "" {
			opts.CPUs = atoi(o["cpus"], "--cpus")
		}
		if opts.Image == "" {
			opts.Image = image.DefaultPath()
			if _, err := os.Stat(opts.Image); err != nil {
				fmt.Println("no desktop image yet: building one")
				if err := image.Build(ctx, image.Options{Output: opts.Image, Kernel: opts.Kernel, Log: func(s string) { fmt.Println(s) }}); err != nil {
					fatal("%v", err)
				}
			}
		}
		if st, err := os.Stat(opts.Image); err == nil && time.Since(st.ModTime()) > 30*24*time.Hour {
			fmt.Printf("note: this image is %d days old and its browser has had no security fixes since. Rebuild it with 'bunshin image build'.\n",
				int(time.Since(st.ModTime()).Hours()/24))
		}
		start := time.Now()
		fmt.Println("starting the template (the desktop boots once, here)")
		if err := connect().StartTemplate(ctx, opts); err != nil {
			fatal("%v", err)
		}
		fmt.Printf("template ready in %.1f s. Try: bunshin create a\n", time.Since(start).Seconds())
	case "template":
		need(argv, 1, "template stop")
		if argv[0] != "stop" {
			fatal("unknown template command %q", argv[0])
		}
		if err := connect().StopTemplate(ctx); err != nil {
			fatal("%v", err)
		}
		fmt.Println("template stopped")
	case "create", "rm", "delete", "pause", "start", "stop":
		need(argv, 1, cmd+" NAME...")
		tool := map[string]string{"create": "create_desktop", "rm": "delete_desktop", "delete": "delete_desktop",
			"pause": "pause_desktop", "start": "start_desktop", "stop": "stop_desktop"}[cmd]
		failed := false
		for _, name := range argv {
			res := connect().Call(ctx, "cli", tool, with(map[string]any{"name": name}, noShot))
			if res.IsError {
				fmt.Fprintf(os.Stderr, "bunshin: %s\n", res.Text)
				failed = true
			} else {
				fmt.Println(res.Text)
			}
		}
		if failed {
			os.Exit(1)
		}
	case "list", "ls":
		var out struct {
			Desktops []fleet.Info `json:"desktops"`
		}
		json.Unmarshal([]byte(call(ctx, "list_desktops", nil).Text), &out)
		if len(out.Desktops) == 0 {
			fmt.Println("no desktops. Create one with: bunshin create NAME")
			return
		}
		fmt.Printf("%-24s %-8s %10s %10s %6s %8s\n", "NAME", "STATE", "MEMORY", "SHARED", "CPU", "IDLE")
		for _, d := range out.Desktops {
			if d.State == "stopped" {
				fmt.Printf("%-24s %-8s %8.0f MB on disk\n", d.Name, d.State, d.DiskMB)
				continue
			}
			fmt.Printf("%-24s %-8s %8.0f MB %8.0f MB %5.1f%% %7ds\n", d.Name, d.State, d.MemoryMB, d.SharedMB, d.CPUPercent, d.IdleS)
		}
	case "status":
		var s fleet.Status
		json.Unmarshal([]byte(call(ctx, "fleet_status", nil).Text), &s)
		fmt.Printf("template         %s\n", s.Template)
		fmt.Printf("desktops         %d running, %d paused, %d stopped (on disk)\n", s.Running, s.Paused, s.Stopped)
		fmt.Printf("room             %d more desktops fit\n", s.MoreFit)
		fmt.Printf("free memory      %d MB (always kept free: %d MB)\n", s.FreeMemoryMB, s.ReserveMB)
		fmt.Printf("fleet memory     %.0f MB in use by the template and all desktops\n", s.FleetMemoryMB)
		fmt.Printf("per desktop      %d MB budgeted\n", s.DesktopMB)
		if s.MaxDesktops > 0 {
			fmt.Printf("limit            %d running desktops\n", s.MaxDesktops)
		}
		fmt.Printf("idle pause       %s\n", s.IdlePause)
	case "screenshot":
		rest, o := flags(argv)
		need(rest, 1, "screenshot NAME [-o FILE]")
		res := call(ctx, "screenshot", map[string]any{"desktop": rest[0]})
		out := o["output"]
		if out == "" {
			out = rest[0] + ".png"
		}
		if err := os.WriteFile(out, res.PNG, 0o644); err != nil {
			fatal("%v", err)
		}
		fmt.Println("wrote", out)
	case "click":
		rest, o := flags(argv, "double")
		need(rest, 3, "click NAME X Y [--button right] [--double]")
		fmt.Println(call(ctx, "click", with(map[string]any{"desktop": rest[0], "x": atoi(rest[1], "X"), "y": atoi(rest[2], "Y"),
			"button": o["button"], "double": o["double"] != ""}, noShot)).Text)
	case "move":
		need(argv, 3, "move NAME X Y")
		fmt.Println(call(ctx, "move_mouse", with(map[string]any{"desktop": argv[0], "x": atoi(argv[1], "X"), "y": atoi(argv[2], "Y")}, noShot)).Text)
	case "drag":
		need(argv, 5, "drag NAME X1 Y1 X2 Y2")
		fmt.Println(call(ctx, "drag", with(map[string]any{"desktop": argv[0], "from_x": atoi(argv[1], "X1"), "from_y": atoi(argv[2], "Y1"),
			"to_x": atoi(argv[3], "X2"), "to_y": atoi(argv[4], "Y2")}, noShot)).Text)
	case "scroll":
		need(argv, 3, "scroll NAME X Y [up|down|left|right] [AMOUNT]")
		a := map[string]any{"desktop": argv[0], "x": atoi(argv[1], "X"), "y": atoi(argv[2], "Y")}
		if len(argv) > 3 {
			a["direction"] = argv[3]
		}
		if len(argv) > 4 {
			a["amount"] = atoi(argv[4], "AMOUNT")
		}
		fmt.Println(call(ctx, "scroll", with(a, noShot)).Text)
	case "type":
		need(argv, 2, "type NAME TEXT")
		fmt.Println(call(ctx, "type_text", with(map[string]any{"desktop": argv[0], "text": strings.Join(argv[1:], " ")}, noShot)).Text)
	case "key":
		need(argv, 2, "key NAME KEYS")
		fmt.Println(call(ctx, "press_key", with(map[string]any{"desktop": argv[0], "keys": strings.Join(argv[1:], " ")}, noShot)).Text)
	case "cursor":
		need(argv, 1, "cursor NAME")
		fmt.Println(call(ctx, "cursor_position", map[string]any{"desktop": argv[0]}).Text)
	case "exec":
		need(argv, 2, "exec NAME COMMAND...")
		var r struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
		}
		json.Unmarshal([]byte(call(ctx, "run_command", map[string]any{"desktop": argv[0], "command": strings.Join(argv[1:], " "), "timeout_seconds": 600}).Text), &r)
		fmt.Print(r.Stdout)
		fmt.Fprint(os.Stderr, r.Stderr)
		os.Exit(r.ExitCode)
	case "console":
		_, o := flags(argv)
		addr := o["addr"]
		if addr == "" {
			addr = "127.0.0.1:7300"
		}
		url, err := connect().Console(ctx, addr)
		if err != nil {
			fatal("%v", err)
		}
		fmt.Println("the console is live at:")
		fmt.Println("  " + url)
	case "mcp":
		_, o := flags(argv)
		d := connect()
		if addr := o["http"]; addr != "" {
			url, err := d.ServeMCP(ctx, addr, os.Getenv("BUNSHIN_MCP_TOKEN"))
			if err != nil {
				fatal("%v", err)
			}
			fmt.Println("MCP endpoint:", url, "(send the token as: Authorization: Bearer ...)")
			return
		}
		s := &mcp.Server{Version: version, Call: func(ctx context.Context, tool string, args json.RawMessage) tools.Result {
			return d.Call(ctx, "mcp", tool, args)
		}}
		if err := s.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil {
			fatal("%v", err)
		}
	case "allow":
		ask, allowed, waiting, err := connect().Sites(ctx, argv)
		if err != nil {
			fatal("%v", err)
		}
		if !ask {
			fmt.Println("desktops reach any site (minus BUNSHIN_DENY). To approve sites one by one, restart the daemon with BUNSHIN_NET=ask")
			return
		}
		fmt.Printf("allowed (%d): %s\n", len(allowed), strings.Join(allowed, " "))
		if len(waiting) > 0 {
			fmt.Printf("waiting (%d): %s\n  approve with: bunshin allow SITE...\n", len(waiting), strings.Join(waiting, " "))
		}
	case "cua-server":
		_, o := flags(argv)
		addr, token := o["addr"], o["token"]
		if addr == "" {
			addr = "127.0.0.1:8000"
		}
		if token == "" {
			token = os.Getenv("BUNSHIN_CUA_TOKEN")
		}
		url, tok, err := connect().ServeCua(ctx, addr, token)
		if err != nil {
			fatal("%v", err)
		}
		fmt.Printf("Cua-compatible server: %s\n\n", url)
		fmt.Printf("cua-computer 0.5.19:        export CUA_API_KEY=%s CUA_API_BASE=%s CUA_API_BASE_URL=%s\n", tok, url, url)
		fmt.Printf("cua-sandbox 0.8 or earlier: export CUA_API_KEY=%s CUA_BASE_URL=%s\n", tok, url)
	case "connect", "disconnect":
		if len(argv) == 0 {
			fmt.Printf("%-24s %-14s %s\n", "AGENT", "STATE", "CONFIGURATION")
			for _, t := range agents.Targets() {
				state := "not found"
				if t.Connected {
					state = "connected"
				} else if t.Found {
					state = "not connected"
				}
				fmt.Printf("%-24s %-14s %s\n", t.ID, state, t.Where)
			}
			fmt.Println("\nconnect one with: bunshin connect AGENT   (the console has a button for each)")
			return
		}
		for _, id := range argv {
			t, err := agents.Find(id)
			if err == nil {
				if cmd == "connect" {
					err = t.Connect()
				} else {
					err = t.Disconnect()
				}
			}
			if err != nil {
				fatal("%v", err)
			}
			fmt.Printf("%s: %sed (%s). Restart the agent to pick it up.\n", t.Name, cmd, t.Where)
		}
	case "skill":
		fmt.Print(skills.Desktops)
	default:
		fmt.Fprintf(os.Stderr, "bunshin: unknown command %q\n\n", cmd)
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func doctor() int {
	bad := 0
	check := func(ok bool, what, advice string) {
		if ok {
			fmt.Printf("  ok    %s\n", what)
		} else {
			fmt.Printf("  FAIL  %s\n        %s\n", what, advice)
			bad++
		}
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err == nil {
		kvm.Close()
	}
	check(err == nil, "KVM is available to this user",
		"add yourself to the kvm group (sudo usermod -aG kvm $USER) and open a new session; on WSL2, nested virtualization must be on")
	vmm, err := engine.VMMPath()
	check(err == nil, "engine (bunshin-vmm) found"+ifOK(err, ": "+vmm), "build it with 'make' and keep it next to bunshin")
	kernel, err := engine.DefaultKernel()
	check(err == nil, "guest kernel found"+ifOK(err, ": "+kernel), "set BUNSHIN_KERNEL to a Linux bzImage; see docs/kernel.md")
	st, err := os.Stat(image.DefaultPath())
	check(err == nil, "desktop image built", "run 'bunshin init' (or 'bunshin image build') once")
	if err == nil {
		days := int(time.Since(st.ModTime()).Hours() / 24)
		check(days <= 30, fmt.Sprintf("desktop image is recent (%d days old)", days),
			"its browser has had no security fixes since it was built: rebuild with 'bunshin image build', then 'bunshin template stop' and 'bunshin init'")
	}
	check(engine.Alive(fleet.TemplateName), "template running", "run 'bunshin init'")
	if bad == 0 {
		fmt.Println("everything is ready")
		return 0
	}
	return 1
}

func ifOK(err error, s string) string {
	if err == nil {
		return s
	}
	return ""
}
