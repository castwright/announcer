package castwright

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/castwright/announcer/internal/ws"
)

// Error is an error answer: an action's, or the engine's to a call.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("%d: %s", e.Code, e.Message) }

// Host is announcer, as the adapter drives it.
type Host interface {
	// Connected says whether the engine is there.
	Connected(on bool)
	// Stream is the engine's latest live state and stream info.
	Stream(s Stream)
	// Action runs one of the actions announcer offers. It has to answer
	// within the engine's 5 s, so slow work goes on in the background.
	Action(ctx context.Context, action string, params json.RawMessage) (any, *Error)
}

// Actions are the manifest's actions.
var Actions = []string{"announce.send", "announce.retry"}

// Options are what the adapter needs.
type Options struct {
	Settings
	Version string // PluginVersion(main's version)
	BaseURL string // where the dock and /healthz are served
	Host    Host

	Log      func(string) // stderr: the engine's plugin log. Never given a token.
	Shutdown func()       // managed: stop announcer

	// Test seams. Zero values are the real ones.
	Backoff func(attempt int) time.Duration
	GiveUp  time.Duration
}

const (
	helloTimeout  = 10 * time.Second
	dialTimeout   = 10 * time.Second
	callTimeout   = 20 * time.Second // stream-info.get asks the platforms
	stableAfter   = 30 * time.Second
	defaultGiveUp = 15 * time.Second
	maxBackoff    = 30 * time.Second
	quietBackoff  = 60 * time.Second
)

// Adapter is a running connection to the engine.
type Adapter struct {
	opts Options
	done chan struct{}

	// reduced: the last hello was refused for offering what the grant
	// doesn't cover, so the next offers nothing (the plugin docs say to
	// grant all three scopes).
	reduced atomic.Bool

	mu      sync.Mutex
	conn    *ws.Conn
	granted map[string]bool
	pending map[int64]chan frame
	nextID  int64
}

// Start connects in the background and keeps reconnecting until ctx ends.
func Start(ctx context.Context, opts Options) *Adapter {
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	if opts.Shutdown == nil {
		opts.Shutdown = func() {}
	}
	if opts.Backoff == nil {
		opts.Backoff = backoff
	}
	if opts.GiveUp <= 0 {
		opts.GiveUp = defaultGiveUp
	}
	a := &Adapter{opts: opts, done: make(chan struct{})}
	go a.run(ctx)
	return a
}

// Done is closed once the adapter has stopped.
func (a *Adapter) Done() <-chan struct{} { return a.done }

func backoff(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 5), maxBackoff)
}

type shutdownError struct{ reason string }

func (e *shutdownError) Error() string {
	return "Castwright asked announcer to stop (" + e.reason + ")"
}

type helloError struct {
	Code    int
	Message string
}

func (e *helloError) Error() string {
	return fmt.Sprintf("Castwright refused the plugin (%d): %s", e.Code, e.Message)
}

func (a *Adapter) run(ctx context.Context) {
	defer close(a.done)
	attempt := 0
	lostSince := time.Now()
	lastProblem := ""
	quiet := false
	for ctx.Err() == nil {
		started := time.Now()
		connected, err := a.session(ctx)
		if ctx.Err() != nil {
			return
		}
		var sd *shutdownError
		var he *helloError
		switch {
		case errors.As(err, &sd):
			a.opts.Log(sd.Error() + ".")
			if a.opts.Mode == Managed {
				a.opts.Shutdown()
				return
			}
			quiet = sd.reason == "disabled" || sd.reason == "revoked"
			lastProblem = ""
		case errors.As(err, &he) && he.Code == http.StatusConflict && !a.reduced.Load() &&
			(strings.Contains(he.Message, "grant") || strings.Contains(he.Message, "without")):
			a.reduced.Store(true)
			a.opts.Log(he.Error() + ". Trying again without the dock and actions: grant announcer state:read, actions:provide and docks:provide in the plugin manager.")
			lastProblem = he.Error()
		case err != nil:
			if msg := err.Error(); msg != lastProblem {
				lastProblem = msg
				a.opts.Log("Castwright: " + msg)
			}
		}
		if connected {
			lostSince = time.Now()
			if time.Since(started) > stableAfter {
				attempt = 0
			}
		}
		if a.opts.Mode == Managed && time.Since(lostSince) > a.opts.GiveUp {
			a.opts.Log("Castwright: the engine is gone; stopping.")
			a.opts.Shutdown()
			return
		}
		wait := a.opts.Backoff(attempt)
		if quiet {
			wait = max(wait, quietBackoff)
		}
		attempt++
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// frame is anything the engine sends.
type frame struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
	Event  string          `json:"event"`
	Data   json.RawMessage `json:"data"`
}

func (a *Adapter) session(ctx context.Context) (connected bool, err error) {
	token, err := readToken(a.opts.TokenFile)
	if err != nil {
		return false, err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	conn, err := ws.Dial(dctx, wsURL(a.opts.API), &ws.Options{Header: h})
	cancel()
	if err != nil {
		return false, fmt.Errorf("can't reach Castwright at %s: %w", a.opts.API, err)
	}
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	defer conn.Close(ws.CloseNormal, "")
	go func() {
		<-sctx.Done()
		conn.Close(ws.CloseGoingAway, "")
	}()

	if err := a.hello(sctx, conn); err != nil {
		return false, err
	}
	a.mu.Lock()
	a.conn, a.pending = conn, map[int64]chan frame{}
	a.mu.Unlock()
	a.opts.Host.Connected(true)
	defer func() {
		a.mu.Lock()
		a.conn = nil
		for _, ch := range a.pending {
			close(ch)
		}
		a.pending = nil
		a.mu.Unlock()
		a.opts.Host.Connected(false)
	}()
	a.opts.Log(fmt.Sprintf("Castwright: connected to %s as a plugin (%s).", a.opts.API, a.opts.Mode))

	// Reads of the engine's state run beside the read loop (their answers
	// come through it), one at a time, coalesced.
	refresh := make(chan struct{}, 1)
	poke := func() {
		select {
		case refresh <- struct{}{}:
		default:
		}
	}
	go func() {
		for {
			select {
			case <-sctx.Done():
				return
			case <-refresh:
				a.refresh(sctx)
			}
		}
	}()
	poke()
	return true, a.read(sctx, conn, poke)
}

type helloParams struct {
	ID       string        `json:"id"`
	Version  string        `json:"version"`
	API      string        `json:"api"`
	BaseURL  string        `json:"base_url,omitempty"`
	Provides helloProvides `json:"provides"`
}

type helloProvides struct {
	Docks   []string `json:"docks,omitempty"`
	Actions []string `json:"actions,omitempty"`
}

func (a *Adapter) hello(ctx context.Context, conn *ws.Conn) error {
	p := helloParams{ID: ID, Version: a.opts.Version, API: API, BaseURL: a.opts.BaseURL}
	if !a.reduced.Load() {
		p.Provides = helloProvides{Docks: []string{"dock"}, Actions: Actions}
	}
	if err := write(ctx, conn, map[string]any{"id": 1, "method": "plugin.hello", "params": p}); err != nil {
		return err
	}
	hctx, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	for {
		raw, err := conn.Read(hctx)
		if err != nil {
			return fmt.Errorf("no answer to plugin.hello: %w", err)
		}
		var f frame
		if json.Unmarshal(raw, &f) != nil || f.ID == nil || *f.ID != 1 {
			continue
		}
		if f.Error != nil {
			return &helloError{f.Error.Code, f.Error.Message}
		}
		var res struct {
			Granted []string `json:"granted"`
		}
		if err := json.Unmarshal(f.Result, &res); err != nil {
			return fmt.Errorf("plugin.hello's answer: %w", err)
		}
		g := map[string]bool{}
		for _, s := range res.Granted {
			g[s] = true
		}
		a.mu.Lock()
		a.granted, a.nextID = g, 1
		a.mu.Unlock()
		if !a.reduced.Load() {
			return nil
		}
		// Offered nothing this time; next time, offer what it now holds.
		if g["actions:provide"] && g["docks:provide"] {
			a.reduced.Store(false)
		}
		return nil
	}
}

func write(ctx context.Context, conn *ws.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.WriteText(ctx, b)
}

// Granted says whether the connection holds scope.
func (a *Adapter) Granted(scope string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.granted[scope]
}

// call makes a call and waits for its answer.
func (a *Adapter) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	a.mu.Lock()
	conn := a.conn
	if conn == nil {
		a.mu.Unlock()
		return nil, errors.New("not connected")
	}
	a.nextID++
	id := a.nextID
	ch := make(chan frame, 1)
	a.pending[id] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.pending != nil {
			delete(a.pending, id)
		}
		a.mu.Unlock()
	}()
	if params == nil {
		params = map[string]any{}
	}
	if err := write(ctx, conn, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	select {
	case <-cctx.Done():
		return nil, fmt.Errorf("%s: no answer", method)
	case f, ok := <-ch:
		if !ok {
			return nil, errors.New("disconnected")
		}
		if f.Error != nil {
			return nil, f.Error
		}
		return f.Result, nil
	}
}

// notify sends a call whose answer nobody waits for.
func (a *Adapter) notify(ctx context.Context, method string, params any) {
	a.mu.Lock()
	conn := a.conn
	a.nextID++
	id := a.nextID
	a.mu.Unlock()
	if conn != nil {
		_ = write(ctx, conn, map[string]any{"id": id, "method": method, "params": params})
	}
}

func (a *Adapter) read(ctx context.Context, conn *ws.Conn, poke func()) error {
	for {
		raw, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var f frame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		switch {
		case f.ID != nil:
			a.mu.Lock()
			ch := a.pending[*f.ID]
			a.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		case f.Event == "plugin.shutdown":
			var d struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(f.Data, &d)
			if d.Reason == "" {
				d.Reason = "no reason given"
			}
			return &shutdownError{d.Reason}
		case f.Event == "live" || f.Event == "stream-info" || f.Event == "stream-type":
			poke()
		case f.Event == "plugin.action":
			go a.action(ctx, f.Data)
		}
		// Anything else is from a later v1, or not for announcer.
	}
}

// Refresh reads the engine's state now and hands it to the host before it
// returns. A send calls it first, so it never goes out on a stream type or
// title the engine has since changed: not every change comes as an event
// (stream-type doesn't reach a plugin's token). It does nothing while
// disconnected.
func (a *Adapter) Refresh(ctx context.Context) {
	a.mu.Lock()
	connected := a.conn != nil
	a.mu.Unlock()
	if connected {
		a.refresh(ctx)
	}
}

// refresh reads the live state, the stream type and the stream info, and
// hands them to the host. Without state:read there's nothing to read.
func (a *Adapter) refresh(ctx context.Context) {
	if !a.Granted("state:read") {
		a.opts.Host.Stream(Stream{NoState: true})
		return
	}
	var s Stream
	if raw, err := a.call(ctx, "live.get", nil); err == nil {
		s.applyLive(raw)
	}
	if raw, err := a.call(ctx, "stream-type.get", nil); err == nil {
		s.applyType(raw)
	}
	if raw, err := a.call(ctx, "stream-info.get", nil); err == nil {
		s.applyInfo(raw)
	} else {
		s.InfoError = err.Error()
	}
	if ctx.Err() == nil {
		a.opts.Host.Stream(s)
	}
}

type actionCall struct {
	CallID string          `json:"call_id"`
	Action string          `json:"action"`
	Params json.RawMessage `json:"params"`
}

func (a *Adapter) action(ctx context.Context, data json.RawMessage) {
	var c actionCall
	if json.Unmarshal(data, &c) != nil || c.CallID == "" {
		return
	}
	res := map[string]any{"call_id": c.CallID}
	result, failed := a.runSafely(ctx, c)
	if failed != nil {
		res["error"] = failed
	} else {
		if result == nil {
			result = map[string]any{}
		}
		res["result"] = result
	}
	a.notify(ctx, "plugin.action.result", res)
}

func (a *Adapter) runSafely(ctx context.Context, c actionCall) (result any, failed *Error) {
	defer func() {
		if v := recover(); v != nil {
			a.opts.Log(fmt.Sprintf("castwright: %s panicked: %v", c.Action, v))
			result, failed = nil, &Error{Code: 500, Message: "announcer failed to run " + c.Action}
		}
	}()
	actx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return a.opts.Host.Action(actx, c.Action, c.Params)
}
