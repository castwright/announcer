package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/config"
	"github.com/castwright/announcer/internal/history"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/secrets"
	"github.com/castwright/announcer/internal/send"
)

// Env is everything run touches outside itself, so tests can swap it.
type Env struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	IsTTY      bool
	ReadSecret func() (string, error) // reads without echo; only used on a terminal
	Kinds      map[string]platform.Kind
	HTTP       *http.Client
	Now        func() time.Time
	Secrets    func() (secrets.Store, error)
	ConfigDir  func() (string, error)
	Getenv     func(string) string

	stdin *bufio.Reader
}

// Exit codes.
const (
	exitOK      = 0 // everything asked for went out
	exitError   = 1 // nothing went out: bad config, bad arguments, all blocked
	exitPartial = 2 // some targets failed, are unknown, or were skipped
)

const usage = `announcer sends one go-live message to every platform at once.

Usage:
  announcer init                      write an example config.toml
  announcer targets                   list targets and whether each is ready
  announcer login [--new-secret] <target>  sign a target in (webhook URL, app password, or the browser);
                                      an app secret already stored for this app is reused
  announcer logout <target>           forget it
  announcer preview [flags]           show each target's message, without sending
  announcer send [flags]              send it
  announcer history [-n N]            list past sends
  announcer retry [<send-id>|last]    send again to the targets that failed
  announcer serve [--addr HOST:PORT]  the same, in a browser on this computer (default 127.0.0.1:7466)
  announcer version
  announcer --castwright [flags]      run as a Castwright plugin: the dock, and the announce.* actions

Flags for preview and send:
  -t, --template NAME   the template (default: config's default)
  --var NAME=VALUE      a template variable, e.g. --var title="Fixing a G11" (repeatable)
  --to ID,ID            only these targets
  -y, --yes             send without asking (send and retry)

Retry flags:
  --unknown             also retry targets whose result is unknown (they may have posted)

Config lives in %s.
Secrets live in the OS keyring under the service %q.
`

func run(ctx context.Context, args []string, env *Env) int {
	env.stdin = bufio.NewReader(env.Stdin)
	if len(args) == 0 {
		printUsage(env)
		return exitError
	}
	cmd, rest := args[0], args[1:]
	var err error
	code := exitOK
	if strings.HasPrefix(cmd, "--castwright") {
		cmd, rest = "--castwright", args
	}
	switch cmd {
	case "--castwright":
		err = cmdPlugin(ctx, env, rest)
	case "help", "-h", "--help":
		printUsage(env)
		return exitOK
	case "version", "--version":
		fmt.Fprintln(env.Stdout, version)
		return exitOK
	case "init":
		err = cmdInit(env)
	case "targets":
		err = cmdTargets(ctx, env)
	case "login":
		err = cmdLogin(ctx, env, rest)
	case "logout":
		err = cmdLogout(env, rest)
	case "preview":
		code, err = cmdPreview(env, rest)
	case "send":
		code, err = cmdSend(ctx, env, rest)
	case "history":
		err = cmdHistory(env, rest)
	case "retry":
		code, err = cmdRetry(ctx, env, rest)
	case "serve":
		err = cmdServe(ctx, env, rest)
	default:
		fmt.Fprintf(env.Stderr, "announcer: no command %q\n\n", cmd)
		printUsage(env)
		return exitError
	}
	if err != nil {
		fmt.Fprintln(env.Stderr, "announcer:", platform.Redact(err.Error()))
		return exitError
	}
	return code
}

func printUsage(env *Env) {
	dir, _ := env.ConfigDir()
	svc, _ := secrets.Service()
	fmt.Fprintf(env.Stdout, usage, dir, svc)
}

func kindNames(env *Env) []string {
	out := make([]string, 0, len(env.Kinds))
	for k := range env.Kinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// loaded is the config with an adapter for every target.
type loaded struct {
	dir      string
	cfg      *config.Config
	adapters map[string]platform.Adapter
}

func load(env *Env) (*loaded, error) {
	dir, err := env.ConfigDir()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(dir, kindNames(env))
	if errors.Is(err, config.ErrNoConfig) {
		return nil, fmt.Errorf("%w: run `announcer init` to write an example", err)
	}
	if err != nil {
		return nil, err
	}
	store, err := env.Secrets()
	if err != nil {
		return nil, err
	}
	l := &loaded{dir: dir, cfg: cfg, adapters: map[string]platform.Adapter{}}
	for id, t := range cfg.Targets {
		l.adapters[id] = env.Kinds[t.Kind].New(platform.Deps{ID: id, Target: t, Secrets: store, HTTP: env.HTTP})
	}
	return l, nil
}

func cmdInit(env *Env) error {
	dir, err := env.ConfigDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, config.FileName)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s is already there; not touching it", path)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(config.Example), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "Wrote %s. Edit it, then `announcer login <target>` for each target.\n", path)
	return nil
}

func cmdTargets(ctx context.Context, env *Env) error {
	l, err := load(env)
	if err != nil {
		return err
	}
	ids := l.cfg.TargetIDs()
	if len(ids) == 0 {
		fmt.Fprintln(env.Stdout, "No targets in config.toml yet.")
		return nil
	}
	health := make([]platform.Health, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		if l.cfg.Targets[id].Disabled {
			health[i] = platform.Health{Detail: "disabled"}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			health[i] = l.adapters[id].Check(cctx)
		}()
	}
	wg.Wait()
	for i, id := range ids {
		mark := "✗"
		if health[i].OK {
			mark = "✓"
		}
		fmt.Fprintf(env.Stdout, "%s %-20s %-8s %s\n", mark, id, l.cfg.Targets[id].Kind, health[i].Detail)
	}
	return nil
}

// keptSecret finds an app secret announcer already holds for id: its own,
// else one from another target of the same kind of app (same client_id).
func keptSecret(l *loaded, id string) (secret, from string) {
	t := l.cfg.Targets[id]
	ids := append([]string{id}, l.cfg.TargetIDs()...)
	for _, other := range ids {
		o := l.cfg.Targets[other]
		if other != id && (t.ClientID == "" || o.ClientID != t.ClientID || !sameApp(o.Kind, t.Kind)) {
			continue
		}
		if k, ok := l.adapters[other].(platform.SecretKeeper); ok {
			if s := k.KeptSecret(); s != "" {
				return s, other
			}
		}
	}
	return "", ""
}

// sameApp: Facebook and Instagram targets sign in through the same Meta app.
func sameApp(a, b string) bool {
	group := func(k string) string {
		if k == "facebook" || k == "instagram" {
			return "meta"
		}
		return k
	}
	return group(a) == group(b)
}

func oneTarget(l *loaded, args []string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("name one target (have: %s)", strings.Join(l.cfg.TargetIDs(), ", "))
	}
	id := args[0]
	if _, ok := l.cfg.Targets[id]; !ok {
		return "", fmt.Errorf("no target %q (have: %s)", id, strings.Join(l.cfg.TargetIDs(), ", "))
	}
	return id, nil
}

func cmdLogin(ctx context.Context, env *Env, args []string) error {
	l, err := load(env)
	if err != nil {
		return err
	}
	fresh := false
	if len(args) > 0 && args[0] == "--new-secret" {
		fresh, args = true, args[1:]
	}
	id, err := oneTarget(l, args)
	if err != nil {
		return err
	}
	kind := env.Kinds[l.cfg.Targets[id].Kind]
	var secret string
	if kind.Prompt != "" {
		from := ""
		if !fresh {
			secret, from = keptSecret(l, id)
		}
		if secret != "" {
			fmt.Fprintf(env.Stdout, "Using the app secret already stored for %s (--new-secret to enter another).\n", from)
		} else if secret, err = readSecret(env, fmt.Sprintf("%s for %s", kind.Prompt, id)); err != nil {
			return err
		}
	}
	if pa, ok := l.adapters[id].(platform.Pasted); ok {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		h, err := pa.LoginPasted(cctx, secret, func(dc platform.DeviceCode) {
			if !dc.Paste {
				fmt.Fprintf(env.Stdout, "Open this in a browser on this computer and sign in:\n\n  %s\n\nWaiting…\n", dc.URL)
				return
			}
			fmt.Fprintf(env.Stdout, "Open this in a browser and sign in:\n\n  %s\n\n"+
				"After you allow it, the browser lands on a localhost page that doesn't load.\n"+
				"That's expected. Copy that page's address and paste it here.\n", dc.URL)
		}, func() (string, error) {
			return readSecret(env, "The address the browser ended on")
		})
		if err != nil {
			return fmt.Errorf("%s: %w (nothing stored)", id, err)
		}
		fmt.Fprintf(env.Stdout, "✓ %s: %s. Stored in the keyring.\n", id, h.Detail)
		return nil
	}
	if ia, ok := l.adapters[id].(platform.Interactive); ok {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		h, err := ia.LoginInteractive(cctx, secret, func(dc platform.DeviceCode) {
			if dc.UserCode == "" {
				fmt.Fprintf(env.Stdout, "Open this in a browser on this computer and sign in:\n\n  %s\n\nWaiting…\n", dc.URL)
				return
			}
			fmt.Fprintf(env.Stdout, "Open %s and enter the code %s (it lasts %s). Waiting…\n",
				dc.URL, dc.UserCode, dc.ExpiresIn.Round(time.Minute))
		})
		if err != nil {
			return fmt.Errorf("%s: %w (nothing stored)", id, err)
		}
		fmt.Fprintf(env.Stdout, "✓ %s: %s. Stored in the keyring.\n", id, h.Detail)
		return nil
	}
	if secret == "" {
		return errors.New("this kind of target has nothing to log in with")
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	h, err := l.adapters[id].Login(cctx, secret)
	if err != nil {
		return fmt.Errorf("%s: %w (nothing stored)", id, err)
	}
	fmt.Fprintf(env.Stdout, "✓ %s: %s. Stored in the keyring.\n", id, h.Detail)
	return nil
}

// readSecret asks on a terminal (hidden) or reads a line from a pipe.
func readSecret(env *Env, what string) (string, error) {
	var secret string
	var err error
	if env.IsTTY {
		fmt.Fprintf(env.Stderr, "%s (typing is hidden): ", what)
		secret, err = env.ReadSecret()
	} else {
		secret, err = env.stdin.ReadString('\n')
		if errors.Is(err, io.EOF) && secret != "" {
			err = nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("reading the secret: %w", err)
	}
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("nothing entered; nothing stored")
	}
	return strings.TrimSpace(secret), nil
}

func cmdLogout(env *Env, args []string) error {
	l, err := load(env)
	if err != nil {
		return err
	}
	id, err := oneTarget(l, args)
	if err != nil {
		return err
	}
	store, err := env.Secrets()
	if err != nil {
		return err
	}
	if err := store.Delete(id); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "Forgot %s's secret.\n", id)
	return nil
}

// sendFlags are preview's and send's flags.
type sendFlags struct {
	template string
	vars     map[string]string
	to       []string
	yes      bool
	unknown  bool
}

func parseFlags(env *Env, name string, args []string) (*sendFlags, []string, error) {
	f := &sendFlags{vars: map[string]string{}}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	fs.StringVar(&f.template, "template", "", "")
	fs.StringVar(&f.template, "t", "", "")
	fs.Func("var", "", func(s string) error {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return errors.New("want NAME=VALUE")
		}
		f.vars[k] = v
		return nil
	})
	fs.Func("to", "", func(s string) error {
		for _, id := range strings.Split(s, ",") {
			if id = strings.TrimSpace(id); id != "" && !slices.Contains(f.to, id) {
				f.to = append(f.to, id)
			}
		}
		return nil
	})
	fs.BoolVar(&f.yes, "yes", false, "")
	fs.BoolVar(&f.yes, "y", false, "")
	if name == "retry" {
		fs.BoolVar(&f.unknown, "unknown", false, "")
	}
	if err := fs.Parse(args); err != nil {
		return nil, nil, err
	}
	return f, fs.Args(), nil
}

func prepare(env *Env, l *loaded, f *sendFlags) (*send.Plan, error) {
	return send.Prepare(l.cfg, l.adapters, f.template, f.vars, f.to, env.Now())
}

func printPlan(env *Env, p *send.Plan) {
	fmt.Fprintf(env.Stdout, "Template %q\n\n", p.Template)
	for _, d := range p.Drafts {
		fmt.Fprintf(env.Stdout, "── %s (%s) %d/%d %s\n", d.Target, d.Kind, d.Count, d.Max, d.Unit)
		for _, line := range strings.Split(d.Text, "\n") {
			fmt.Fprintf(env.Stdout, "   %s\n", line)
		}
		for _, pr := range d.Problems {
			mark := "!"
			switch pr.Level {
			case "error":
				mark = "✗"
			case "info":
				mark = "·"
			}
			fmt.Fprintf(env.Stdout, "   %s %s\n", mark, pr.Message)
		}
		fmt.Fprintln(env.Stdout)
	}
}

func cmdPreview(env *Env, args []string) (int, error) {
	f, rest, err := parseFlags(env, "preview", args)
	if err != nil {
		return exitError, err
	}
	if len(rest) > 0 {
		return exitError, fmt.Errorf("unexpected %q", rest[0])
	}
	l, err := load(env)
	if err != nil {
		return exitError, err
	}
	p, err := prepare(env, l, f)
	if err != nil {
		return exitError, err
	}
	printPlan(env, p)
	if p.Blocked() {
		return exitError, nil
	}
	for _, d := range p.Drafts {
		if d.Blocked() {
			return exitPartial, nil
		}
	}
	return exitOK, nil
}

func confirm(env *Env, yes bool, question string) (bool, error) {
	if yes {
		return true, nil
	}
	if !env.IsTTY {
		return false, errors.New("not a terminal, so nothing to confirm with: add --yes to send")
	}
	fmt.Fprintf(env.Stderr, "%s [y/N] ", question)
	ans, err := env.stdin.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes", nil
}

func cmdSend(ctx context.Context, env *Env, args []string) (int, error) {
	f, rest, err := parseFlags(env, "send", args)
	if err != nil {
		return exitError, err
	}
	if len(rest) > 0 {
		return exitError, fmt.Errorf("unexpected %q", rest[0])
	}
	l, err := load(env)
	if err != nil {
		return exitError, err
	}
	p, err := prepare(env, l, f)
	if err != nil {
		return exitError, err
	}
	printPlan(env, p)
	if p.Blocked() {
		return exitError, errors.New("every target is blocked; nothing sent")
	}
	ready := 0
	for _, d := range p.Drafts {
		if !d.Blocked() {
			ready++
		}
	}
	ok, err := confirm(env, f.yes, fmt.Sprintf("Send to %d target(s)?", ready))
	if err != nil {
		return exitError, err
	}
	if !ok {
		fmt.Fprintln(env.Stdout, "Not sent.")
		return exitError, nil
	}
	log := history.Open(l.dir)
	if err := log.Started(p); err != nil {
		return exitError, fmt.Errorf("history: %w", err)
	}
	return deliver(ctx, env, l, log, p.ID, p.Drafts), nil
}

func deliver(ctx context.Context, env *Env, l *loaded, log *history.Log, id string, drafts []platform.Draft) int {
	var histErr error
	res := send.Run(ctx, drafts, l.adapters, func(d platform.Draft, r platform.Result) {
		if err := log.Result(d, r); err != nil && histErr == nil {
			histErr = err
		}
		printResult(env, d, r)
	})
	if histErr != nil {
		fmt.Fprintln(env.Stderr, "announcer: couldn't write history:", histErr)
	}
	code := exitOK
	var retry []string
	for _, d := range drafts {
		switch res[d.Target].State {
		case platform.Sent:
		case platform.Failed, platform.Unknown:
			retry = append(retry, d.Target)
			code = exitPartial
		default:
			code = exitPartial
		}
	}
	fmt.Fprintf(env.Stdout, "\nSend %s.", id)
	if len(retry) > 0 {
		fmt.Fprintf(env.Stdout, " Not sent: %s. `announcer retry %s` tries again.", strings.Join(retry, ", "), id)
	}
	fmt.Fprintln(env.Stdout)
	return code
}

func printResult(env *Env, d platform.Draft, r platform.Result) {
	switch r.State {
	case platform.Sent:
		fmt.Fprintf(env.Stdout, "✓ %-20s %s\n", d.Target, r.URL)
		if r.Note != "" {
			fmt.Fprintf(env.Stdout, "  %-20s %s\n", "", r.Note)
		}
	case platform.Failed:
		line := r.Error
		if r.RetryAfter > 0 {
			line += fmt.Sprintf(" (wait %s before retrying)", r.RetryAfter.Round(time.Second))
		}
		fmt.Fprintf(env.Stdout, "✗ %-20s %s\n", d.Target, line)
	case platform.Unknown:
		fmt.Fprintf(env.Stdout, "? %-20s no answer (%s). It may have posted: check before retrying with --unknown\n", d.Target, r.Error)
	case platform.Skipped:
		fmt.Fprintf(env.Stdout, "- %-20s skipped: %s\n", d.Target, r.Error)
	}
}

func cmdHistory(env *Env, args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	n := fs.Int("n", 10, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := env.ConfigDir()
	if err != nil {
		return err
	}
	all, err := history.Open(dir).All()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Fprintln(env.Stdout, "Nothing sent yet.")
		return nil
	}
	for i, s := range all {
		if i >= *n {
			break
		}
		latest := s.Latest()
		var parts []string
		for _, d := range s.Plan.Drafts {
			st := "not sent"
			if r, ok := latest[d.Target]; ok {
				st = string(r.State)
			}
			parts = append(parts, d.Target+" "+st)
		}
		fmt.Fprintf(env.Stdout, "%s  %-8s  %s\n", s.Plan.ID, s.Plan.Template, strings.Join(parts, ", "))
	}
	return nil
}

func cmdRetry(ctx context.Context, env *Env, args []string) (int, error) {
	f, rest, err := parseFlags(env, "retry", args)
	if err != nil {
		return exitError, err
	}
	id := "last"
	switch len(rest) {
	case 0:
	case 1:
		id = rest[0]
	default:
		return exitError, errors.New("retry takes one send id (or last)")
	}
	l, err := load(env)
	if err != nil {
		return exitError, err
	}
	log := history.Open(l.dir)
	s, err := log.Get(id)
	if err != nil {
		return exitError, err
	}
	drafts := send.Retryable(s.Drafts(), s.Latest(), f.unknown)
	var gone []string
	var kept []platform.Draft
	for _, d := range drafts {
		if _, ok := l.adapters[d.Target]; !ok {
			gone = append(gone, d.Target)
			continue
		}
		kept = append(kept, d)
	}
	if len(gone) > 0 {
		fmt.Fprintf(env.Stderr, "announcer: no longer in config, not retried: %s\n", strings.Join(gone, ", "))
	}
	if len(kept) == 0 {
		msg := "Nothing to retry in " + s.Plan.ID + "."
		for _, r := range s.Latest() {
			if r.State == platform.Unknown && !f.unknown {
				msg += " Some results are unknown: check them, then retry with --unknown."
				break
			}
		}
		fmt.Fprintln(env.Stdout, msg)
		return exitOK, nil
	}
	names := make([]string, len(kept))
	for i, d := range kept {
		names[i] = d.Target
	}
	ok, err := confirm(env, f.yes, fmt.Sprintf("Send %s again to %s?", s.Plan.ID, strings.Join(names, ", ")))
	if err != nil {
		return exitError, err
	}
	if !ok {
		fmt.Fprintln(env.Stdout, "Not sent.")
		return exitError, nil
	}
	return deliver(ctx, env, l, log, s.Plan.ID, kept), nil
}
