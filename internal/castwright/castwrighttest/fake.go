// Package castwrighttest is a fake Castwright engine for announcer's tests:
// the plugin side of the plugin API v1's /ws, on loopback, on wstest's
// WebSocket server. Only tests import it.
//
// Castwright's own conformance fake (castwright-plugin-fake, #240) runs in
// CI against the real binary; this one lets every test run without it.
package castwrighttest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/castwright/announcer/internal/ws/wstest"
)

// Call is a call the plugin made.
type Call struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// HelloError refuses plugin.hello.
type HelloError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Engine is a running fake.
type Engine struct {
	URL   string // the base URL, as CASTWRIGHT_API
	Token string // the token it accepts

	srv *httptest.Server

	mu        sync.Mutex
	granted   []string
	providing []string
	refuse    *HelloError
	conns     []*Conn
	calls     []Call
	callsCh   chan Call
	connected chan *Conn
	auth      []string // Authorization headers seen
	answers   map[string]any
}

// Answer makes the fake answer method with result (an *HelloError answers
// with that error). Methods without one get {"accepted": true}.
func (e *Engine) Answer(method string, result any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.answers == nil {
		e.answers = map[string]any{}
	}
	e.answers[method] = result
}

// New starts a fake that accepts token and answers hello with granted and
// providing.
func New(token string, granted, providing []string) *Engine {
	e := &Engine{Token: token, granted: granted, providing: providing,
		callsCh: make(chan Call, 1024), connected: make(chan *Conn, 16)}
	e.srv = httptest.NewServer(http.HandlerFunc(e.serve))
	e.URL = e.srv.URL
	return e
}

// Close stops the fake and drops every connection.
func (e *Engine) Close() {
	e.mu.Lock()
	conns := append([]*Conn(nil), e.conns...)
	e.mu.Unlock()
	for _, c := range conns {
		c.Drop()
	}
	e.srv.CloseClientConnections()
	e.srv.Close()
}

// Refuse makes the next hellos fail with err (nil accepts again).
func (e *Engine) Refuse(err *HelloError) {
	e.mu.Lock()
	e.refuse = err
	e.mu.Unlock()
}

// SetProviding changes the slots later hellos are given.
func (e *Engine) SetProviding(slots []string) {
	e.mu.Lock()
	e.providing = slots
	e.mu.Unlock()
}

// Auth is every Authorization header a connection sent.
func (e *Engine) Auth() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.auth...)
}

// Calls is every call so far.
func (e *Engine) Calls() []Call {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Call(nil), e.calls...)
}

// NextCall waits for the next call of method (any method for "").
func (e *Engine) NextCall(method string, timeout time.Duration) (Call, bool) {
	deadline := time.After(timeout)
	for {
		select {
		case c := <-e.callsCh:
			if method == "" || c.Method == method {
				return c, true
			}
		case <-deadline:
			return Call{}, false
		}
	}
}

// WaitConnected waits for the next connection whose hello was accepted.
func (e *Engine) WaitConnected(timeout time.Duration) (*Conn, bool) {
	select {
	case c := <-e.connected:
		return c, true
	case <-time.After(timeout):
		return nil, false
	}
}

// Conn is one plugin connection.
type Conn struct {
	ws *wstest.Conn
}

// Event sends an event frame.
func (c *Conn) Event(name string, data any) error {
	return c.writeJSON(map[string]any{"event": name, "data": data})
}

// Drop closes the connection without a close frame, as a crash does.
func (c *Conn) Drop() { c.ws.Close() }

func (c *Conn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.ws.WriteText(string(b))
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ws" {
		http.NotFound(w, r)
		return
	}
	auth := r.Header.Get("Authorization")
	e.mu.Lock()
	e.auth = append(e.auth, auth)
	e.mu.Unlock()
	if auth != "Bearer "+e.Token {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	wc, err := wstest.Upgrade(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c := &Conn{ws: wc}
	e.mu.Lock()
	e.conns = append(e.conns, c)
	e.mu.Unlock()
	go e.read(c)
}

func (e *Engine) read(c *Conn) {
	defer c.ws.Close()
	helloed := false
	for {
		f, err := c.ws.ReadFrame(time.Hour)
		if err != nil {
			return
		}
		payload := f.Payload
		switch f.Op {
		case wstest.OpClose:
			c.ws.WriteFrame(true, wstest.OpClose, payload)
			return
		case wstest.OpPing:
			c.ws.WriteFrame(true, wstest.OpPong, payload)
			continue
		case wstest.OpText:
		default:
			continue
		}
		var call Call
		if json.Unmarshal(payload, &call) != nil {
			continue
		}
		e.mu.Lock()
		e.calls = append(e.calls, call)
		refuse, granted, providing := e.refuse, e.granted, e.providing
		answer, answered := e.answers[call.Method]
		e.mu.Unlock()
		select {
		case e.callsCh <- call:
		default:
		}
		switch {
		case call.Method == "plugin.hello" && !helloed:
			if refuse == nil {
				refuse = offersUngranted(call.Params, granted)
			}
			if refuse != nil {
				c.writeJSON(map[string]any{"id": call.ID, "error": refuse})
				return
			}
			helloed = true
			c.writeJSON(map[string]any{"id": call.ID, "result": map[string]any{
				"api": "1", "api_versions": []string{"1"}, "engine": map[string]string{"version": "0.0.0-fake"},
				"granted": granted, "providing": providing,
			}})
			e.connected <- c
		case !helloed:
			c.writeJSON(map[string]any{"id": call.ID, "error": HelloError{403, "plugin.hello first"}})
		case call.Method == "plugin.action.result":
			// no answer
		case answered:
			if he, ok := answer.(*HelloError); ok {
				c.writeJSON(map[string]any{"id": call.ID, "error": he})
			} else {
				c.writeJSON(map[string]any{"id": call.ID, "result": answer})
			}
		default:
			c.writeJSON(map[string]any{"id": call.ID, "result": map[string]any{"accepted": true}})
		}
	}
}

// offersUngranted is the engine's 409 for a hello offering something its
// grant doesn't cover (plugin API §4).
func offersUngranted(params json.RawMessage, granted []string) *HelloError {
	var p struct {
		Provides map[string][]string `json:"provides"`
	}
	json.Unmarshal(params, &p)
	has := map[string]bool{}
	for _, g := range granted {
		has[g] = true
	}
	for kind, scope := range map[string]string{"sources": "sources:provide", "docks": "docks:provide", "actions": "actions:provide"} {
		if len(p.Provides[kind]) > 0 && !has[scope] {
			return &HelloError{409, "provides " + kind + " without " + scope}
		}
	}
	return nil
}
