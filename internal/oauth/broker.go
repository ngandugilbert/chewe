// Package oauth signs in to services in the browser: MCP servers that need
// authorization and model providers that offer an OAuth login.
//
// A sign-in opens (or shows) an authorization URL and waits for the
// browser to come back to a callback server on this computer. When the
// browser can't reach it (chewe runs on another machine, the port is
// blocked) the owner pastes the address the browser ended on into /auth,
// which completes the same sign-in.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Verifier returns a PKCE code verifier (RFC 7636).
func Verifier() string { return random(32) }

// S256 is the PKCE challenge for a verifier.
func S256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Flow describes one sign-in.
type Flow struct {
	// Name says what is being signed in to, for the owner.
	Name string
	// Host and Port of the callback server; Port 0 picks a free one.
	// Host defaults to localhost.
	Host string
	Port int
	// Path of the callback, default /callback.
	Path string
	// AuthURL builds the authorization URL for a redirect URI and state.
	AuthURL func(redirectURI, state string) (string, error)
	// Finish exchanges the code once the browser returns. iss is the
	// issuer the server reported with the code, if any.
	Finish func(ctx context.Context, code, iss, redirectURI string) error
}

// Pending is a sign-in waiting for the browser.
type Pending struct {
	Name        string
	URL         string // open this in a browser
	RedirectURI string
	// Listening is false when the callback server couldn't start: the
	// owner must paste the address the browser ends on into /auth.
	Listening bool
	State     string

	started  time.Time
	once     sync.Once
	done     chan struct{}
	err      error
	servers  []*http.Server
	finishFn func(code, iss, errText string)
}

// Wait blocks until the sign-in finishes, fails or ctx ends.
func (p *Pending) Wait(ctx context.Context) error {
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done is closed when the sign-in has finished.
func (p *Pending) Done() <-chan struct{} { return p.done }

// Err is the outcome once Done is closed.
func (p *Pending) Err() error {
	select {
	case <-p.done:
		return p.err
	default:
		return nil
	}
}

// Broker runs sign-ins. The zero value is ready to use.
type Broker struct {
	// OpenBrowser, when set, opens authorization URLs (on the computer
	// chewe runs on).
	OpenBrowser func(url string) error
	// Timeout is how long a sign-in waits for the browser (default 15m).
	Timeout time.Duration
	Log     *slog.Logger

	mu      sync.Mutex
	pending map[string]*Pending // by state
}

// ErrExpired means a sign-in waited too long.
var ErrExpired = errors.New("the sign-in expired; start it again")

// Start begins a sign-in: it starts the callback server, builds the URL
// and opens it in a browser when it can.
func (b *Broker) Start(f Flow) (*Pending, error) {
	host := f.Host
	if host == "" {
		host = "localhost"
	}
	path := f.Path
	if path == "" {
		path = "/callback"
	}
	p := &Pending{Name: f.Name, State: random(24), started: time.Now(), done: make(chan struct{})}

	// Listen on IPv4 and, on the same port, IPv6 loopback: browsers may
	// resolve localhost to either.
	port := f.Port
	var listeners []net.Listener
	if l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
		listeners = append(listeners, l)
		port = l.Addr().(*net.TCPAddr).Port
		if host == "localhost" {
			if l6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
				listeners = append(listeners, l6)
			}
		}
	} else if port == 0 {
		return nil, fmt.Errorf("starting the sign-in callback: %w", err)
	} else if b.Log != nil {
		b.Log.Warn("sign-in callback port busy; the link must be pasted", "port", port, "err", err)
	}
	p.RedirectURI = "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + path
	p.Listening = len(listeners) > 0

	u, err := f.AuthURL(p.RedirectURI, p.State)
	if err != nil {
		for _, l := range listeners {
			_ = l.Close()
		}
		return nil, err
	}
	p.URL = u

	finish := func(code, iss, errText string) {
		p.once.Do(func() {
			switch {
			case errText != "":
				p.err = fmt.Errorf("sign-in refused: %s", errText)
			case code == "":
				p.err = errors.New("the sign-in link has no code")
			default:
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				p.err = f.Finish(ctx, code, iss, p.RedirectURI)
				cancel()
			}
			b.forget(p)
			close(p.done)
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != p.State {
			http.Error(w, "This sign-in link doesn't match a sign-in in progress.", http.StatusBadRequest)
			return
		}
		finish(q.Get("code"), q.Get("iss"), errorText(q))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		title, msg := "Signed in", "You're signed in to "+p.Name+". You can close this tab."
		if p.err != nil {
			title, msg = "Sign-in failed", p.err.Error()
		}
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title><body style="font-family:system-ui;max-width:32em;margin:4em auto"><h2>%s</h2><p>%s</p>`,
			html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
	})
	for _, l := range listeners {
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		p.servers = append(p.servers, srv)
		go func() { _ = srv.Serve(l) }()
	}
	p.finishFn = finish

	b.mu.Lock()
	if b.pending == nil {
		b.pending = map[string]*Pending{}
	}
	b.pending[p.State] = p
	b.mu.Unlock()

	timeout := b.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	go func() {
		select {
		case <-p.done:
		case <-time.After(timeout):
			p.once.Do(func() {
				p.err = ErrExpired
				b.forget(p)
				close(p.done)
			})
		}
		// Let the browser's page render before the server goes away.
		time.Sleep(2 * time.Second)
		for _, s := range p.servers {
			_ = s.Close()
		}
	}()

	if b.OpenBrowser != nil {
		if err := b.OpenBrowser(p.URL); err != nil && b.Log != nil {
			b.Log.Info("couldn't open a browser", "err", err)
		}
	}
	return p, nil
}

func errorText(q url.Values) string {
	e := q.Get("error")
	if e == "" {
		return ""
	}
	if d := q.Get("error_description"); d != "" {
		return e + ": " + d
	}
	return e
}

func (b *Broker) forget(p *Pending) {
	b.mu.Lock()
	if b.pending[p.State] == p {
		delete(b.pending, p.State)
	}
	b.mu.Unlock()
}

// Pending lists sign-ins waiting for the browser, oldest first.
func (b *Broker) Pending() []*Pending {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*Pending, 0, len(b.pending))
	for _, p := range b.pending {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].started.Before(out[j].started) })
	return out
}

// Complete finishes a sign-in from what the owner pasted: the address the
// browser ended on (even an error page's), its query string, or — with
// only one sign-in waiting — the bare code.
func (b *Broker) Complete(ctx context.Context, pasted string) (*Pending, error) {
	pasted = strings.Trim(strings.TrimSpace(pasted), `"'<>`)
	if pasted == "" {
		return nil, errors.New("paste the address the browser ended on")
	}
	var q url.Values
	switch {
	case strings.Contains(pasted, "://"):
		u, err := url.Parse(pasted)
		if err != nil {
			return nil, fmt.Errorf("that isn't a link: %w", err)
		}
		q = u.Query()
		if q.Get("code") == "" && q.Get("error") == "" && u.Fragment != "" {
			q, _ = url.ParseQuery(u.Fragment)
		}
	case strings.Contains(pasted, "="):
		q, _ = url.ParseQuery(strings.TrimPrefix(pasted, "?"))
	default:
		q = url.Values{"code": {pasted}}
	}

	b.mu.Lock()
	var p *Pending
	if s := q.Get("state"); s != "" {
		p = b.pending[s]
	} else if len(b.pending) == 1 {
		for _, x := range b.pending {
			p = x
		}
	}
	b.mu.Unlock()
	switch {
	case p == nil && q.Get("state") != "":
		return nil, errors.New("that link belongs to a sign-in that is no longer waiting; start it again")
	case p == nil && len(b.Pending()) == 0:
		return nil, errors.New("no sign-in is waiting")
	case p == nil:
		return nil, errors.New("several sign-ins are waiting; paste the whole address so I can tell which")
	}
	p.finishFn(q.Get("code"), q.Get("iss"), errorText(q))
	return p, p.Wait(ctx)
}

// Command implements /auth: with a link, completes a sign-in; without,
// lists the sign-ins that are waiting.
func (b *Broker) Command(ctx context.Context, args string) string {
	if strings.TrimSpace(args) == "" {
		list := b.Pending()
		if len(list) == 0 {
			return "No sign-in is waiting. Sign-ins start from /plugins login <plugin> or /login."
		}
		var s strings.Builder
		s.WriteString("Waiting for sign-in:\n")
		for _, p := range list {
			fmt.Fprintf(&s, "\n• %s\n  %s\n", p.Name, p.URL)
		}
		s.WriteString("\nOpen the link, approve, then — if the page that follows doesn't load — paste its address: /auth <address>")
		return s.String()
	}
	p, err := b.Complete(ctx, args)
	if err != nil {
		return "Sign-in not finished: " + err.Error()
	}
	return "Signed in to " + p.Name + "."
}

// Instructions tells the owner how to finish a sign-in.
func (p *Pending) Instructions() string {
	var s strings.Builder
	fmt.Fprintf(&s, "Sign in to %s:\n%s\n\n", p.Name, p.URL)
	if p.Listening {
		s.WriteString("After you approve, the browser returns here on its own. If it can't (chewe runs on another computer), copy the address the browser ends on — even an error page — and send /auth <address>.")
	} else {
		s.WriteString("After you approve, the browser will fail to load a localhost page; copy that page's address and send /auth <address>.")
	}
	return s.String()
}

// OpenBrowser opens a URL with the system's browser.
func OpenBrowser(u string) error {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return errors.New("not a web address")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u) // #nosec G204 -- an http(s) URL as one argument, no shell
	case "darwin":
		cmd = exec.Command("open", u) // #nosec G204 -- as above
	default:
		cmd = exec.Command("xdg-open", u) // #nosec G204 -- as above
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
