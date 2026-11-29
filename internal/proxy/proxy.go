// Package proxy is the machines' only way out. A machine has no network card: programs
// inside it use an HTTP proxy on 127.0.0.1:3128, the agent carries each connection to the
// host as a stream, and this package serves it. Because every request names its
// destination, the host decides what a machine may reach by host name, not by guessing
// from IP addresses.
package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Policy says where machines may connect.
type Policy struct {
	// Allow, when not empty, lists the only host names machines may reach. An entry
	// matches the name itself and every subdomain; "*" matches everything.
	Allow []string
	// Deny lists host names that are always refused, with the same matching.
	Deny []string
	// Private lets machines reach loopback, link-local and private addresses, which
	// includes services on this computer and its local network. Off by default.
	Private bool
	// Offline refuses everything.
	Offline bool
	// Ports lists the ports tunnels (CONNECT) may reach; empty means 80 and 443, "*" any.
	Ports []string
	// Ask turns the allow list into a door with a bell: a site that is not on it is
	// refused, and its name is kept for a person to approve or not. Nothing leaves for a
	// place nobody agreed to.
	Ask bool
	// OnApprove, if set, is called when a site is approved, to remember it.
	OnApprove func(site string)

	mu      sync.Mutex
	pending map[string]int

	Requests atomic.Int64
	Refused  atomic.Int64
}

func matches(list []string, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, e := range list {
		e = strings.ToLower(strings.TrimPrefix(e, "."))
		if e == "*" || host == e || strings.HasSuffix(host, "."+e) {
			return true
		}
	}
	return false
}

// Site reduces a host name to the site a person would recognize: example.org for
// cdn.assets.example.org, example.co.uk for www.example.co.uk.
func Site(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if net.ParseIP(host) != nil {
		return host
	}
	labels := strings.Split(host, ".")
	keep := 2
	if n := len(labels); n >= 3 && len(labels[n-1]) == 2 && len(labels[n-2]) <= 3 {
		keep = 3 // country domains with a short second level: co.uk, com.au
	}
	if len(labels) > keep {
		labels = labels[len(labels)-keep:]
	}
	return strings.Join(labels, ".")
}

// Allowed reports whether a host name passes the policy.
func (p *Policy) Allowed(host string) bool {
	if p.Offline || matches(p.Deny, host) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if matches(p.Allow, host) {
		return true
	}
	if p.Ask {
		if p.pending == nil {
			p.pending = map[string]int{}
		}
		if len(p.pending) < 500 {
			p.pending[Site(host)]++
		}
		return false
	}
	return len(p.Allow) == 0
}

// Pending lists the sites that were refused and wait for a decision, most asked first.
func (p *Policy) Pending() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.pending))
	for s := range p.pending {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if p.pending[out[i]] != p.pending[out[j]] {
			return p.pending[out[i]] > p.pending[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

// Decide approves a waiting site, or dismisses it.
func (p *Policy) Decide(site string, allow bool) {
	p.mu.Lock()
	delete(p.pending, site)
	if allow && !matches(p.Allow, site) {
		p.Allow = append(p.Allow, site)
	}
	p.mu.Unlock()
	if allow && p.OnApprove != nil {
		p.OnApprove(site)
	}
}

// Sites returns the allow list.
func (p *Policy) Sites() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.Allow...)
}

// Ranges that are not the public internet but that the standard checks do not cover:
// this network (0/8), shared address space used by carrier NAT and by overlay networks
// such as Tailscale (100.64/10), protocol and benchmark blocks, and the IPv6 prefixes that
// carry an IPv4 address inside them, which would otherwise be a way around every check.
var extraPrivate = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "2002::/16", "2001::/32"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

func privateAddr(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	for _, n := range extraPrivate {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// portAllowed says whether a tunnel may be opened to a port. A CONNECT tunnel carries any
// protocol, so without this a desktop could send mail or scan other machines from this
// computer's address. Web ports only, unless the user opens more.
func (p *Policy) portAllowed(hostport string) bool {
	_, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return false
	}
	ports := p.Ports
	if len(ports) == 0 {
		ports = []string{"80", "443"}
	}
	for _, a := range ports {
		if a == "*" || a == port {
			return true
		}
	}
	return false
}

// dial connects for a machine. The address check runs on the address actually used, after
// name resolution, so a public name pointing at a private address is refused too.
func (p *Policy) dial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 20 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); ip != nil && privateAddr(ip) && !p.Private {
			return errors.New("private and local addresses are closed to machines")
		}
		return nil
	}}
	return d.DialContext(ctx, "tcp", addr)
}

func refuse(w io.Writer, code int, msg string) {
	fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s\n",
		code, http.StatusText(code), len(msg)+1, msg)
}

var hopHeaders = []string{"Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Upgrade"}

// Serve handles one connection from a machine until it ends.
func (p *Policy) Serve(conn io.ReadWriteCloser) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return p.dial(ctx, addr) },
		Proxy: nil, DisableCompression: true, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	defer transport.CloseIdleConnections()
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		p.Requests.Add(1)
		host := req.URL.Hostname()
		if req.Method == http.MethodConnect {
			host, _, _ = strings.Cut(req.Host, ":")
			if h, _, err := net.SplitHostPort(req.Host); err == nil {
				host = h
			}
		}
		if host == "" || !p.Allowed(host) {
			p.Refused.Add(1)
			msg := "bunshin: this machine is not allowed to reach " + host
			if p.Ask {
				msg = "bunshin: " + Site(host) + " is waiting for approval in the console (bunshin console), or: bunshin allow " + Site(host)
			}
			refuse(conn, http.StatusForbidden, msg)
			return
		}
		if req.Method == http.MethodConnect && !p.portAllowed(req.Host) {
			p.Refused.Add(1)
			refuse(conn, http.StatusForbidden, "bunshin: tunnels are open to web ports only (set BUNSHIN_PORTS to allow "+req.Host+")")
			return
		}
		if req.Method == http.MethodConnect {
			up, err := p.dial(req.Context(), req.Host)
			if err != nil {
				p.Refused.Add(1)
				refuse(conn, http.StatusBadGateway, "bunshin: "+err.Error())
				return
			}
			fmt.Fprint(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); io.Copy(up, br); up.(*net.TCPConn).CloseWrite() }()
			go func() { defer wg.Done(); io.Copy(conn, up); conn.Close() }()
			wg.Wait()
			up.Close()
			return
		}
		if !req.URL.IsAbs() {
			refuse(conn, http.StatusBadRequest, "bunshin: this is a proxy, send absolute URLs")
			return
		}
		if port := req.URL.Port(); (req.URL.Scheme != "http" && req.URL.Scheme != "https") || (port != "" && !p.portAllowed(req.URL.Host)) {
			p.Refused.Add(1)
			refuse(conn, http.StatusForbidden, "bunshin: only web addresses on web ports are open (set BUNSHIN_PORTS to allow "+req.URL.Host+")")
			return
		}
		req.RequestURI = ""
		for _, h := range hopHeaders {
			req.Header.Del(h)
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			refuse(conn, http.StatusBadGateway, "bunshin: "+err.Error())
			return
		}
		err = resp.Write(conn)
		resp.Body.Close()
		if err != nil || req.Close || resp.Close {
			return
		}
	}
}
