package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowed(t *testing.T) {
	cases := []struct {
		p    *Policy
		host string
		want bool
	}{
		{&Policy{}, "example.org", true},
		{&Policy{Allow: []string{"example.org"}}, "example.org", true},
		{&Policy{Allow: []string{"example.org"}}, "www.Example.org", true},
		{&Policy{Allow: []string{"example.org"}}, "notexample.org", false},
		{&Policy{Allow: []string{"example.org"}}, "example.org.evil.test", false},
		{&Policy{Allow: []string{".example.org"}}, "a.b.example.org", true},
		{&Policy{Deny: []string{"ads.test"}}, "x.ads.test", false},
		{&Policy{Allow: []string{"*"}, Deny: []string{"ads.test"}}, "ads.test", false},
		{&Policy{Offline: true}, "example.org", false},
	}
	for i := range cases {
		c := &cases[i]
		if got := c.p.Allowed(c.host); got != c.want {
			t.Errorf("allow=%v deny=%v offline=%v host=%s: got %v", c.p.Allow, c.p.Deny, c.p.Offline, c.host, got)
		}
	}
}

// through sends one proxy request over an in-memory connection and returns the answer.
func through(t *testing.T, p *Policy, request string) string {
	t.Helper()
	client, server := net.Pipe()
	go p.Serve(server)
	go fmt.Fprint(client, request)
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("no answer from the proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	client.Close()
	return fmt.Sprintf("%d %s", resp.StatusCode, body)
}

func TestProxy(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "page") }))
	defer web.Close()
	host := strings.TrimPrefix(web.URL, "http://")
	get := "GET " + web.URL + "/ HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"

	if got := through(t, &Policy{Private: true, Ports: []string{"*"}}, get); got != "200 page" {
		t.Errorf("allowed request: %s", got)
	}
	if got := through(t, &Policy{Ports: []string{"*"}}, get); !strings.HasPrefix(got, "502") || !strings.Contains(got, "closed to machines") {
		t.Errorf("local address with the default policy: %s", got)
	}
	if got := through(t, &Policy{Private: true, Ports: []string{"*"}, Allow: []string{"example.org"}}, get); !strings.HasPrefix(got, "403") {
		t.Errorf("host outside the allow list: %s", got)
	}
	if got := through(t, &Policy{Private: true, Ports: []string{"*"}, Offline: true}, get); !strings.HasPrefix(got, "403") {
		t.Errorf("offline: %s", got)
	}
	if got := through(t, &Policy{Private: true}, get); !strings.HasPrefix(got, "403") || !strings.Contains(got, "web ports") {
		t.Errorf("a plain request to a port that is not a web port: %s", got)
	}
}

func TestAddressesThatAreNotThePublicInternet(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "169.254.169.254", "100.64.0.1", "100.100.100.100", "0.1.2.3",
		"::1", "fe80::1", "fd00::1", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::1"} {
		if !privateAddr(net.ParseIP(a)) {
			t.Errorf("%s should be closed to machines", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "93.184.216.34", "2606:4700:4700::1111"} {
		if privateAddr(net.ParseIP(a)) {
			t.Errorf("%s is a public address", a)
		}
	}
}

func TestTunnelPorts(t *testing.T) {
	p := &Policy{}
	if !p.portAllowed("example.org:443") || p.portAllowed("example.org:25") || p.portAllowed("example.org") {
		t.Error("by default tunnels go to 80 and 443 only")
	}
	if p = (&Policy{Ports: []string{"*"}}); !p.portAllowed("example.org:25") {
		t.Error("* opens every port")
	}
}

func TestSite(t *testing.T) {
	for host, want := range map[string]string{"example.org": "example.org", "cdn.assets.Example.org.": "example.org", "www.example.co.uk": "example.co.uk",
		"a.b.example.com.au": "example.com.au", "localhost": "localhost", "10.0.0.1": "10.0.0.1"} {
		if got := Site(host); got != want {
			t.Errorf("Site(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestAsk(t *testing.T) {
	var remembered []string
	p := &Policy{Ask: true, Allow: []string{"example.org"}, OnApprove: func(s string) { remembered = append(remembered, s) }}
	if !p.Allowed("www.example.org") || p.Allowed("cdn.tracker.test") || p.Allowed("tracker.test") {
		t.Fatal("in ask mode only the allow list passes")
	}
	if w := p.Pending(); len(w) != 1 || w[0] != "tracker.test" {
		t.Fatalf("waiting: %v", w)
	}
	p.Decide("tracker.test", true)
	if !p.Allowed("cdn.tracker.test") || len(p.Pending()) != 0 || len(remembered) != 1 {
		t.Error("an approved site passes, leaves the waiting list and is remembered")
	}
	p.Allowed("other.test")
	p.Decide("other.test", false)
	if p.Allowed("other.test") && len(p.Pending()) == 0 {
		t.Error("a dismissed site stays closed")
	}
}
