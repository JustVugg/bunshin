// Package console serves the web console: every desktop live, what agents are doing on
// them, and a way for a person to take the mouse and keyboard. It listens on a local
// address only and every request needs the token carried by the link it prints.
package console

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JustVugg/bunshin/internal/agent"
	"github.com/JustVugg/bunshin/internal/connect"
	"github.com/JustVugg/bunshin/internal/fleet"
	"github.com/JustVugg/bunshin/internal/tools"
)

//go:embed web
var web embed.FS

// Console is a running web console.
type Console struct {
	fleet   *fleet.Fleet
	base    string
	session string // the cookie value: never appears in a link
	mu      sync.Mutex
	links   map[string]time.Time // one-time tokens not used yet, and when they expire
	srv     *http.Server
}

const cookieName = "bunshin_console"

// Start serves the console on addr (for example 127.0.0.1:7300).
func Start(f *fleet.Fleet, addr string) (*Console, error) {
	// The console drives desktops and opens terminals: it is for this computer only.
	if host, _, err := net.SplitHostPort(addr); err != nil || (host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback())) {
		return nil, errors.New("the console listens on this computer only: use an address such as 127.0.0.1:7300")
	}
	ln, err := net.Listen("tcp", addr)
	for try := 0; err != nil && try < 30; try++ { // a daemon that has just been stopped may still hold the port
		time.Sleep(100 * time.Millisecond)
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	c := &Console{fleet: f, session: secret(), links: map[string]time.Time{}, base: "http://" + ln.Addr().String()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", c.page)
	mux.HandleFunc("GET /api/state", c.guard(c.state))
	mux.HandleFunc("GET /api/screen/{name}", c.guard(c.screen))
	mux.HandleFunc("POST /api/input/{name}", c.guard(c.input))
	mux.HandleFunc("POST /api/control/{name}", c.guard(c.control))
	mux.HandleFunc("POST /api/call", c.guard(c.call))
	mux.HandleFunc("GET /api/agents", c.guard(c.agents))
	mux.HandleFunc("POST /api/connect", c.guard(c.connect))
	mux.HandleFunc("POST /api/site", c.guard(c.site))
	mux.HandleFunc("GET /api/apps", c.guard(c.apps))
	mux.HandleFunc("POST /api/launch", c.guard(c.launch))
	c.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go c.srv.Serve(ln)
	return c, nil
}

func secret() string {
	raw := make([]byte, 18)
	rand.Read(raw)
	return hex.EncodeToString(raw)
}

// Link returns a fresh link to the console. It works once, within ten minutes: after
// that, finding it in a terminal history or a chat is of no use to anybody.
func (c *Console) Link() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for t, exp := range c.links {
		if time.Now().After(exp) {
			delete(c.links, t)
		}
	}
	t := secret()
	c.links[t] = time.Now().Add(10 * time.Minute)
	return c.base + "/?token=" + t
}

// Stop closes the console.
func (c *Console) Stop() { c.srv.Close() }

func (c *Console) allowed(r *http.Request) bool {
	ck, err := r.Cookie(cookieName)
	return err == nil && subtle.ConstantTimeCompare([]byte(ck.Value), []byte(c.session)) == 1
}

// guard lets a request through only with the session cookie, and only when it comes
// from the console's own page: another site open in the same browser must not be able
// to drive the desktops.
func (c *Console) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A page elsewhere can point a name of its own at this address. The cookie already
		// stops it; refusing names that are not this computer stops it earlier.
		if host, _, err := net.SplitHostPort(r.Host); err != nil || (host != "localhost" && net.ParseIP(host) == nil) {
			http.Error(w, "the console answers only to this computer's own address", http.StatusForbidden)
			return
		}
		if !c.allowed(r) {
			http.Error(w, "open the console with the link printed by 'bunshin console'", http.StatusUnauthorized)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func (c *Console) page(w http.ResponseWriter, r *http.Request) {
	if t := r.URL.Query().Get("token"); t != "" {
		c.mu.Lock()
		exp, ok := c.links[t]
		delete(c.links, t)
		c.mu.Unlock()
		if !ok || time.Now().After(exp) {
			if c.allowed(r) { // this browser is already in: an old link is harmless
				http.Redirect(w, r, "/"+"", http.StatusSeeOther)
				return
			}
			http.Error(w, "this link has been used or has expired: run 'bunshin console' for a new one", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: c.session, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !c.allowed(r) {
		http.Error(w, "open the console with the link printed by 'bunshin console'", http.StatusUnauthorized)
		return
	}
	data, _ := web.ReadFile("web/index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self' 'unsafe-inline' data: blob:; frame-ancestors 'none'")
	w.Write(data)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func (c *Console) state(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	writeJSON(w, map[string]any{"status": c.fleet.GetStatus(), "desktops": c.fleet.List(), "events": c.fleet.Activity.Since(since),
		"policy": map[string]any{"requests": c.fleet.Policy.Requests.Load(), "refused": c.fleet.Policy.Refused.Load(),
			"allow": c.fleet.Policy.Sites(), "offline": c.fleet.Policy.Offline, "ask": c.fleet.Policy.Ask, "waiting": c.fleet.Policy.Pending()}})
}

func (c *Console) screen(w http.ResponseWriter, r *http.Request) {
	known, _ := strconv.ParseUint(r.URL.Query().Get("h"), 10, 64)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	jpg, hash, err := c.fleet.WatchJPEG(ctx, r.PathValue("name"), known)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if jpg == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Hash", strconv.FormatUint(hash, 10))
	w.Write(jpg)
}

type inputEvent struct {
	T string `json:"t"` // move, down, up, key, text, wheel
	X int    `json:"x"`
	Y int    `json:"y"`
	B int    `json:"b"` // mouse button
	K uint32 `json:"k"` // keysym
	D bool   `json:"d"` // key down
	S string `json:"s"`
}

func (c *Console) input(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !c.fleet.HumanInControl(name) {
		http.Error(w, "take control of the desktop first", http.StatusConflict)
		return
	}
	var events []inputEvent
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&events); err != nil {
		http.Error(w, "malformed input", http.StatusBadRequest)
		return
	}
	in := &agent.Input{}
	for _, e := range events {
		x, y := min(max(e.X, 0), tools.Width-1), min(max(e.Y, 0), tools.Height-1)
		switch e.T {
		case "move":
			in.Move(x, y)
		case "down", "up":
			if e.B >= 1 && e.B <= 3 {
				in.Move(x, y).Button(e.B, e.T == "down")
			}
		case "wheel":
			if e.B >= 4 && e.B <= 7 {
				in.Move(x, y).Click(e.B)
			}
		case "key":
			if e.K != 0 {
				in.Key(e.K, e.D)
			}
		case "text":
			in.Text(e.S)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := c.fleet.HumanInput(ctx, name, in); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Console) control(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On bool `json:"on"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	if err := c.fleet.TakeControl(r.PathValue("name"), body.On); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// call lets the page create, pause, wake and delete desktops. Nothing else: the page
// has no business running commands.
func (c *Console) call(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tool string          `json:"tool"`
		Args json.RawMessage `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, "malformed call", http.StatusBadRequest)
		return
	}
	if !strings.HasSuffix(body.Tool, "_desktop") {
		http.Error(w, "the console can only create, start, pause and delete desktops", http.StatusForbidden)
		return
	}
	body.Args, _ = json.Marshal(mergeNoShot(body.Args))
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	res := tools.Call(ctx, c.fleet, "console", body.Tool, body.Args)
	writeJSON(w, map[string]any{"text": res.Text, "error": res.IsError})
}

func mergeNoShot(raw json.RawMessage) map[string]any {
	m := map[string]any{}
	json.Unmarshal(raw, &m)
	m["screenshot"] = false // the page shows the desktop itself
	return m
}

// agents lists the agents on this computer and whether bunshin is connected to each.
func (c *Console) agents(w http.ResponseWriter, r *http.Request) { writeJSON(w, connect.Targets()) }

// connect adds bunshin to an agent's configuration, or takes it out.
func (c *Console) connect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
		On bool   `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	t, err := connect.Find(body.ID)
	if err == nil {
		if body.On {
			err = t.Connect()
		} else {
			err = t.Disconnect()
		}
	}
	if err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	c.fleet.Activity.Add("", "console", map[bool]string{true: "connect_agent", false: "disconnect_agent"}[body.On], t.Name)
	writeJSON(w, map[string]string{"ok": t.Name})
}

// apps lists the agents that can be opened in a terminal from the dock.
func (c *Console) apps(w http.ResponseWriter, r *http.Request) { writeJSON(w, connect.Apps()) }

// launch opens a terminal with an agent in it, already connected to the desktops.
func (c *Console) launch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	msg, err := connect.Launch(body.ID)
	if err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	c.fleet.Activity.Add("", "console", "open_agent", body.ID)
	writeJSON(w, map[string]string{"ok": msg})
}

// site approves or dismisses a site that desktops asked for.
func (c *Console) site(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Site  string `json:"site"`
		Allow bool   `json:"allow"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.Site == "" {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	c.fleet.Policy.Decide(body.Site, body.Allow)
	c.fleet.Activity.Add("", "human", map[bool]string{true: "allow_site", false: "dismiss_site"}[body.Allow], body.Site)
	w.WriteHeader(http.StatusNoContent)
}
