package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/secrets"
	"github.com/chewe-ai/chewe/internal/tools"
)

// Processes tracks the commands the shell tool started that are still (or
// were recently) running: dev servers, watchers, long builds. Each one runs in
// its own process group (a job object on Windows) so stopping it also stops
// everything it spawned, e.g. the node process behind "npm run dev".
type Processes struct {
	Workdir string

	mu    sync.Mutex
	next  int
	procs map[int]*Process
}

// NewProcesses creates a process manager whose commands run in workdir.
func NewProcesses(workdir string) *Processes {
	return &Processes{Workdir: workdir, procs: map[int]*Process{}}
}

const (
	maxRunning   = 16        // background processes alive at once
	keepFinished = 10        // finished ones kept for their output
	outputKeep   = 256 << 10 // bytes of output kept per process (the tail)
)

// Process is one started command.
type Process struct {
	ID      int
	Command string
	Dir     string
	PID     int
	Started time.Time

	cmd   *exec.Cmd
	group *procGroup
	out   *tailBuffer
	read  sync.WaitGroup // output reader
	done  chan struct{}

	mu      sync.Mutex
	ended   time.Time
	exitErr error
	stopped bool // ended because we stopped it
}

// ProcessInfo is a snapshot of a process for listings.
type ProcessInfo struct {
	ID      int
	Command string
	PID     int
	Started time.Time
	Running bool
	Ended   time.Time
	Exit    string // "" while running
	URLs    []string
	Stopped bool
}

// start launches command with its output captured. It is not tracked until adopted.
func (m *Processes) start(command string) (*Process, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		// #nosec G204 -- the shell tool exists to run commands; it is owner-only and off unless tools.allow_dangerous is set
		cmd = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", command)
	} else {
		// #nosec G204 -- see above
		cmd = exec.Command("sh", "-c", command)
	}
	cmd.Dir = m.Workdir
	// Without chewe's own keys and tokens: a prompt-injected "env" must not print them.
	cmd.Env = append(secrets.Env(),
		"CI=true",      // tools skip interactive prompts and spinners
		"BROWSER=none", // create-react-app & co. must not open a browser
		"FORCE_COLOR=0", "NO_COLOR=1",
	)
	prepareGroup(cmd)

	// Our own pipe, not cmd.StdoutPipe: Wait must return when the command
	// exits even if a grandchild (a dev server) still holds the pipe open.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	_ = pw.Close()

	p := &Process{Command: command, Dir: m.Workdir, PID: cmd.Process.Pid, Started: time.Now(),
		cmd: cmd, group: attachGroup(cmd), out: &tailBuffer{max: outputKeep}, done: make(chan struct{})}
	p.read.Go(func() {
		_, _ = io.Copy(p.out, pr)
		_ = pr.Close()
	})
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.ended, p.exitErr = time.Now(), err
		p.mu.Unlock()
		// Give the reader a moment to drain what the command printed last.
		drained := make(chan struct{})
		go func() { p.read.Wait(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(500 * time.Millisecond):
		}
		p.group.release()
		close(p.done)
	}()
	return p, nil
}

// adopt tracks p and gives it an id.
func (m *Processes) adopt(p *Process) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	p.ID = m.next
	m.procs[p.ID] = p
	m.pruneLocked()
}

// pruneLocked forgets the oldest finished processes beyond keepFinished.
func (m *Processes) pruneLocked() {
	var finished []*Process
	for _, p := range m.procs {
		if !p.Running() {
			finished = append(finished, p)
		}
	}
	if len(finished) <= keepFinished {
		return
	}
	slices.SortFunc(finished, func(a, b *Process) int { return a.ID - b.ID })
	for _, p := range finished[:len(finished)-keepFinished] {
		delete(m.procs, p.ID)
	}
}

func (m *Processes) running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, p := range m.procs {
		if p.Running() {
			n++
		}
	}
	return n
}

// Get returns a tracked process.
func (m *Processes) Get(id int) (*Process, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.procs[id]
	return p, ok
}

// List returns all tracked processes, running ones first, newest first.
func (m *Processes) List() []ProcessInfo {
	m.mu.Lock()
	ps := make([]*Process, 0, len(m.procs))
	for _, p := range m.procs {
		ps = append(ps, p)
	}
	m.mu.Unlock()
	out := make([]ProcessInfo, len(ps))
	for i, p := range ps {
		out[i] = p.Info()
	}
	slices.SortFunc(out, func(a, b ProcessInfo) int {
		if a.Running != b.Running {
			if a.Running {
				return -1
			}
			return 1
		}
		return b.ID - a.ID
	})
	return out
}

// Stop stops a process and everything it started.
func (m *Processes) Stop(id int) error {
	p, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("no process #%d", id)
	}
	if !p.Running() {
		return fmt.Errorf("process #%d already ended (%s)", id, p.Info().Exit)
	}
	p.Stop()
	return nil
}

// StopAll stops every running process; call it on shutdown.
func (m *Processes) StopAll() int {
	n := 0
	for _, info := range m.List() {
		if !info.Running {
			continue
		}
		if p, ok := m.Get(info.ID); ok {
			p.Stop()
			n++
		}
	}
	return n
}

// Summary is a human-readable listing (for !processes).
func (m *Processes) Summary() string {
	list := m.List()
	if len(list) == 0 {
		return "No background processes."
	}
	var b strings.Builder
	for _, p := range list {
		state := "running " + time.Since(p.Started).Round(time.Second).String()
		if !p.Running {
			state = p.Exit
		}
		fmt.Fprintf(&b, "#%d [%s] %s", p.ID, state, oneLine(p.Command, 80))
		if len(p.URLs) > 0 {
			fmt.Fprintf(&b, " — %s", strings.Join(p.URLs, " "))
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// StopArg stops "3", "#3" or "all" and says what happened.
func (m *Processes) StopArg(arg string) (string, error) {
	arg = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(arg), "#"))
	if strings.EqualFold(arg, "all") {
		return fmt.Sprintf("Stopped %d process(es).", m.StopAll()), nil
	}
	id, err := strconv.Atoi(arg)
	if err != nil {
		return "", errors.New(`give a process id (from the list) or "all"`)
	}
	if err := m.Stop(id); err != nil {
		return "", err
	}
	return fmt.Sprintf("Stopped process #%d.", id), nil
}

// Running reports whether the process is still alive.
func (p *Process) Running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Stop ends the process tree and waits briefly for it to go.
func (p *Process) Stop() {
	if !p.Running() {
		return
	}
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.group.kill(p.cmd)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
}

// Info snapshots the process.
func (p *Process) Info() ProcessInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	info := ProcessInfo{ID: p.ID, Command: p.Command, PID: p.PID, Started: p.Started, Running: p.Running(),
		Ended: p.ended, Stopped: p.stopped, URLs: findURLs(p.out.String())}
	if !info.Running {
		switch {
		case p.stopped:
			info.Exit = "stopped"
		case p.exitErr != nil:
			info.Exit = "exited: " + p.exitErr.Error()
		default:
			info.Exit = "exited: 0"
		}
	}
	return info
}

// Output returns the last n lines of output (all kept output when n <= 0),
// with terminal colour codes removed.
func (p *Process) Output(n int) string {
	s := stripANSI(p.out.String())
	if n > 0 {
		lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
		if len(lines) > n {
			s = fmt.Sprintf("…[%d earlier lines]\n", len(lines)-n) + strings.Join(lines[len(lines)-n:], "\n")
		}
	}
	if p.out.Dropped() > 0 && n <= 0 {
		s = fmt.Sprintf("…[%d earlier bytes dropped]\n", p.out.Dropped()) + s
	}
	return s
}

// ---- tools ----

// Shell returns the shell tool and the tools to manage what it leaves
// running. Dangerous: only offered to the owner, and only when
// tools.allow_dangerous is enabled.
func Shell(m *Processes, timeout time.Duration) []tools.Tool {
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	type shellArgs struct {
		Command        string `json:"command"`
		Background     bool   `json:"background"`
		TimeoutSeconds int    `json:"timeout_seconds"`
		WaitSeconds    int    `json:"wait_seconds"`
		WaitFor        string `json:"wait_for"`
	}
	type idArgs struct {
		ID    int `json:"id"`
		Lines int `json:"lines"`
	}
	type stopArgs struct {
		ID  int  `json:"id"`
		All bool `json:"all"`
	}
	shellName := "PowerShell"
	if runtime.GOOS != "windows" {
		shellName = "sh"
	}
	return []tools.Tool{
		tools.New("shell",
			"Run a command on the host ("+shellName+") and return its combined output. Prefer read-only commands; explain before doing anything destructive.\n"+
				"Commands that keep running — dev servers (npm run dev, npm start, vite, next dev, python -m http.server, rails s), watchers, tail -f — MUST use background:true. "+
				"The call then returns after the server is up (a URL appears in its output, wait_for matches, or wait_seconds pass) with a process id, its output so far and any local URLs; the process keeps running. "+
				"Use process_list, process_output and process_stop to manage it. "+
				"A foreground command still running at its timeout is moved to the background rather than killed. "+
				"Commands get no stdin, so pass non-interactive flags (-y, --yes, --no-input).",
			`{"type":"object","properties":{
				"command":{"type":"string"},
				"background":{"type":"boolean","description":"keep the process running after the call returns (servers, watchers)"},
				"timeout_seconds":{"type":"integer","description":"foreground: how long to wait before moving the command to the background (default 90)"},
				"wait_seconds":{"type":"integer","description":"background: longest wait for startup output before returning (default 15, max 90)"},
				"wait_for":{"type":"string","description":"background: return as soon as the output matches this regular expression, e.g. 'ready in|compiled'"}
			},"required":["command"]}`,
			tools.RiskDangerous,
			func(ctx context.Context, _ tools.Caller, a shellArgs) (string, error) {
				if strings.TrimSpace(a.Command) == "" {
					return "", errors.New("command is empty")
				}
				var ready *regexp.Regexp
				if a.WaitFor != "" {
					re, err := regexp.Compile(a.WaitFor)
					if err != nil {
						return "", fmt.Errorf("wait_for: %w", err)
					}
					ready = re
				}
				if a.Background && m.running() >= maxRunning {
					return "", fmt.Errorf("%d background processes are already running; stop some first:\n%s", maxRunning, m.Summary())
				}
				p, err := m.start(a.Command)
				if err != nil {
					return "", err
				}
				if a.Background {
					m.adopt(p)
					wait := time.Duration(a.WaitSeconds) * time.Second
					if wait <= 0 {
						wait = 15 * time.Second
					}
					wait = min(wait, 90*time.Second, untilDeadline(ctx))
					waitStartup(ctx, p, wait, ready)
					return describe(p, "background"), nil
				}

				wait := timeout
				if a.TimeoutSeconds > 0 {
					wait = time.Duration(a.TimeoutSeconds) * time.Second
				}
				wait = min(wait, untilDeadline(ctx))
				select {
				case <-p.done:
					res := strings.TrimSpace(p.Output(0))
					res = truncate(res, 30_000)
					info := p.Info()
					if res == "" {
						res = "(no output)"
					}
					if info.Exit != "exited: 0" {
						return fmt.Sprintf("%s\n[%s]", res, info.Exit), nil
					}
					return res, nil
				case <-ctx.Done():
					if errors.Is(ctx.Err(), context.Canceled) {
						p.Stop() // the turn was interrupted
						return "", ctx.Err()
					}
					m.adopt(p)
					return describe(p, "timeout"), nil
				case <-time.After(wait):
					m.adopt(p)
					return describe(p, "timeout"), nil
				}
			}),
		tools.New("process_list",
			"List the background processes started with the shell tool (servers, watchers): id, state, command and local URLs.",
			`{"type":"object","properties":{}}`, tools.RiskDangerous,
			func(context.Context, tools.Caller, struct{}) (string, error) {
				return m.Summary(), nil
			}),
		tools.New("process_output",
			"Read the recent output of a background process: check that a server started, find its URL, or see errors.",
			`{"type":"object","properties":{"id":{"type":"integer"},"lines":{"type":"integer","description":"last N lines (default 80)"}},"required":["id"]}`,
			tools.RiskDangerous,
			func(_ context.Context, _ tools.Caller, a idArgs) (string, error) {
				p, ok := m.Get(a.ID)
				if !ok {
					return "", fmt.Errorf("no process #%d; known:\n%s", a.ID, m.Summary())
				}
				if a.Lines <= 0 {
					a.Lines = 80
				}
				info := p.Info()
				state := "running"
				if !info.Running {
					state = info.Exit
				}
				out := truncate(strings.TrimSpace(p.Output(a.Lines)), 30_000)
				if out == "" {
					out = "(no output yet)"
				}
				head := fmt.Sprintf("#%d [%s] %s", p.ID, state, p.Command)
				if len(info.URLs) > 0 {
					head += "\nURLs: " + strings.Join(info.URLs, " ")
				}
				return head + "\n\n" + out, nil
			}),
		tools.New("process_stop",
			"Stop a background process (and everything it started), or all of them.",
			`{"type":"object","properties":{"id":{"type":"integer"},"all":{"type":"boolean"}}}`,
			tools.RiskDangerous,
			func(_ context.Context, _ tools.Caller, a stopArgs) (string, error) {
				if a.All {
					return fmt.Sprintf("Stopped %d process(es).", m.StopAll()), nil
				}
				if a.ID == 0 {
					return "", errors.New("give an id or all:true")
				}
				if err := m.Stop(a.ID); err != nil {
					return "", err
				}
				return fmt.Sprintf("Stopped process #%d.", a.ID), nil
			}),
	}
}

// untilDeadline is the time left before ctx's deadline, less a margin so the
// tool can answer before the harness gives up on it.
func untilDeadline(ctx context.Context) time.Duration {
	d, ok := ctx.Deadline()
	if !ok {
		return time.Hour
	}
	return max(time.Until(d)-3*time.Second, time.Second)
}

// waitStartup waits until p exits, prints a URL (or matches ready), or wait passes.
func waitStartup(ctx context.Context, p *Process, wait time.Duration, ready *regexp.Regexp) {
	deadline := time.After(wait)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ctx.Done():
			return
		case <-deadline:
			return
		case <-tick.C:
			out := stripANSI(p.out.String())
			if ready != nil && ready.MatchString(out) {
				return
			}
			if ready == nil && len(findURLs(out)) > 0 {
				// Servers print several lines around the URL; let them land.
				select {
				case <-p.done:
				case <-time.After(time.Second):
				}
				return
			}
		}
	}
}

// describe reports a process that is (or was) handed to the background.
func describe(p *Process, why string) string {
	info := p.Info()
	var b strings.Builder
	switch {
	case !info.Running:
		fmt.Fprintf(&b, "Process #%d ended before it was ready [%s].\n", p.ID, info.Exit)
	case why == "timeout":
		fmt.Fprintf(&b, "Still running after the timeout, so it was moved to the background as process #%d (pid %d). "+
			"Check it with process_output, stop it with process_stop.\n", p.ID, p.PID)
	default:
		fmt.Fprintf(&b, "Running in the background as process #%d (pid %d). "+
			"Check it with process_output, stop it with process_stop.\n", p.ID, p.PID)
	}
	if len(info.URLs) > 0 {
		fmt.Fprintf(&b, "URLs: %s\n", strings.Join(info.URLs, " "))
	}
	out := strings.TrimSpace(p.Output(60))
	if out == "" {
		out = "(no output yet)"
	}
	b.WriteString("\nOutput so far:\n")
	b.WriteString(truncate(out, 15_000))
	return b.String()
}

var (
	reANSI = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)`)
	reURL  = regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1?\]|(?:\d{1,3}\.){3}\d{1,3}|[a-zA-Z0-9.-]+\.local)(?::\d{2,5})?(?:/[^\s"'<>)\]]*)?`)
)

func stripANSI(s string) string { return reANSI.ReplaceAllString(s, "") }

// findURLs lists the distinct local/LAN URLs a server printed, in order.
func findURLs(s string) []string {
	var out []string
	for _, u := range reURL.FindAllString(stripANSI(s), -1) {
		u = strings.TrimRight(u, ".,;:")
		if !slices.Contains(out, u) {
			out = append(out, u)
		}
		if len(out) == 5 {
			break
		}
	}
	return out
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	dropped int64
}

func (t *tailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if over := len(t.buf) - t.max; over > 0 {
		t.dropped += int64(over)
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(b), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tailBuffer) Dropped() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dropped
}
