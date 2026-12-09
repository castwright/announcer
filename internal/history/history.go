// Package history keeps every send in history.jsonl beside config.toml: the
// drafts that went out and every attempt's result. It's what `announcer
// retry` works from after a restart. It never holds a secret: drafts are the
// public text, and results hold post URLs and redacted errors.
package history

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/send"
)

// FileName is the history file's name inside the config dir.
const FileName = "history.jsonl"

// Log is one history file.
type Log struct {
	mu   sync.Mutex
	path string
}

// Open returns the history in dir. The file is created on first write.
func Open(dir string) *Log {
	return &Log{path: filepath.Join(dir, FileName)}
}

type line struct {
	Type    string           `json:"type"` // "send" or "result"
	Plan    *send.Plan       `json:"plan,omitempty"`
	ID      string           `json:"id,omitempty"`
	Target  string           `json:"target,omitempty"`
	Attempt int              `json:"attempt,omitempty"`
	Result  *platform.Result `json:"result,omitempty"`
}

// Started records a plan about to go out.
func (l *Log) Started(p *send.Plan) error {
	return l.append(line{Type: "send", Plan: p})
}

// Result records one attempt's result.
func (l *Log) Result(d platform.Draft, r platform.Result) error {
	return l.append(line{Type: "result", ID: d.SendID, Target: d.Target, Attempt: d.Attempt, Result: &r})
}

func (l *Log) append(v line) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Attempt is one try at one target.
type Attempt struct {
	N      int             `json:"attempt"`
	Result platform.Result `json:"result"`
}

// Send is one send, folded from its lines.
type Send struct {
	Plan     send.Plan            `json:"plan"`
	Attempts map[string][]Attempt `json:"attempts"`
}

// Latest is each target's most recent result.
func (s *Send) Latest() map[string]platform.Result {
	out := map[string]platform.Result{}
	for t, as := range s.Attempts {
		if len(as) > 0 {
			out[t] = as[len(as)-1].Result
		}
	}
	return out
}

// Drafts are the plan's drafts, each with its latest attempt number.
func (s *Send) Drafts() []platform.Draft {
	out := make([]platform.Draft, len(s.Plan.Drafts))
	for i, d := range s.Plan.Drafts {
		if as := s.Attempts[d.Target]; len(as) > 0 {
			d.Attempt = as[len(as)-1].N
		}
		out[i] = d
	}
	return out
}

// ErrNoSuchSend is Get's answer for an id that isn't in history.
var ErrNoSuchSend = errors.New("no such send in history")

// All reads every send, newest first. A line that doesn't parse (a crash
// mid-write) is skipped.
func (l *Log) All() ([]*Send, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	byID := map[string]*Send{}
	var order []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var v line
		if json.Unmarshal(sc.Bytes(), &v) != nil {
			continue
		}
		switch {
		case v.Type == "send" && v.Plan != nil:
			if _, dup := byID[v.Plan.ID]; !dup {
				order = append(order, v.Plan.ID)
			}
			byID[v.Plan.ID] = &Send{Plan: *v.Plan, Attempts: map[string][]Attempt{}}
		case v.Type == "result" && v.Result != nil:
			if s, ok := byID[v.ID]; ok {
				s.Attempts[v.Target] = append(s.Attempts[v.Target], Attempt{N: v.Attempt, Result: *v.Result})
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	out := make([]*Send, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Plan.At.After(out[j].Plan.At) })
	return out, nil
}

// Get finds one send by id. "last" is the newest.
func (l *Log) Get(id string) (*Send, error) {
	all, err := l.All()
	if err != nil {
		return nil, err
	}
	for _, s := range all {
		if id == "last" || s.Plan.ID == id {
			return s, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNoSuchSend, id)
}
