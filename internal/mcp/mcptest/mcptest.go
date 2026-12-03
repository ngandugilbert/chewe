// Package mcptest is a tiny MCP server for tests. Run a test binary as a
// server by calling MaybeServe from TestMain; it serves when the
// environment variable Env is set.
package mcptest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// Env makes a test binary act as the server.
const Env = "CHEWE_FAKE_MCP"

// MaybeServe serves on stdin/stdout and exits when Env is set.
func MaybeServe() {
	if os.Getenv(Env) == "" {
		return
	}
	Serve(os.Stdin, os.Stdout)
	os.Exit(0)
}

// Serve answers MCP requests until r ends. Tools: echo (returns its text
// argument), fail (returns a tool error) and env (returns the FAKE_VALUE
// environment variable). Before replying it sends a ping and a log line,
// to check clients cope with server-to-client traffic.
func Serve(r io.Reader, w io.Writer) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Text string `json:"text"`
				} `json:"arguments"`
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 || req.Method == "" {
			continue // notifications and replies to our ping
		}
		reply := func(result any) {
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "initialize":
			fmt.Fprintln(w, "fake server starting") // noise clients must skip
			reply(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "fake", "version": "1.0"}})
		case "tools/list":
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "ping"})
			if req.Params.Cursor == "" {
				reply(map[string]any{"tools": []map[string]any{
					{"name": "echo", "description": "Echo text back", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}},
					{"name": "fail", "description": "Always fails"},
				}, "nextCursor": "page2"})
				continue
			}
			reply(map[string]any{"tools": []map[string]any{{"name": "env", "description": "Read FAKE_VALUE", "inputSchema": map[string]any{"type": "object"}}}})
		case "tools/call":
			switch req.Params.Name {
			case "echo":
				reply(map[string]any{"content": []map[string]any{{"type": "text", "text": "echo: " + req.Params.Arguments.Text}}})
			case "fail":
				reply(map[string]any{"content": []map[string]any{{"type": "text", "text": "it broke"}}, "isError": true})
			case "env":
				reply(map[string]any{"content": []map[string]any{{"type": "text", "text": os.Getenv("FAKE_VALUE")}}})
			default:
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "unknown tool " + strings.TrimSpace(req.Params.Name)}})
			}
		default:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "no method"}})
		}
	}
}
