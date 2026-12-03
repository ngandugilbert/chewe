// Command chewe runs the assistant.
//
//	chewe init                 write chewe.yaml from the example
//	chewe chat                 talk to the agent in this terminal
//	chewe serve                run Slack/Discord (and the terminal with -tty)
//	chewe pair list|approve    manage people waiting for access
//	chewe memories [query]     inspect what the agent has learned
//	chewe learn                run one learning pass now
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/chewe-ai/chewe/internal/app"
	"github.com/chewe-ai/chewe/internal/config"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/update"
	"golang.org/x/term"
)

// version is set at release time with -ldflags "-X main.version=v1.2.3";
// `go install` builds report their module version instead.
var version = "0.1.0-dev"

func init() {
	if version != "0.1.0-dev" {
		return
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("chewe", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultPath(), "config file")
	tty := fs.Bool("tty", false, "serve: also attach the terminal channel")
	checkOnly := fs.Bool("check", false, "update: only check, don't install")
	fs.Usage = usage
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmd := fs.Arg(0)
	rest := fs.Args()
	if len(rest) > 0 {
		rest = rest[1:]
	}
	// Allow flags after the subcommand too: chewe serve -tty
	if len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		rest = fs.Args()
	}

	switch cmd {
	case "", "help", "-h", "--help":
		usage()
		return nil
	case "version":
		fmt.Println("chewe", version)
		printUpdate(*cfgPath)
		return nil
	case "update":
		return runUpdate(*checkOnly, rest)
	case "init":
		return initConfig(*cfgPath)
	}

	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	if cmd == "chat" && interactive {
		// First run: start with an empty config and set everything up in the interface.
		if _, err := config.Bootstrap(*cfgPath); err != nil {
			return err
		}
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s not found; run `chewe init` first", *cfgPath)
		}
		return err
	}

	switch cmd {
	case "chat":
		if interactive {
			// Full-screen interface; logs go to a file so they can't corrupt the screen.
			if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
				return err
			}
			logPath := filepath.Join(cfg.DataDir, "chewe.log")
			f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- log in the owner's data dir
			if err != nil {
				return err
			}
			defer f.Close()
			// Channels enabled in the config (or with /connect) run here too.
			return serve(cfg, app.Options{Terminal: true, TUI: true, Remote: true, Version: version}, newLogger(cfg.LogLevel, cfg.LogFormat, f))
		}
		// Piped input: plain line mode. Logs would interleave; keep only warnings.
		return serve(cfg, app.Options{Terminal: true, Version: version}, newLogger("warn", "", os.Stderr))
	case "serve":
		return serve(cfg, app.Options{Terminal: *tty, Remote: true, Version: version}, newLogger(cfg.LogLevel, cfg.LogFormat, os.Stderr))
	case "pair":
		return pair(cfg, rest)
	case "memories":
		return memories(cfg, strings.Join(rest, " "))
	case "learn":
		return learnNow(cfg)
	}
	usage()
	return fmt.Errorf("unknown command %q", cmd)
}

func serve(cfg *config.Config, opts app.Options, log *slog.Logger) error {
	a, err := app.New(cfg, opts, log)
	if err != nil {
		return err
	}
	defer a.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if opts.Terminal && (opts.TUI || !opts.Remote) {
		// `chat` ends with the terminal, after finishing any reply in progress.
		a.Gateway.OnChannelClosed = func(name string) {
			if name == "cli" {
				a.Gateway.WaitIdle()
				stop()
			}
		}
	}
	log.Info("chewe started", "version", version, "model", cfg.Agent.Model, "workspace", cfg.Workspace)
	return a.Run(ctx)
}

func pair(cfg *config.Config, args []string) error {
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if len(args) == 0 || args[0] == "list" {
		ids, err := st.PendingIdentities(ctx)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			fmt.Println("no pending pairing requests")
		}
		for _, id := range ids {
			fmt.Printf("%s  %-8s %s %s\n", id.Code, id.Channel, id.UserID, id.Display)
		}
		return nil
	}
	if args[0] == "approve" && len(args) == 2 {
		id, err := st.ApprovePairing(ctx, args[1])
		if err != nil {
			return err
		}
		if id == nil {
			return fmt.Errorf("no pending request with code %s", args[1])
		}
		fmt.Printf("approved %s user %s\n", id.Channel, id.UserID)
		return nil
	}
	return fmt.Errorf("usage: chewe pair [list | approve CODE]")
}

func memories(cfg *config.Config, query string) error {
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		return err
	}
	defer st.Close()
	var ms []store.Memory
	if query == "" {
		ms, err = st.ListMemories(context.Background(), "", 200)
	} else {
		ms, err = st.SearchMemories(context.Background(), query, 50)
	}
	if err != nil {
		return err
	}
	for _, m := range ms {
		fmt.Printf("#%-4d %-10s %.1f  %s\n", m.ID, m.Kind, m.Confidence, m.Content)
	}
	if len(ms) == 0 {
		fmt.Println("no memories")
	}
	return nil
}

func learnNow(cfg *config.Config) error {
	a, err := app.New(cfg, app.Options{}, newLogger("info", cfg.LogFormat, os.Stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	if !cfg.LearningEnabled() {
		return fmt.Errorf("learning is disabled in config")
	}
	ctx := context.Background()
	sessions, err := a.Store.SessionsToReflect(ctx, 0, 0)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if err := a.Learner.ReflectSession(ctx, s.ID); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", s.ID, err)
		}
	}
	fmt.Printf("reviewed %d conversation(s)\n", len(sessions))
	return nil
}

func initConfig(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	}
	src, err := os.Open("chewe.example.yaml")
	if err != nil {
		return fmt.Errorf("chewe.example.yaml not found next to you: %w", err)
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600) // #nosec G304 -- the config path the owner chose
	if err != nil {
		return err
	}
	defer dst.Close()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	fmt.Printf("wrote %s — set your provider API key, then run `chewe chat`\n", path)
	return nil
}

// printUpdate tells someone running `chewe version` in a terminal about a
// newer release. Scripts (output not a terminal) get only the version line.
func printUpdate(cfgPath string) {
	if !term.IsTerminal(int(os.Stdout.Fd())) || update.Disabled() || !update.Checkable(version) {
		return
	}
	if cfg, err := config.Load(cfgPath); err == nil && !cfg.UpdateChecks() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if rel, err := update.NewChecker(version).Check(ctx, false); err == nil && rel != nil {
		fmt.Println()
		fmt.Println(update.Notice(version, *rel))
	}
}

// runUpdate checks for a newer release and installs it over this binary.
func runUpdate(checkOnly bool, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var target update.Release
	switch {
	case len(args) > 1:
		return errors.New("usage: chewe update [-check] [VERSION]")
	case len(args) == 1: // a specific version, e.g. to go back to one
		tag := args[0]
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
		target = update.Release{Version: tag}
	default:
		if !update.Checkable(version) {
			return fmt.Errorf("this is a development build (%s): name the version to install, e.g. chewe update v0.1.0", version)
		}
		fmt.Println("Checking for a newer version…")
		latest, err := update.NewChecker(version).Latest(ctx, true)
		if err != nil {
			return err
		}
		if latest == nil || !update.Newer(latest.Version, version) {
			fmt.Printf("You're up to date: chewe %s is the latest release.\n", version)
			return nil
		}
		target = *latest
		fmt.Printf("Chewe %s is available (you have %s).\n", latest.Version, version)
		if latest.URL != "" {
			fmt.Println("What's new:", latest.URL)
		}
	}
	if checkOnly {
		fmt.Println("Run chewe update to install it.")
		return nil
	}
	in := &update.Installer{Log: func(f string, a ...any) { fmt.Printf("==> "+f+"\n", a...) }}
	exe, err := in.Install(ctx, target.Version)
	if errors.Is(err, update.ErrNeedsRoot) {
		return fmt.Errorf("%w: run it as root (sudo chewe update)", err)
	}
	if err != nil {
		return err
	}
	fmt.Printf("==> Installed chewe %s at %s\n", strings.TrimPrefix(target.Version, "v"), exe)
	if restarted, err := update.RestartService(exe); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	} else if restarted {
		fmt.Println("==> Restarted the chewe service")
	}
	fmt.Println("Restart any chewe that is already running (chat or serve) to use the new version.")
	return nil
}

func dbPath(cfg *config.Config) string { return cfg.DataDir + string(os.PathSeparator) + "chewe.db" }

func newLogger(level, format string, w io.Writer) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	opts := &slog.HandlerOptions{Level: l}
	if strings.EqualFold(format, "json") {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

func usage() {
	fmt.Print(`chewe — a personal AI assistant

Usage: chewe [-config chewe.yaml] <command>

Commands:
  init               create chewe.yaml from chewe.example.yaml
  chat               talk to your assistant in this terminal; type / for
                     setup commands (/login, /model, /connect…)
  serve [-tty]       connect Slack/Discord (and the terminal with -tty)
  pair list          show people waiting for access
  pair approve CODE  let someone talk to your assistant
  memories [query]   list or search what the assistant has learned
  learn              run a learning pass over recent conversations now
  update [-check] [VERSION]
                     install the newest release (or VERSION, e.g. v0.2.0);
                     -check only says whether there is one
  version            print the version
`)
}
