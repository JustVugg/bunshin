// Package mcp serves the fleet's tools over the Model Context Protocol: JSON-RPC 2.0,
// either as lines on standard input and output or as HTTP requests with a bearer token.
// It is written against the standard library only.
package mcp

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/JustVugg/bunshin/internal/tools"
)

// Caller runs a tool. The daemon does it directly; `bunshin mcp` forwards to the daemon.
type Caller func(ctx context.Context, tool string, args json.RawMessage) tools.Result

// Server answers MCP requests.
type Server struct {
	Version string
	Call    Caller
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var protocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// handle answers one message. Notifications return nil.
func (s *Server) handle(ctx context.Context, raw []byte) *response {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}}
	}
	if len(req.ID) == 0 {
		return nil // a notification: nothing to answer
	}
	resp := &response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := protocolVersions[0]
		for _, v := range protocolVersions {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		resp.Result = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo":   map[string]any{"name": "bunshin", "title": "bunshin", "version": s.Version},
			"instructions": tools.Instructions}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": tools.List}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			resp.Error = &rpcError{-32602, "invalid tool call"}
			break
		}
		known := false
		for _, t := range tools.List {
			known = known || t.Name == p.Name
		}
		if !known {
			resp.Error = &rpcError{-32602, "unknown tool: " + p.Name}
			break
		}
		r := s.Call(ctx, p.Name, p.Arguments)
		content := []map[string]any{{"type": "text", "text": r.Text}}
		if len(r.PNG) > 0 {
			content = append(content, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(r.PNG), "mimeType": "image/png"})
		}
		resp.Result = map[string]any{"content": content, "isError": r.IsError}
	default:
		resp.Error = &rpcError{-32601, "method not found: " + req.Method}
	}
	return resp
}

// ServeStdio reads one JSON message per line and writes the answers the same way. Tool
// calls run concurrently, so an agent can drive several desktops at once.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	var wmu sync.Mutex
	var wg sync.WaitGroup
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			wg.Add(1)
			go func(line []byte) {
				defer wg.Done()
				if resp := s.handle(ctx, line); resp != nil {
					data, _ := json.Marshal(resp)
					wmu.Lock()
					out.Write(append(data, '\n'))
					wmu.Unlock()
				}
			}(line)
		}
		if err != nil {
			wg.Wait()
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// Handler serves MCP over HTTP ("streamable HTTP", answering with plain JSON). Every
// request must carry "Authorization: Bearer <token>".
func (s *Server) Handler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or wrong bearer token", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "this endpoint takes POST requests", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, "cannot read the request", http.StatusBadRequest)
			return
		}
		var out any
		if trimmed := strings.TrimSpace(string(body)); strings.HasPrefix(trimmed, "[") { // a batch
			var batch []json.RawMessage
			if json.Unmarshal(body, &batch) != nil {
				http.Error(w, "malformed batch", http.StatusBadRequest)
				return
			}
			answers := []*response{}
			for _, m := range batch {
				if resp := s.handle(r.Context(), m); resp != nil {
					answers = append(answers, resp)
				}
			}
			if len(answers) > 0 {
				out = answers
			}
		} else if resp := s.handle(r.Context(), body); resp != nil {
			out = resp
		}
		if out == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
}
