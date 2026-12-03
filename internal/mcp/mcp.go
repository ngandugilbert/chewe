// Package mcp is a small Model Context Protocol client: enough to start a
// server, list its tools and call them. It speaks JSON-RPC 2.0 over a child
// process's stdin/stdout (the "stdio" transport) or over HTTP (the
// "streamable HTTP" transport, with JSON or server-sent-event replies).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chewe-ai/chewe/internal/oauth"
	"github.com/chewe-ai/chewe/internal/secrets"
)

// ProtocolVersion is the MCP revision this client asks for. Servers answer
// with the one they speak; the subset used here is the same in all of them.
const ProtocolVersion = "2025-06-18"

// Server configures one MCP server, in the format of .mcp.json files.
type Server struct {
	Type    string            `json:"type,omitempty"` // stdio (default when command is set) | http | sse
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// OAuth fixes sign-in details for HTTP servers that need one.
	OAuth *oauth.Settings `json:"oauth,omitempty"`
}

// TokenSource supplies an OAuth access token for an HTTP server; "" sends
// the request without one. force asks for a fresh token after a refusal.
type TokenSource func(ctx context.Context, force bool) (string, error)

// Options tune Connect.
type Options struct {
	// Token, for HTTP servers that need authorization.
	Token TokenSource
}

// AuthRequiredError means an HTTP server refused the request until the
// owner signs in. Challenge is its WWW-Authenticate header.
type AuthRequiredError struct {
	Challenge string
}

func (e *AuthRequiredError) Error() string {
	return "the server needs you to sign in"
}

// Transport returns the server's transport: stdio, http or sse.
func (s Server) Transport() string {
	switch t := strings.ToLower(s.Type); {
	case t == "streamable-http" || t == "streamablehttp":
		return "http"
	case t != "":
		return t
	case s.Command != "":
		return "stdio"
	case s.URL != "":
		return "http"
	}
	return ""
}

// Describe says what the server runs or connects to, for the owner.
func (s Server) Describe() string {
	if s.Transport() == "stdio" {
		return strings.TrimSpace(s.Command + " " + strings.Join(s.Args, " "))
	}
	return s.URL
}

// Tool is one tool a server offers.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint,omitempty"`
	} `json:"annotations,omitzero"`
}

// Client is a connection to one server.
type Client struct {
	t      transport
	nextID atomic.Int64
	// Server is what the server said about itself.
	ServerName, ServerVersion, Instructions string
}

type transport interface {
	roundTrip(ctx context.Context, msg request) (json.RawMessage, error)
	notify(ctx context.Context, msg request) error
	close() error
}

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"` // set on server-to-client requests
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

// Connect starts or reaches the server and completes the MCP handshake.
// clientVersion is reported to the server.
func Connect(ctx context.Context, s Server, clientVersion string) (*Client, error) {
	return ConnectWith(ctx, s, clientVersion, Options{})
}

// ConnectWith is Connect with options.
func ConnectWith(ctx context.Context, s Server, clientVersion string, o Options) (*Client, error) {
	var t transport
	var err error
	switch s.Transport() {
	case "stdio":
		t, err = startStdio(s)
	case "http":
		t = &httpTransport{url: s.URL, headers: s.Headers, token: o.Token, client: &http.Client{Timeout: 5 * time.Minute}}
	case "sse":
		return nil, errors.New("the legacy SSE transport is not supported; use the server's streamable HTTP address")
	default:
		return nil, errors.New("server needs a command (stdio) or a url (http)")
	}
	if err != nil {
		return nil, err
	}
	c := &Client{t: t}
	var init struct {
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	if clientVersion == "" {
		clientVersion = "dev"
	}
	err = c.call(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "chewe", "version": clientVersion},
	}, &init)
	if err == nil {
		err = t.notify(ctx, request{JSONRPC: "2.0", Method: "notifications/initialized"})
	}
	if err != nil {
		_ = t.close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	c.ServerName, c.ServerVersion, c.Instructions = init.ServerInfo.Name, init.ServerInfo.Version, init.Instructions
	return c, nil
}

func (c *Client) call(ctx context.Context, method string, params, out any) error {
	id := c.nextID.Add(1)
	raw, err := c.t.roundTrip(ctx, request{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Tools lists every tool the server offers, following pagination.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	for range 50 {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.call(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

// CallTool runs a tool and returns its output as text. A result the server
// marks as an error is returned as an error carrying that text.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var res struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MimeType string `json:"mimeType"`
			URI      string `json:"uri"`
			Resource *struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return "", err
	}
	var parts []string
	for _, p := range res.Content {
		switch {
		case p.Type == "text":
			parts = append(parts, p.Text)
		case p.Resource != nil:
			parts = append(parts, strings.TrimSpace("["+p.Resource.URI+"]\n"+p.Resource.Text))
		case p.Type == "resource_link":
			parts = append(parts, "[link] "+p.URI)
		default:
			parts = append(parts, fmt.Sprintf("[%s content (%s) omitted]", p.Type, p.MimeType))
		}
	}
	if len(parts) == 0 && len(res.StructuredContent) > 0 {
		parts = append(parts, string(res.StructuredContent))
	}
	out := strings.Join(parts, "\n")
	if res.IsError {
		if out == "" {
			out = "the tool reported an error"
		}
		return "", errors.New(out)
	}
	return out, nil
}

// Close ends the connection, stopping a stdio server.
func (c *Client) Close() error { return c.t.close() }

// ---- stdio ----

type stdioTransport struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	wmu   sync.Mutex

	mu      sync.Mutex
	pending map[int64]chan response
	dead    error // set once the server has exited
	done    chan struct{}
	stderr  *tailBuffer
}

func startStdio(s Server) (*stdioTransport, error) {
	cmd := exec.Command(s.Command, s.Args...) // #nosec G204 -- a server the owner installed
	cmd.Dir = s.Cwd
	cmd.Env = secrets.Env() // a server gets chewe's keys only through its own env block
	for k, v := range s.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	t := &stdioTransport{cmd: cmd, stdin: stdin, pending: map[int64]chan response{}, done: make(chan struct{}), stderr: &tailBuffer{max: 4096}}
	cmd.Stderr = t.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", s.Command, err)
	}
	go t.read(stdout)
	return t, nil
}

func (t *stdioTransport) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 32<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue // servers sometimes print banners; JSON-RPC lines are objects
		}
		var msg response
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if msg.Method != "" {
			t.answerServer(msg)
			continue
		}
		var id int64
		if json.Unmarshal(msg.ID, &id) != nil {
			continue
		}
		t.mu.Lock()
		ch := t.pending[id]
		delete(t.pending, id)
		t.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
	scanErr := sc.Err()
	if scanErr != nil {
		_ = t.cmd.Process.Kill() // output we can't read: stop the server rather than let it block
	}
	err := t.cmd.Wait()
	if scanErr != nil {
		err = scanErr
	}
	t.mu.Lock()
	t.dead = fmt.Errorf("server exited (%v)%s", err, t.stderr.suffix())
	for id, ch := range t.pending {
		close(ch)
		delete(t.pending, id)
	}
	t.mu.Unlock()
	close(t.done)
}

// answerServer replies to requests the server sends us: ping is answered,
// everything else (sampling, roots, elicitation) is declined.
func (t *stdioTransport) answerServer(msg response) {
	if len(msg.ID) == 0 {
		return // a notification
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if msg.Method == "ping" {
		reply["result"] = map[string]any{}
	} else {
		reply["error"] = rpcError{Code: -32601, Message: "not supported by this client"}
	}
	b, _ := json.Marshal(reply)
	_ = t.write(b)
}

func (t *stdioTransport) write(b []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err := t.stdin.Write(append(b, '\n'))
	return err
}

func (t *stdioTransport) roundTrip(ctx context.Context, msg request) (json.RawMessage, error) {
	ch := make(chan response, 1)
	t.mu.Lock()
	if t.dead != nil {
		t.mu.Unlock()
		return nil, t.dead
	}
	t.pending[*msg.ID] = ch
	t.mu.Unlock()
	b, err := json.Marshal(msg)
	if err == nil {
		err = t.write(b)
	}
	if err != nil {
		t.forget(*msg.ID)
		return nil, err
	}
	select {
	case res, ok := <-ch:
		if !ok {
			t.mu.Lock()
			defer t.mu.Unlock()
			return nil, t.dead
		}
		if res.Error != nil {
			return nil, res.Error
		}
		return res.Result, nil
	case <-ctx.Done():
		t.forget(*msg.ID)
		b, _ := json.Marshal(request{JSONRPC: "2.0", Method: "notifications/cancelled", Params: map[string]any{"requestId": *msg.ID}})
		_ = t.write(b)
		return nil, ctx.Err()
	}
}

func (t *stdioTransport) forget(id int64) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

func (t *stdioTransport) notify(_ context.Context, msg request) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return t.write(b)
}

// close asks the server to exit by closing its input, then kills it if it
// is still running after two seconds.
func (t *stdioTransport) close() error {
	_ = t.stdin.Close()
	select {
	case <-t.done:
	case <-time.After(2 * time.Second):
		_ = t.cmd.Process.Kill()
		<-t.done
	}
	return nil
}

// tailBuffer keeps the last max bytes written, for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf = b.buf[over:]
	}
	return len(p), nil
}

func (b *tailBuffer) suffix() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := strings.TrimSpace(string(b.buf))
	if s == "" {
		return ""
	}
	if i := strings.LastIndexByte(s, '\n'); i >= 0 && len(s)-i < 600 {
		s = s[i+1:]
	} else if len(s) > 600 {
		s = s[len(s)-600:]
	}
	return ": " + s
}

// ---- streamable HTTP ----

type httpTransport struct {
	url     string
	headers map[string]string
	token   TokenSource
	client  *http.Client

	mu        sync.Mutex
	session   string
	challenge string // the last WWW-Authenticate header
}

func (t *httpTransport) lastChallenge() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.challenge
}

func (t *httpTransport) post(ctx context.Context, msg request) (*http.Response, error) {
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	resp, err := t.send(ctx, b, false)
	var authErr *AuthRequiredError
	if errors.As(err, &authErr) && t.token != nil {
		// The token may have expired early or been revoked: renew once.
		resp, err = t.send(ctx, b, true)
	}
	return resp, err
}

func (t *httpTransport) send(ctx context.Context, b []byte, renew bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	sentToken := false
	if t.token != nil {
		tok, err := t.token(ctx, renew)
		if err != nil {
			return nil, err
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
			sentToken = true
		}
	}
	if renew && !sentToken {
		return nil, &AuthRequiredError{Challenge: t.lastChallenge()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	t.mu.Lock()
	if t.session != "" {
		req.Header.Set("Mcp-Session-Id", t.session)
	}
	t.mu.Unlock()
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		t.mu.Lock()
		t.session = s
		t.mu.Unlock()
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 600))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			ch := resp.Header.Get("WWW-Authenticate")
			t.mu.Lock()
			t.challenge = ch
			t.mu.Unlock()
			return nil, &AuthRequiredError{Challenge: ch}
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

func (t *httpTransport) roundTrip(ctx context.Context, msg request) (json.RawMessage, error) {
	resp, err := t.post(ctx, msg)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	match := func(r response) (json.RawMessage, bool, error) {
		var id int64
		if json.Unmarshal(r.ID, &id) != nil || id != *msg.ID || r.Method != "" {
			return nil, false, nil
		}
		if r.Error != nil {
			return nil, true, r.Error
		}
		return r.Result, true, nil
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 32<<20)
		var data strings.Builder
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "data:"):
				data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			case line == "" && data.Len() > 0:
				var r response
				if json.Unmarshal([]byte(data.String()), &r) == nil {
					if res, ok, err := match(r); ok {
						return res, err
					}
				}
				data.Reset()
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("the server closed the stream without answering")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var r response
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("unreadable reply: %w", err)
	}
	res, ok, err := match(r)
	if !ok {
		return nil, errors.New("reply did not match the request")
	}
	return res, err
}

func (t *httpTransport) notify(ctx context.Context, msg request) error {
	resp, err := t.post(ctx, msg)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (t *httpTransport) close() error {
	t.mu.Lock()
	session := t.session
	t.mu.Unlock()
	if session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Mcp-Session-Id", session)
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if t.token != nil {
		if tok, _ := t.token(ctx, false); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	if resp, err := t.client.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	return nil
}
