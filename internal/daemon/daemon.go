// Package daemon is the long-running part of bunshin. It holds the connection to the
// agent of every desktop, serves their network through the proxy, pauses idle desktops
// and runs the console. Commands, MCP servers and the console all reach the fleet through
// it, over a socket in the state directory, so they share one view of the fleet.
//
// The daemon starts by itself the first time a command needs it. If it dies, machines
// keep running: the next daemon adopts them.
package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/JustVugg/bunshin/internal/console"
	"github.com/JustVugg/bunshin/internal/cua"
	"github.com/JustVugg/bunshin/internal/engine"
	"github.com/JustVugg/bunshin/internal/fleet"
	"github.com/JustVugg/bunshin/internal/mcp"
	"github.com/JustVugg/bunshin/internal/proxy"
	"github.com/JustVugg/bunshin/internal/tools"
)

func socketPath() string { return filepath.Join(engine.Home(), "daemon.sock") }

func list(key string) []string {
	var out []string
	for _, s := range strings.Split(os.Getenv(key), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// PolicyFromEnv reads what machines may reach from BUNSHIN_ALLOW, BUNSHIN_DENY,
// BUNSHIN_PRIVATE and BUNSHIN_OFFLINE.
func PolicyFromEnv() *proxy.Policy {
	p := &proxy.Policy{Allow: list("BUNSHIN_ALLOW"), Deny: list("BUNSHIN_DENY"),
		Private: os.Getenv("BUNSHIN_PRIVATE") == "1", Offline: os.Getenv("BUNSHIN_OFFLINE") == "1", Ports: list("BUNSHIN_PORTS"),
		Ask: os.Getenv("BUNSHIN_NET") == "ask"}
	if p.Ask {
		// Sites approved before are remembered from one run to the next.
		path := filepath.Join(engine.Home(), "allowed-sites.txt")
		data, _ := os.ReadFile(path)
		for _, line := range strings.Split(string(data), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				p.Allow = append(p.Allow, line)
			}
		}
		p.OnApprove = func(site string) {
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintln(f, site)
				f.Close()
			}
		}
	}
	return p
}

type callRequest struct {
	Tool   string          `json:"tool"`
	Args   json.RawMessage `json:"args"`
	Source string          `json:"source"`
}

// Run serves until it is told to stop.
func Run(ctx context.Context, version string) error {
	if err := os.MkdirAll(engine.Home(), 0o700); err != nil {
		return err
	}
	if c, err := net.DialTimeout("unix", socketPath(), time.Second); err == nil {
		c.Close()
		return errors.New("a daemon is already running")
	}
	os.Remove(socketPath())
	ln, err := net.Listen("unix", socketPath())
	if err != nil {
		return err
	}
	os.Chmod(socketPath(), 0o600)
	f := fleet.New(fleet.FromEnv(), PolicyFromEnv())

	var mu sync.Mutex
	var con *console.Console
	var mcpSrv *http.Server
	var cuaSrv *cua.Server
	stop := make(chan struct{})
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	fail := func(w http.ResponseWriter, err error) {
		w.WriteHeader(http.StatusBadRequest)
		reply(w, map[string]string{"error": err.Error()})
	}

	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"version": version, "pid": os.Getpid()})
	})
	mux.HandleFunc("POST /call", func(w http.ResponseWriter, r *http.Request) {
		var req callRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, err)
			return
		}
		if req.Source == "" {
			req.Source = "cli"
		}
		reply(w, tools.Call(r.Context(), f, req.Source, req.Tool, req.Args))
	})
	mux.HandleFunc("POST /template/start", func(w http.ResponseWriter, r *http.Request) {
		var o fleet.TemplateOptions
		if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
			fail(w, err)
			return
		}
		if err := f.StartTemplate(r.Context(), o, func(string) {}); err != nil {
			fail(w, err)
			return
		}
		reply(w, map[string]string{"ok": "ready"})
	})
	mux.HandleFunc("POST /template/stop", func(w http.ResponseWriter, r *http.Request) {
		if err := f.StopTemplate(); err != nil {
			fail(w, err)
			return
		}
		reply(w, map[string]string{"ok": "stopped"})
	})
	mux.HandleFunc("POST /console", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Addr string `json:"addr"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		if con == nil {
			c, err := console.Start(f, req.Addr)
			if err != nil {
				fail(w, err)
				return
			}
			con = c
		}
		reply(w, map[string]string{"url": con.Link()})
	})
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Addr, Token string
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Token == "" {
			fail(w, errors.New("a token is required: set BUNSHIN_MCP_TOKEN"))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if mcpSrv != nil {
			fail(w, errors.New("the MCP endpoint is already being served"))
			return
		}
		mln, err := net.Listen("tcp", req.Addr)
		if err != nil {
			fail(w, err)
			return
		}
		s := &mcp.Server{Version: version, Call: func(ctx context.Context, tool string, args json.RawMessage) tools.Result {
			return tools.Call(ctx, f, "mcp", tool, args)
		}}
		hm := http.NewServeMux()
		hm.Handle("/mcp", s.Handler(req.Token))
		mcpSrv = &http.Server{Handler: hm, ReadHeaderTimeout: 10 * time.Second}
		go mcpSrv.Serve(mln)
		reply(w, map[string]string{"url": "http://" + mln.Addr().String() + "/mcp"})
	})
	mux.HandleFunc("POST /cua", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Addr, Token string
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		if cuaSrv == nil {
			srv, err := cua.Start(f, version, req.Addr, req.Token)
			if err != nil {
				fail(w, err)
				return
			}
			cuaSrv = srv
		}
		reply(w, map[string]string{"url": cuaSrv.URL, "token": cuaSrv.Token})
	})
	mux.HandleFunc("POST /sites", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Allow []string
		}
		json.NewDecoder(r.Body).Decode(&req)
		for _, site := range req.Allow {
			f.Policy.Decide(proxy.Site(site), true)
		}
		reply(w, map[string]any{"ask": f.Policy.Ask, "allowed": f.Policy.Sites(), "waiting": f.Policy.Pending()})
	})
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		// Stop taking new callers first: the next command must start a fresh daemon
		// instead of knocking on one that is leaving.
		ln.Close()
		os.Remove(socketPath())
		reply(w, map[string]string{"ok": "bye"})
		close(stop)
	})

	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	select {
	case <-stop:
	case <-ctx.Done(): // asked to stop by a signal: leave the socket path clean
		ln.Close()
		os.Remove(socketPath())
	}
	time.Sleep(50 * time.Millisecond) // let the goodbye reach the caller
	srv.Close()
	return nil // the socket file is already gone, and by now it may belong to a new daemon
}

// Client talks to the daemon.
type Client struct{ http *http.Client }

func dialClient() *Client {
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath())
		}}}}
}

// Running reports whether a daemon answers.
func Running() bool {
	c, err := net.DialTimeout("unix", socketPath(), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Connect returns a client, starting the daemon first when none is running.
func Connect() (*Client, error) {
	if !Running() {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(engine.Home(), 0o700); err != nil {
			return nil, err
		}
		logFile, err := os.OpenFile(filepath.Join(engine.Home(), "daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(exe, "daemon")
		cmd.Stdout, cmd.Stderr = logFile, logFile
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		err = cmd.Start()
		logFile.Close()
		if err != nil {
			return nil, err
		}
		go cmd.Wait()
		for i := 0; i < 300 && !Running(); i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if !Running() {
			return nil, fmt.Errorf("the daemon did not start: see %s", filepath.Join(engine.Home(), "daemon.log"))
		}
	}
	return dialClient(), nil
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, _ := json.Marshal(in)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon"+path, bytes.NewReader(body))
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("the daemon is not answering: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("daemon: %s", strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Call runs a tool on the fleet.
func (c *Client) Call(ctx context.Context, source, tool string, args any) tools.Result {
	raw, _ := json.Marshal(args)
	if r, ok := args.(json.RawMessage); ok {
		raw = r
	}
	var res tools.Result
	if err := c.post(ctx, "/call", callRequest{Tool: tool, Args: raw, Source: source}, &res); err != nil {
		return tools.Result{Text: err.Error(), IsError: true}
	}
	return res
}

// StartTemplate boots the template and waits until it is ready to be copied.
func (c *Client) StartTemplate(ctx context.Context, o fleet.TemplateOptions) error {
	return c.post(ctx, "/template/start", o, nil)
}

// StopTemplate turns the template off.
func (c *Client) StopTemplate(ctx context.Context) error {
	return c.post(ctx, "/template/stop", nil, nil)
}

// Console starts the web console, if it is not running, and returns its link.
func (c *Client) Console(ctx context.Context, addr string) (string, error) {
	var out struct{ URL string }
	err := c.post(ctx, "/console", map[string]string{"addr": addr}, &out)
	return out.URL, err
}

// ServeMCP makes the daemon serve MCP over HTTP and returns the endpoint.
func (c *Client) ServeMCP(ctx context.Context, addr, token string) (string, error) {
	var out struct{ URL string }
	err := c.post(ctx, "/mcp", map[string]string{"Addr": addr, "Token": token}, &out)
	return out.URL, err
}

// Shutdown stops the daemon. Machines keep running.
func (c *Client) Shutdown(ctx context.Context) error { return c.post(ctx, "/shutdown", nil, nil) }

// ServeCua makes the daemon serve the Cua-compatible API and returns its address and token.
func (c *Client) ServeCua(ctx context.Context, addr, token string) (url, tok string, err error) {
	var out struct{ URL, Token string }
	err = c.post(ctx, "/cua", map[string]string{"Addr": addr, "Token": token}, &out)
	return out.URL, out.Token, err
}

// Sites approves sites (when given any) and returns the allow list and what is waiting.
func (c *Client) Sites(ctx context.Context, allow []string) (ask bool, allowed, waiting []string, err error) {
	var out struct {
		Ask              bool
		Allowed, Waiting []string
	}
	err = c.post(ctx, "/sites", map[string]any{"Allow": allow}, &out)
	return out.Ask, out.Allowed, out.Waiting, err
}
