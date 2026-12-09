package history

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/platform"
	"github.com/castwright/announcer/internal/send"
)

func TestHistory(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	if all, err := l.All(); err != nil || len(all) != 0 {
		t.Fatalf("empty history: %v %v", all, err)
	}
	t0 := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	p1 := &send.Plan{ID: "one", At: t0, Template: "bench", Drafts: []platform.Draft{
		{SendID: "one", Target: "a", Text: "hi", Attempt: 1},
		{SendID: "one", Target: "b", Text: "hi", Attempt: 1},
	}}
	p2 := &send.Plan{ID: "two", At: t0.Add(time.Hour), Drafts: []platform.Draft{{SendID: "two", Target: "a", Attempt: 1}}}
	must(t, l.Started(p1))
	must(t, l.Result(p1.Drafts[0], platform.Result{State: platform.Failed, Error: "HTTP 500"}))
	must(t, l.Result(p1.Drafts[1], platform.Result{State: platform.Sent, URL: "https://bsky.app/x"}))
	retry := p1.Drafts[0]
	retry.Attempt = 2
	must(t, l.Result(retry, platform.Result{State: platform.Sent}))
	must(t, l.Started(p2))

	// a torn last line (crash mid-write) is skipped
	f, _ := os.OpenFile(filepath.Join(dir, FileName), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"result","id":"two"`)
	f.Close()

	all, err := l.All()
	must(t, err)
	if len(all) != 2 || all[0].Plan.ID != "two" {
		t.Fatalf("want newest first, got %d sends", len(all))
	}
	s, err := l.Get("one")
	must(t, err)
	latest := s.Latest()
	if latest["a"].State != platform.Sent || latest["b"].URL != "https://bsky.app/x" {
		t.Errorf("latest = %+v", latest)
	}
	if ds := s.Drafts(); ds[0].Attempt != 2 || ds[1].Attempt != 1 {
		t.Errorf("drafts carry latest attempt: %+v", ds)
	}
	if last, _ := l.Get("last"); last.Plan.ID != "two" {
		t.Errorf("last = %s", last.Plan.ID)
	}
	if _, err := l.Get("nope"); !errors.Is(err, ErrNoSuchSend) {
		t.Errorf("Get(nope) = %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, FileName)); fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("history is readable by others: %v", fi.Mode())
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
