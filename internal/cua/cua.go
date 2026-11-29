// Package cua serves bunshin desktops through the API of Cua's computer-server, so
// programs written for Cua Cloud (cua-computer, cua-sandbox) can drive them unchanged:
// POST /cmd with a command and its parameters, and /v1/vms to create and manage machines.
//
// What it answers is matched to what those clients expect. The WebSocket API, clipboard,
// window management and terminals are not served.
package cua

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/JustVugg/bunshin/internal/agent"
	"github.com/JustVugg/bunshin/internal/engine"
	"github.com/JustVugg/bunshin/internal/fleet"
	"github.com/JustVugg/bunshin/internal/tools"
)

// Server is a running Cua-compatible endpoint.
type Server struct {
	URL   string
	Token string
	fleet *fleet.Fleet
	ver   string
	srv   *http.Server
}

type params map[string]any

func (p params) str(k string) (string, bool) { s, ok := p[k].(string); return s, ok }
func (p params) num(k string) (float64, bool) {
	switch v := p[k].(type) {
	case float64:
		return v, true
	case string:
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil
	}
	return 0, false
}
func (p params) int(k string, def int) int {
	if f, ok := p.num(k); ok {
		return int(f)
	}
	return def
}

type result map[string]any

// Start serves on addr. With an empty token one is made up; an address other than
// loopback needs a token chosen by the caller.
func Start(f *fleet.Fleet, version, addr, token string) (*Server, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); token == "" && host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("serving on %s needs a token: pass --token or set BUNSHIN_CUA_TOKEN", addr)
	}
	if token == "" {
		raw := make([]byte, 18)
		rand.Read(raw)
		token = base64.RawURLEncoding.EncodeToString(raw)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{URL: "http://" + ln.Addr().String(), Token: token, fleet: f, ver: version}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok", "server": "bunshin cua-server", "version": version})
	})
	for _, prefix := range []string{"", "/d/{name}"} {
		mux.HandleFunc("GET "+prefix+"/status", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{"status": "ok", "os_type": "linux", "features": []string{}})
		})
		mux.Handle("GET "+prefix+"/commands", s.auth(s.commands))
		mux.Handle("POST "+prefix+"/cmd", s.auth(s.cmd))
		for _, gone := range []string{"/ws", "/pty", "/playwright_exec"} {
			mux.HandleFunc(prefix+gone, func(w http.ResponseWriter, r *http.Request) {
				detail(w, http.StatusNotImplemented, "bunshin cua-server does not serve "+r.URL.Path+": commands go over POST /cmd")
			})
		}
	}
	mux.Handle("GET /v1/vms", s.auth(s.listVMs))
	mux.Handle("POST /v1/vms", s.auth(s.createVM))
	mux.Handle("GET /v1/vms/{name}", s.auth(s.getVM))
	mux.Handle("DELETE /v1/vms/{name}", s.auth(s.deleteVM))
	mux.Handle("POST /v1/vms/{name}/{action}", s.auth(s.actVM))
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go s.srv.Serve(ln)
	return s, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// detail answers errors the way FastAPI does, which is what Cua clients read.
func detail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"detail": msg})
}

// auth takes the token as "Authorization: Bearer" (cua-sandbox) or "X-API-Key" (cua-computer).
func (s *Server) auth(next http.HandlerFunc) http.Handler {
	ok := func(v string) bool { return v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(s.Token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, bearer, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !(strings.EqualFold(scheme, "Bearer") && ok(strings.TrimSpace(bearer))) && !ok(r.Header.Get("X-API-Key")) {
			detail(w, http.StatusUnauthorized, "API key required: send the bunshin cua-server token as X-API-Key or Authorization: Bearer (CUA_API_KEY)")
			return
		}
		next(w, r)
	})
}

// named finds the desktop a request is about: the /d/NAME path, the header both Cua
// clients send, or the only desktop there is.
func (s *Server) named(r *http.Request) (string, error) {
	for _, v := range []string{r.PathValue("name"), r.Header.Get("X-Container-Name"), r.Header.Get("X-VM-Name")} {
		if v != "" {
			return v, nil
		}
	}
	all := s.fleet.List()
	if len(all) == 1 {
		return all[0].Name, nil
	}
	names := make([]string, len(all))
	for i, d := range all {
		names[i] = d.Name
	}
	return "", fmt.Errorf("which desktop? set X-Container-Name (the Computer or Sandbox name) or use /d/NAME/cmd; desktops: %s",
		strings.Join(names, ", "))
}

var aliases = map[string]string{
	"type": "type_text", "key": "press_key", "tap": "left_click", "click": "left_click",
	"shell": "run_command", "exec": "run_command", "read_file": "read_text", "write_file": "write_text",
	"ls": "list_dir", "mkdir": "create_dir", "rm": "delete_file", "rmdir": "delete_dir",
}

// Commands Cua had that are not served here: they fail by name instead of as unknown.
var notServed = map[string]bool{"copy_to_clipboard": true, "set_clipboard": true, "open": true, "launch": true,
	"set_wallpaper": true, "get_current_window_id": true, "get_application_windows": true, "get_window_name": true,
	"get_window_size": true, "get_window_position": true, "set_window_size": true, "set_window_position": true,
	"maximize_window": true, "minimize_window": true, "activate_window": true, "close_window": true,
	"get_active_window_bounds": true, "get_active_window_title": true, "diorama_cmd": true}

var commandNames = []string{"version", "screenshot", "get_screen_size", "get_cursor_position", "get_desktop_environment",
	"get_accessibility_tree", "find_element", "left_click", "right_click", "double_click", "move_cursor", "mouse_down",
	"mouse_up", "drag_to", "drag", "type_text", "press_key", "hotkey", "key_down", "key_up", "scroll", "scroll_down",
	"scroll_up", "scroll_direction", "run_command", "file_exists", "directory_exists", "list_dir", "read_text", "write_text",
	"read_bytes", "write_bytes", "get_file_size", "delete_file", "create_dir", "delete_dir"}

func (s *Server) commands(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{}
	for _, n := range commandNames {
		out[n] = map[string]any{"params": []any{}}
	}
	writeJSON(w, 200, map[string]any{"commands": out, "aliases": aliases})
}

// cmd runs one command. Like Cua's server it answers text/plain with one "data: <json>"
// frame, and reports a failed action as HTTP 200 with "success": false.
func (s *Server) cmd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Command string `json:"command"`
		Params  params `json:"params"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&body); err != nil {
		detail(w, http.StatusBadRequest, "Invalid JSON body: "+err.Error())
		return
	}
	name := strings.TrimSpace(body.Command)
	if a, ok := aliases[name]; ok {
		name = a
	}
	if body.Params == nil {
		body.Params = params{}
	}
	known := false
	for _, n := range commandNames {
		known = known || n == name
	}
	var res result
	var err error
	switch {
	case name == "":
		detail(w, http.StatusBadRequest, "Command is required")
		return
	case notServed[name]:
		err = fmt.Errorf("%s is not supported by bunshin cua-server yet", name)
	case !known:
		detail(w, http.StatusBadRequest, fmt.Sprintf("Unknown command: %s. GET /commands lists the ones served.", name))
		return
	default:
		res, err = s.run(r, name, body.Params)
	}
	out := map[string]any{"success": err == nil}
	if err != nil {
		out["error"] = err.Error()
	}
	for k, v := range res {
		out[k] = v
	}
	data, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	io.WriteString(w, "data: "+string(data)+"\n\n")
}

func point(p params) (int, int, error) {
	x, okx := p.num("x")
	y, oky := p.num("y")
	if !okx || !oky {
		return 0, 0, fmt.Errorf("x and y are required")
	}
	if x < 0 || int(x) >= tools.Width || y < 0 || int(y) >= tools.Height {
		return 0, 0, fmt.Errorf("the point (%d, %d) is outside the %dx%d screen", int(x), int(y), tools.Width, tools.Height)
	}
	return int(x), int(y), nil
}

func buttonOf(p params, def int) (int, error) {
	name, _ := p.str("button")
	b, ok := map[string]int{"": def, "left": 1, "middle": 2, "right": 3}[strings.ToLower(name)]
	if !ok {
		return 0, fmt.Errorf("button must be left, middle or right")
	}
	return b, nil
}

func (s *Server) run(r *http.Request, name string, p params) (result, error) {
	ctx := r.Context()
	if name == "version" {
		return result{"protocol": 1, "package": "bunshin-" + s.ver}, nil
	}
	desktop, err := s.named(r)
	if err != nil {
		return nil, err
	}
	if !s.fleet.Exists(desktop) {
		return nil, fmt.Errorf("no desktop named %q: create it with 'bunshin create %s' or POST /v1/vms", desktop, desktop)
	}
	switch name { // answers that need no running desktop
	case "get_screen_size":
		return result{"size": map[string]int{"width": tools.Width, "height": tools.Height}}, nil
	case "get_desktop_environment":
		return result{"environment": "openbox"}, nil
	case "get_accessibility_tree":
		return result{"tree": map[string]any{"role": "Window", "title": "Linux Window", "position": map[string]int{"x": 0, "y": 0},
			"size": map[string]int{"width": tools.Width, "height": tools.Height}, "children": []any{}}}, nil
	case "find_element":
		return result{"success": false, "message": "Element search not supported on Linux"}, nil
	}
	c, err := s.fleet.Agent(ctx, desktop) // wakes a paused or stopped desktop
	if err != nil {
		return nil, err
	}
	input := func(detail string, in *agent.Input) (result, error) {
		if s.fleet.HumanInControl(desktop) {
			return nil, fmt.Errorf("a person has taken control of %s in the console: input is on hold until they give it back", desktop)
		}
		s.fleet.MarkAction(desktop, "cua", name, detail)
		return nil, c.SendInput(ctx, in)
	}
	sh := func(script string, args ...string) (agent.ExecResult, error) {
		return c.Exec(ctx, agent.ExecRequest{Argv: append([]string{"/bin/sh", "-c", script, "sh"}, args...), Timeout: 30 * time.Second})
	}
	path, _ := p.str("path")
	needPath := func() error {
		if path == "" {
			return fmt.Errorf("path is required")
		}
		return nil
	}
	simple := func(script string) (result, error) {
		if err := needPath(); err != nil {
			return nil, err
		}
		res, err := sh(script, path)
		if err == nil && res.ExitCode != 0 {
			err = fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
		}
		return nil, err
	}

	switch name {
	case "screenshot":
		format, _ := p.str("format")
		var img []byte
		switch strings.ToLower(format) {
		case "", "png":
			format = "png"
			img, err = s.fleet.ScreenshotPNG(ctx, desktop)
		case "jpeg", "jpg":
			format = "jpeg"
			img, err = s.fleet.ScreenshotJPEG(ctx, desktop, p.int("quality", 95))
		default:
			return nil, fmt.Errorf("format must be png or jpeg")
		}
		if err != nil {
			return nil, err
		}
		return result{"image_data": base64.StdEncoding.EncodeToString(img), "format": format}, nil
	case "get_cursor_position":
		x, y, _, _, err := c.Cursor(ctx)
		return result{"position": map[string]int{"x": x, "y": y}}, err
	case "left_click", "right_click", "double_click":
		button, err := buttonOf(p, map[string]int{"left_click": 1, "right_click": 3, "double_click": 1}[name])
		if err != nil {
			return nil, err
		}
		in := &agent.Input{}
		at := "at the pointer"
		if _, has := p["x"]; has {
			x, y, err := point(p)
			if err != nil {
				return nil, err
			}
			in.Move(x, y)
			at = fmt.Sprintf("(%d, %d)", x, y)
		}
		in.Click(button)
		if name == "double_click" {
			in.Delay(60 * time.Millisecond).Click(button)
		}
		return input(at, in)
	case "move_cursor":
		x, y, err := point(p)
		if err != nil {
			return nil, err
		}
		return input(fmt.Sprintf("(%d, %d)", x, y), (&agent.Input{}).Move(x, y))
	case "mouse_down", "mouse_up":
		button, err := buttonOf(p, 1)
		if err != nil {
			return nil, err
		}
		in := &agent.Input{}
		if _, has := p["x"]; has {
			x, y, err := point(p)
			if err != nil {
				return nil, err
			}
			in.Move(x, y)
		}
		return input("", in.Button(button, name == "mouse_down"))
	case "drag_to", "drag":
		button, err := buttonOf(p, 1)
		if err != nil {
			return nil, err
		}
		var pts [][2]int
		if name == "drag_to" {
			x, y, err := point(p)
			if err != nil {
				return nil, err
			}
			cx, cy, _, _, err := c.Cursor(ctx)
			if err != nil {
				return nil, err
			}
			pts = [][2]int{{cx, cy}, {x, y}}
		} else {
			raw, _ := p["path"].([]any)
			for _, e := range raw {
				var q params
				switch v := e.(type) {
				case map[string]any:
					q = v
				case []any:
					if len(v) == 2 {
						q = params{"x": v[0], "y": v[1]}
					}
				}
				x, y, err := point(q)
				if err != nil {
					return nil, fmt.Errorf("path: %w", err)
				}
				pts = append(pts, [2]int{x, y})
			}
			if len(pts) < 2 {
				return nil, fmt.Errorf("path needs at least two points")
			}
		}
		in := (&agent.Input{}).Move(pts[0][0], pts[0][1]).Button(button, true).Delay(80 * time.Millisecond)
		for i := 1; i < len(pts); i++ {
			const steps = 10
			for k := 1; k <= steps; k++ {
				in.Move(pts[i-1][0]+(pts[i][0]-pts[i-1][0])*k/steps, pts[i-1][1]+(pts[i][1]-pts[i-1][1])*k/steps).Delay(15 * time.Millisecond)
			}
		}
		return input(fmt.Sprintf("%d points", len(pts)), in.Delay(80*time.Millisecond).Button(button, false))
	case "type_text":
		text, ok := p.str("text")
		if !ok {
			return nil, fmt.Errorf("text is required")
		}
		if err := tools.Secret("text", text); err != nil {
			return nil, err
		}
		// Only the length goes in the activity log: typed text can be a password.
		return input(fmt.Sprintf("%d characters", len([]rune(text))), (&agent.Input{}).Text(text))
	case "press_key", "hotkey":
		keys, _ := p.str("key")
		if name == "hotkey" {
			var parts []string
			switch v := p["keys"].(type) {
			case []any:
				for _, k := range v {
					parts = append(parts, fmt.Sprint(k))
				}
			case string:
				parts = []string{v}
			}
			keys = strings.Join(parts, "+")
		}
		in := &agent.Input{}
		if err := tools.AddKeys(in, strings.ReplaceAll(keys, " ", "")); err != nil {
			return nil, err
		}
		return input(keys, in)
	case "key_down", "key_up":
		key, _ := p.str("key")
		sym, err := tools.Keysym(key)
		if err != nil {
			return nil, err
		}
		return input(key, (&agent.Input{}).Key(sym, name == "key_down"))
	case "scroll", "scroll_down", "scroll_up", "scroll_direction":
		// cua-computer sends x and y as wheel amounts; cua-sandbox sends the pointer in x and
		// y and the amounts in scroll_x and scroll_y. A positive y scrolls up.
		in := &agent.Input{}
		dx, dy := 0, 0
		switch name {
		case "scroll":
			if _, sandbox := p["scroll_y"]; sandbox || p["scroll_x"] != nil {
				x, y, err := point(p)
				if err != nil {
					return nil, err
				}
				in.Move(x, y)
				dx, dy = p.int("scroll_x", 0), p.int("scroll_y", 0)
			} else {
				dx, dy = p.int("x", 0), p.int("y", 0)
			}
		case "scroll_down":
			dy = -p.int("clicks", 1)
		case "scroll_up":
			dy = p.int("clicks", 1)
		default:
			n := p.int("clicks", 1)
			dir, _ := p.str("direction")
			switch strings.ToLower(dir) {
			case "up":
				dy = n
			case "down":
				dy = -n
			case "left":
				dx = -n
			case "right":
				dx = n
			default:
				return nil, fmt.Errorf("direction must be up, down, left or right")
			}
		}
		wheel := func(n, plus, minus int) {
			b := plus
			if n < 0 {
				b, n = minus, -n
			}
			for i := 0; i < min(n, 100); i++ {
				in.Click(b).Delay(10 * time.Millisecond)
			}
		}
		wheel(dy, 4, 5)
		wheel(dx, 7, 6)
		return input(fmt.Sprintf("%d, %d", dx, dy), in)
	case "run_command":
		command, ok := p.str("command")
		if !ok || strings.TrimSpace(command) == "" {
			return nil, fmt.Errorf("command is required")
		}
		secs, limited := p.num("timeout")
		if limited && secs <= 0 {
			return nil, fmt.Errorf("timeout must be more than 0 seconds, got %g", secs)
		}
		if err := tools.Secret("command", command); err != nil {
			return nil, err
		}
		clip := command
		if len(clip) > 80 {
			clip = clip[:80] + "…"
		}
		s.fleet.MarkAction(desktop, "cua", name, clip)
		res, err := c.Exec(ctx, agent.ExecRequest{Argv: []string{"/bin/sh", "-c", command}, Timeout: time.Duration(secs * float64(time.Second)),
			Env: []string{"http_proxy=http://127.0.0.1:3128", "https_proxy=http://127.0.0.1:3128", "no_proxy=localhost,127.0.0.1"}})
		if err != nil {
			return nil, err
		}
		if limited && res.ExitCode == 124 {
			msg := fmt.Sprintf("Command timed out after %gs", secs)
			return result{"success": false, "stdout": "", "stderr": msg, "return_code": -1, "error": msg}, nil
		}
		// A command that exits with an error is still a successful call, as in Cua.
		return result{"stdout": res.Stdout, "stderr": res.Stderr, "return_code": res.ExitCode}, nil
	case "file_exists", "directory_exists":
		if err := needPath(); err != nil {
			return nil, err
		}
		test := map[string]string{"file_exists": `[ -f "$1" ]`, "directory_exists": `[ -d "$1" ]`}[name]
		res, err := sh(test, path)
		return result{"exists": err == nil && res.ExitCode == 0}, err
	case "list_dir":
		if err := needPath(); err != nil {
			return nil, err
		}
		res, err := sh(`ls -A1 -- "$1"`, path)
		if err == nil && res.ExitCode != 0 {
			err = fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
		}
		if err != nil {
			return nil, err
		}
		files := []string{}
		for _, n := range strings.Split(res.Stdout, "\n") {
			if n != "" {
				files = append(files, n)
			}
		}
		sort.Strings(files)
		return result{"files": files}, nil
	case "read_text", "read_bytes", "get_file_size":
		if err := needPath(); err != nil {
			return nil, err
		}
		data, err := c.ReadFile(ctx, path)
		if err != nil {
			return nil, err
		}
		switch name {
		case "read_text":
			return result{"content": string(data)}, nil
		case "get_file_size":
			return result{"size": len(data)}, nil
		}
		off := min(max(p.int("offset", 0), 0), len(data))
		end := len(data)
		if n, ok := p.num("length"); ok && n >= 0 {
			end = min(off+int(n), len(data))
		}
		return result{"content_b64": base64.StdEncoding.EncodeToString(data[off:end])}, nil
	case "write_text", "write_bytes":
		if err := needPath(); err != nil {
			return nil, err
		}
		var data []byte
		if name == "write_text" {
			text, ok := p.str("content")
			if !ok {
				return nil, fmt.Errorf("content is required")
			}
			data = []byte(text)
		} else {
			b64, _ := p.str("content_b64")
			if data, err = base64.StdEncoding.DecodeString(b64); err != nil {
				return nil, fmt.Errorf("content_b64 is not base64: %v", err)
			}
			if appendTo, _ := p["append"].(bool); appendTo {
				if old, err := c.ReadFile(ctx, path); err == nil {
					data = append(old, data...)
				}
			}
		}
		return nil, c.WriteFile(ctx, path, data, 0o644)
	case "delete_file":
		return simple(`rm -f -- "$1"`)
	case "create_dir":
		return simple(`mkdir -p -- "$1"`)
	case "delete_dir":
		return simple(`rm -rf -- "$1"`)
	}
	return nil, fmt.Errorf("%s is not supported by bunshin cua-server yet", name)
}

// ---- /v1/vms

// A paused desktop counts as running: the next command wakes it, and Cua clients wait
// for "running" before they send anything.
func (s *Server) vm(r *http.Request, name, state string) map[string]any {
	host, portStr, err := net.SplitHostPort(r.Host)
	port := 80
	if err != nil {
		host = r.Host
	} else {
		port, _ = strconv.Atoi(portStr)
	}
	status := state
	if state == "paused" {
		status = "running"
	}
	return map[string]any{"name": name, "status": status, "os": "linux", "os_type": "linux", "host": host, "password": "",
		"endpoints": []map[string]any{{"name": "api", "host": host, "port": port}}, "bunshin_state": state}
}

func (s *Server) state(name string) (string, bool) {
	for _, d := range s.fleet.List() {
		if d.Name == name {
			return d.State, true
		}
	}
	return "", false
}

func (s *Server) listVMs(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	for _, d := range s.fleet.List() {
		out = append(out, s.vm(r, d.Name, d.State))
	}
	writeJSON(w, 200, out)
}

func (s *Server) getVM(w http.ResponseWriter, r *http.Request) {
	state, ok := s.state(r.PathValue("name"))
	if !ok {
		detail(w, http.StatusNotFound, "no desktop named "+r.PathValue("name"))
		return
	}
	writeJSON(w, 200, s.vm(r, r.PathValue("name"), state))
}

func fleetStatus(err error) int {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no desktop named"):
		return http.StatusNotFound
	case strings.Contains(msg, "invalid name"), strings.Contains(msg, "reserved"):
		return http.StatusBadRequest
	case strings.Contains(msg, "already exists"):
		return http.StatusConflict
	case strings.Contains(msg, "not enough free memory"), strings.Contains(msg, "limit of"):
		return http.StatusServiceUnavailable // cua-sandbox retries on this
	}
	return http.StatusInternalServerError
}

// createVM makes a desktop. Sizes and regions sent by Cua clients are ignored: every
// desktop has the shape of the template.
func (s *Server) createVM(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		OS   string `json:"os"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			detail(w, http.StatusBadRequest, "Invalid JSON body: "+err.Error())
			return
		}
	}
	if body.OS != "" && !strings.EqualFold(body.OS, "linux") {
		detail(w, http.StatusBadRequest, fmt.Sprintf("bunshin desktops run Linux; os %q is not available", body.OS))
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	name := body.Name
	var err error
	for try := 0; try < 3; try++ {
		if body.Name == "" {
			const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
			b := make([]byte, 6)
			rand.Read(b)
			for i := range b {
				b[i] = chars[int(b[i])%len(chars)]
			}
			name = "cua-" + string(b)
		}
		if _, err = s.fleet.Create(ctx, name); err == nil || body.Name != "" || !strings.Contains(err.Error(), "already exists") {
			break
		}
	}
	if err != nil {
		detail(w, fleetStatus(err), err.Error())
		return
	}
	s.fleet.MarkAction(name, "cua", "create_desktop", "")
	writeJSON(w, 200, s.vm(r, name, "running"))
}

func (s *Server) deleteVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.fleet.Delete(name); err != nil {
		detail(w, fleetStatus(err), err.Error())
		return
	}
	s.fleet.Activity.Add(name, "cua", "delete_desktop", "")
	writeJSON(w, 200, map[string]string{"name": name, "status": "deleted"})
}

func (s *Server) actVM(w http.ResponseWriter, r *http.Request) {
	name, action := r.PathValue("name"), r.PathValue("action")
	if !engine.ValidName(name) || !s.fleet.Exists(name) {
		detail(w, http.StatusNotFound, "no desktop named "+name)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	var err error
	switch action {
	case "start", "run":
		err = s.fleet.Resume(ctx, name)
	case "stop":
		_, err = s.fleet.Stop(ctx, name)
	case "suspend":
		err = s.fleet.Pause(name)
	case "restart":
		if _, err = s.fleet.Stop(ctx, name); err == nil {
			err = s.fleet.Resume(ctx, name)
		}
	default:
		detail(w, http.StatusNotFound, fmt.Sprintf("unknown action %q (want start, run, stop, suspend or restart)", action))
		return
	}
	if err != nil {
		detail(w, fleetStatus(err), err.Error())
		return
	}
	s.fleet.Activity.Add(name, "cua", action, "")
	switch action {
	case "start", "run":
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": map[string]string{"stop": "stopping", "suspend": "suspending", "restart": "restarting"}[action]})
	}
}
