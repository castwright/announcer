//go:build !nocastwright

package main

// Castwright plugin mode: announcer as the engine's plugin "announcer". It
// serves the dock and /healthz, follows the engine's live state and stream
// info, and answers announce.send and announce.retry. It never posts by
// itself: going live gets the dock ready, and a person taps it (or a Stream
// Deck key calls announce.send).

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/castwright"
	"github.com/castwright/announcer/internal/history"
	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/send"
)

const castwrightBuilt = true

//go:embed web/dock.html
var dockHTML []byte

// stateFile, beside config.toml, remembers which go-live was announced, so
// a second tap, a Stream Deck key or a restart can't post it twice.
const stateFile = "castwright.json"

type pluginState struct {
	AnnouncedSince int64  `json:"announced_since,omitempty"` // the go-live's since_unix
	SendID         string `json:"send_id,omitempty"`
}

type pluginHost struct {
	env  *Env
	ws   *webServer
	mode castwright.Mode

	mu        sync.Mutex
	connected bool
	stream    castwright.Stream
	engine    *castwright.Adapter
	readAt    time.Time // when the dock last had the engine's state read

	sending sync.WaitGroup // sends still going out
}

func cmdPlugin(ctx context.Context, env *Env, args []string) error {
	fs := flag.NewFlagSet("announcer --castwright", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	var f castwright.Flags
	fs.BoolVar(&f.On, "castwright", false, "run as a Castwright plugin")
	fs.StringVar(&f.API, "castwright-api", "", "the engine's address (default "+castwright.DefaultAPI+")")
	fs.StringVar(&f.TokenFile, "castwright-token-file", "", "the file holding the token the plugin manager made for announcer")
	addr := fs.String("addr", "127.0.0.1:0", "where to serve the dock (loopback only; default any free port)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("--castwright takes no command (got %q)", fs.Arg(0))
	}
	settings, err := castwright.Resolve(env.Getenv, f)
	if err != nil {
		return err
	}
	if settings.Mode == castwright.Off {
		return errors.New("--castwright: nothing to connect to")
	}
	if err := loopbackAddr(*addr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	base := "http://" + ln.Addr().String()

	h := &pluginHost{env: env, mode: settings.Mode}
	h.ws = newWebServer(env)
	h.ws.headerToken = true
	h.ws.extraVars = func() map[string]string { return h.snapshot().Vars() }
	h.ws.more = h.routes

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	say := func(s string) { fmt.Fprintln(env.Stderr, platform.Redact(s)) }
	adapter := castwright.Start(ctx, castwright.Options{
		Settings: settings,
		Version:  castwright.PluginVersion(version),
		BaseURL:  base,
		Host:     h,
		Log:      say,
		Shutdown: cancel,
	})
	h.mu.Lock()
	h.engine = adapter
	h.mu.Unlock()
	if _, err := load(env); err != nil {
		say("announcer: " + err.Error() + " (the dock says so until it's fixed)")
	}
	// A managed plugin's output goes to the engine's log: no token there.
	if settings.Mode == castwright.Managed {
		fmt.Fprintf(env.Stdout, "announcer: Castwright plugin (managed); dock at %s/dock\n", base)
	} else {
		fmt.Fprintf(env.Stdout, "announcer: Castwright plugin (attached); dock at %s/dock, full page at %s/?t=%s\n", base, base, h.ws.token)
	}
	err = serveUntil(ctx, ln, h.ws.routes())
	cancel()
	<-adapter.Done()
	// Let a send that's going out finish and reach history, within the
	// engine's 2 s grace.
	finished := make(chan struct{})
	go func() { h.sending.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(1500 * time.Millisecond):
		fmt.Fprintln(env.Stderr, "announcer: stopped with a send still going out; `announcer history` shows how far it got.")
	}
	return err
}

func (h *pluginHost) snapshot() castwright.Stream {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stream
}

// Connected is the adapter saying the engine came or went.
func (h *pluginHost) Connected(on bool) {
	h.mu.Lock()
	h.connected = on
	if !on {
		h.stream = castwright.Stream{}
	}
	h.mu.Unlock()
}

// Stream is the adapter's latest read of the engine. A new go-live is
// announced on stderr (the engine's plugin log); nothing is posted.
func (h *pluginHost) Stream(s castwright.Stream) {
	h.mu.Lock()
	was := h.stream
	h.stream = s
	h.mu.Unlock()
	if s.Live && s.Since != was.Since && s.Since != h.loadState().AnnouncedSince {
		fmt.Fprintln(h.env.Stderr, "announcer: live; the dock is ready to announce it.")
	}
}

func (h *pluginHost) statePath() (string, error) {
	dir, err := h.env.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, stateFile), nil
}

func (h *pluginHost) loadState() pluginState {
	var st pluginState
	if p, err := h.statePath(); err == nil {
		if b, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(b, &st)
		}
	}
	return st
}

func (h *pluginHost) saveState(st pluginState) error {
	p, err := h.statePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(st)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// suggest is the template for the engine's stream type: one named for the
// type's id or name (BENCH → bench), else the config's default ("").
func suggest(names []string, s castwright.Stream) string {
	for _, want := range []string{s.StreamType, s.StreamTypeName} {
		for _, n := range names {
			if want != "" && strings.EqualFold(n, want) {
				return n
			}
		}
	}
	return ""
}

// announceRequest is announce.send's params, and the dock's.
type announceRequest struct {
	Template string            `json:"template,omitempty"` // default: the stream type's, else the config's default
	Force    bool              `json:"force,omitempty"`    // send although this go-live was announced, or nothing's live
	Expect   map[string]string `json:"expect,omitempty"`   // the dock: the texts it showed
}

// announced is announce.send's answer.
type announced struct {
	ID       string   `json:"id"`
	Template string   `json:"template"`
	Targets  []string `json:"targets"`
	Skipped  []string `json:"skipped,omitempty"`
}

func errf(code int, format string, a ...any) *castwright.Error {
	return &castwright.Error{Code: code, Message: platform.Redact(fmt.Sprintf(format, a...))}
}

// announce builds the go-live post and starts it. With wait it returns once
// every target has answered; without, at once (an action has 5 s).
// reread asks the engine for its state again, if it was last read more
// than every ago. 0 means always.
func (h *pluginHost) reread(every time.Duration) {
	h.mu.Lock()
	e := h.engine
	stale := every == 0 || time.Since(h.readAt) >= every
	if stale {
		h.readAt = time.Now()
	}
	h.mu.Unlock()
	if e == nil || !stale {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	e.Refresh(ctx)
}

func (h *pluginHost) announce(req announceRequest, wait bool) (*announced, *castwright.Error) {
	h.reread(0)
	l, err := load(h.env)
	if err != nil {
		return nil, errf(503, "announcer can't send: %v", err)
	}
	h.mu.Lock()
	s, connected := h.stream, h.connected
	h.mu.Unlock()
	st := h.loadState()
	if connected && !s.NoState && !req.Force {
		if !s.Live {
			return nil, errf(409, "Castwright isn't live; nothing announced (force sends anyway)")
		}
		if s.Since != 0 && s.Since == st.AnnouncedSince {
			return nil, errf(409, "this go-live was already announced (send %s); force sends it again", st.SendID)
		}
	}
	tmpl := req.Template
	if tmpl == "" {
		tmpl = suggest(l.cfg.TemplateNames(), s)
	}
	p, err := send.Build(l.cfg, l.adapters, h.ws.withEngineVars(send.Request{Template: tmpl}), h.env.Now())
	if err != nil {
		return nil, errf(400, "%v", err)
	}
	if req.Expect != nil {
		var changed []string
		for _, d := range p.Drafts {
			if !d.Blocked() && req.Expect[d.Target] != d.Text {
				changed = append(changed, d.Target)
			}
		}
		if len(changed) > 0 {
			return nil, errf(409, "the text for %s changed since the dock showed it: look again", strings.Join(changed, ", "))
		}
	}
	out := &announced{ID: p.ID, Template: p.Template}
	var problems []string
	for _, d := range p.Drafts {
		if d.Blocked() {
			out.Skipped = append(out.Skipped, d.Target)
			for _, pr := range d.Problems {
				if pr.Level == "error" {
					problems = append(problems, d.Target+": "+pr.Message)
				}
			}
		} else {
			out.Targets = append(out.Targets, d.Target)
		}
	}
	if len(out.Targets) == 0 {
		return nil, errf(409, "every target is blocked; nothing sent (%s)", strings.Join(problems, "; "))
	}
	if !h.ws.sendMu.TryLock() {
		return nil, errf(409, "a send is already going out")
	}
	log := history.Open(l.dir)
	if err := log.Started(p); err != nil {
		h.ws.sendMu.Unlock()
		return nil, errf(500, "history: %v", err)
	}
	if s.Live {
		st = pluginState{AnnouncedSince: s.Since, SendID: p.ID}
	} else {
		st.SendID = p.ID
	}
	if err := h.saveState(st); err != nil {
		fmt.Fprintln(h.env.Stderr, "announcer: couldn't remember the announcement:", err)
	}
	h.deliver(l, log, p.Drafts, wait)
	return out, nil
}

// deliver sends drafts, holding sendMu (which the caller took) until done.
func (h *pluginHost) deliver(l *loaded, log *history.Log, drafts []platform.Draft, wait bool) {
	done := make(chan struct{})
	h.sending.Add(1)
	go func() {
		defer h.sending.Done()
		defer close(done)
		defer h.ws.sendMu.Unlock()
		send.Run(context.Background(), drafts, l.adapters, func(d platform.Draft, r platform.Result) {
			_ = log.Result(d, r)
			fmt.Fprintf(h.env.Stderr, "announcer: %s %s\n", d.Target, r.State)
		})
	}()
	if wait {
		<-done
	}
}

// retryRequest is announce.retry's params.
type retryRequest struct {
	ID      string `json:"id,omitempty"`      // default: the last announcement, else the newest send
	Unknown bool   `json:"unknown,omitempty"` // also targets whose result is unknown
}

func (h *pluginHost) retry(req retryRequest) (any, *castwright.Error) {
	l, err := load(h.env)
	if err != nil {
		return nil, errf(503, "announcer can't send: %v", err)
	}
	// Locked before reading history: a send still going out has results
	// still to come.
	if !h.ws.sendMu.TryLock() {
		return nil, errf(409, "a send is already going out")
	}
	locked := true
	defer func() {
		if locked {
			h.ws.sendMu.Unlock()
		}
	}()
	log := history.Open(l.dir)
	var s *history.Send
	if req.ID == "" {
		req.ID = h.loadState().SendID
	}
	if req.ID == "" {
		all, err := log.All()
		if err != nil {
			return nil, errf(500, "history: %v", err)
		}
		if len(all) == 0 {
			return nil, errf(404, "nothing has been sent yet")
		}
		s = all[0]
	} else if s, err = log.Get(req.ID); err != nil {
		return nil, errf(404, "%v", err)
	}
	var kept []platform.Draft
	for _, d := range send.Retryable(s.Drafts(), s.Latest(), req.Unknown) {
		if _, ok := l.adapters[d.Target]; ok {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		return nil, errf(409, "nothing to retry in %s (an unknown result needs checking first, then unknown: true)", s.Plan.ID)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Target < kept[j].Target })
	locked = false // deliver unlocks when it's done
	h.deliver(l, log, kept, false)
	targets := make([]string, len(kept))
	for i, d := range kept {
		targets[i] = d.Target
	}
	return map[string]any{"id": s.Plan.ID, "targets": targets}, nil
}

// Action runs announce.send or announce.retry for the engine.
func (h *pluginHost) Action(_ context.Context, action string, params json.RawMessage) (any, *castwright.Error) {
	dec := func(v any) *castwright.Error {
		if len(params) == 0 || string(params) == "null" {
			return nil
		}
		d := json.NewDecoder(strings.NewReader(string(params)))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			return errf(400, "params: %v", err)
		}
		return nil
	}
	switch action {
	case "announce.send":
		var req announceRequest
		if e := dec(&req); e != nil {
			return nil, e
		}
		req.Expect = nil
		return h.announce(req, false)
	case "announce.retry":
		var req retryRequest
		if e := dec(&req); e != nil {
			return nil, e
		}
		return h.retry(req)
	}
	return nil, errf(404, "no action %q", action)
}

func (h *pluginHost) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("GET /dock", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'")
		// The booth may show the dock in a frame; nothing else should.
		w.Header().Del("X-Frame-Options")
		_, _ = w.Write(dockHTML)
	})
	mux.HandleFunc("GET /api/dock/session", h.session)
	mux.HandleFunc("GET /api/dock/state", h.ws.api(h.dockState))
	mux.HandleFunc("POST /api/dock/announce", h.ws.api(h.dockAnnounce))
}

// sameOrigin allows a request with no Origin, or this server's own.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Scheme == "http" && u.Host == r.Host
}

// session hands this server's own pages the token. A page on another site
// sends its Origin and is refused; it couldn't read the answer anyway.
func (h *pluginHost) session(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": h.ws.token})
}

func (h *pluginHost) dockState(_ *http.Request, l *loaded) (any, int, error) {
	h.reread(2 * time.Second)
	h.mu.Lock()
	s, connected := h.stream, h.connected
	h.mu.Unlock()
	st := h.loadState()
	out := map[string]any{
		"version":   version,
		"mode":      h.mode.String(),
		"connected": connected,
		"stream":    s,
		"announced": st,
		"ready":     connected && s.Live && s.Since != st.AnnouncedSince,
		"done":      connected && s.Live && s.Since != 0 && s.Since == st.AnnouncedSince,
		"templates": l.cfg.TemplateNames(),
		"template":  suggest(l.cfg.TemplateNames(), s),
	}
	if st.SendID != "" {
		if sent, err := history.Open(l.dir).Get(st.SendID); err == nil {
			out["last"] = item(sent)
		}
	}
	return out, 0, nil
}

func (h *pluginHost) dockAnnounce(r *http.Request, l *loaded) (any, int, error) {
	var req announceRequest
	if err := decode(r, &req); err != nil {
		return nil, 0, err
	}
	if req.Expect == nil {
		return nil, http.StatusConflict, errors.New("preview first")
	}
	a, e := h.announce(req, true)
	if e != nil {
		return nil, e.Code, errors.New(e.Message)
	}
	s, err := history.Open(l.dir).Get(a.ID)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return item(s), 0, nil
}
