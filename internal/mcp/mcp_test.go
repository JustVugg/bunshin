package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JustVugg/bunshin/internal/tools"
)

func server() *Server {
	return &Server{Version: "test", Call: func(_ context.Context, tool string, args json.RawMessage) tools.Result {
		if tool == "screenshot" {
			return tools.Result{Text: "shot", PNG: []byte{1, 2, 3}}
		}
		return tools.Result{Text: "no such desktop", IsError: true}
	}}
}

func TestStdio(t *testing.T) {
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"screenshot","arguments":{"desktop":"a"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"click","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"format_disk"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"nope"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := server().ServeStdio(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	answers := map[float64]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not JSON: %s", line)
		}
		answers[m["id"].(float64)] = m
	}
	if len(answers) != 6 {
		t.Fatalf("expected 6 answers (the notification gets none), got %d", len(answers))
	}
	if v := answers[1]["result"].(map[string]any)["protocolVersion"]; v != "2024-11-05" {
		t.Errorf("the client's protocol version was not kept: %v", v)
	}
	if n := len(answers[2]["result"].(map[string]any)["tools"].([]any)); n != 15 {
		t.Errorf("tools/list: %d tools", n)
	}
	shot := answers[3]["result"].(map[string]any)["content"].([]any)
	if len(shot) != 2 || shot[1].(map[string]any)["type"] != "image" || shot[1].(map[string]any)["data"] != "AQID" {
		t.Errorf("a screenshot should come back as text and a base64 image: %v", shot)
	}
	if answers[4]["result"].(map[string]any)["isError"] != true {
		t.Errorf("a failed tool call must set isError")
	}
	if answers[5]["error"] == nil || answers[6]["error"] == nil {
		t.Errorf("unknown tools and methods must be JSON-RPC errors")
	}
}

func TestHTTP(t *testing.T) {
	ts := httptest.NewServer(server().Handler("secret"))
	defer ts.Close()
	post := func(token, body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if r := post("", `{}`); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: %d", r.StatusCode)
	}
	if r := post("wrong", `{}`); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", r.StatusCode)
	}
	if r := post("secret", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); r.StatusCode != http.StatusAccepted {
		t.Errorf("a notification should be accepted with no body: %d", r.StatusCode)
	}
	if r := post("secret", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); r.StatusCode != http.StatusOK {
		t.Errorf("ping: %d", r.StatusCode)
	}
	if server().Handler("") == nil {
		t.Fatal("handler")
	}
	if r := httptest.NewRecorder(); true {
		server().Handler("").ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
		if r.Code != http.StatusUnauthorized {
			t.Errorf("an empty token must never open the endpoint: %d", r.Code)
		}
	}
}
