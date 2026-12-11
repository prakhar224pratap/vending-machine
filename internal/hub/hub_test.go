package hub

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 20, 12, 0, 0, 0, IST)

func open(t *testing.T, path string) *Hub {
	t.Helper()
	h, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func TestAllowSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	h := open(t, path)
	for i := range 3 {
		if ok, _, err := h.Allow(ctx, "x", "v1", 3, time.Hour, t0.Add(time.Duration(i)*time.Minute)); err != nil || !ok {
			t.Fatalf("hit %d: ok=%v err=%v", i, ok, err)
		}
	}
	h.Close()

	h = open(t, path) // the site slept and woke up
	ok, wait, err := h.Allow(ctx, "x", "v1", 3, time.Hour, t0.Add(10*time.Minute))
	if err != nil || ok {
		t.Fatalf("4th hit after restart allowed: ok=%v err=%v", ok, err)
	}
	if wait != 50*time.Minute {
		t.Fatalf("wait = %s, want 50m (until the first hit leaves the window)", wait)
	}
	if ok, _, _ := h.Allow(ctx, "x", "v2", 3, time.Hour, t0.Add(10*time.Minute)); !ok {
		t.Fatal("another visitor was limited")
	}
	if ok, _, _ := h.Allow(ctx, "y", "v1", 3, time.Hour, t0.Add(10*time.Minute)); !ok {
		t.Fatal("another action was limited")
	}
	if ok, _, _ := h.Allow(ctx, "x", "v1", 3, time.Hour, t0.Add(61*time.Minute)); !ok {
		t.Fatal("still limited after the window passed")
	}
	if _, _, err := h.Allow(ctx, "x", "v1", 3, 48*time.Hour, t0); err == nil {
		t.Fatal("accepted a window longer than a day")
	}
}

func TestBootKinds(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")

	boot := func(at time.Time) *Hub {
		h := open(t, path)
		if err := h.Start(ctx, at); err != nil {
			t.Fatal(err)
		}
		return h
	}

	h := boot(t0)
	if h.boot.Kind != "first" {
		t.Fatalf("kind = %s, want first", h.boot.Kind)
	}
	// Last request at +5m, Alwaysdata stops the idle site at +35m, next visit at +3h.
	h.lastRequest.Store(t0.Add(5 * time.Minute).Unix())
	if err := h.Stop(ctx, t0.Add(35*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.Close()

	h = boot(t0.Add(3 * time.Hour))
	if b := h.boot; b.Kind != "nap" || *b.SleptS != int64((3*time.Hour-35*time.Minute).Seconds()) || *b.IdleBeforeS != 30*60 {
		t.Fatalf("after idle stop: %+v", b)
	}
	// A deploy kills it one minute after a request.
	h.lastRequest.Store(t0.Add(3*time.Hour + time.Minute).Unix())
	h.Stop(ctx, t0.Add(3*time.Hour+2*time.Minute))
	h.Close()

	h = boot(t0.Add(3*time.Hour + 3*time.Minute))
	if h.boot.Kind != "restart" {
		t.Fatalf("after deploy: %+v", h.boot)
	}
	h.Close() // crash: no Stop

	h = boot(t0.Add(4 * time.Hour))
	if h.boot.Kind != "unknown" {
		t.Fatalf("after crash: %+v", h.boot)
	}

	life, err := h.Life(ctx, t0.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range life.WakesByDay {
		total += n
	}
	if total != 3 || life.WakesByDay[29] != 3 { // first, nap, unknown; the restart is left out
		t.Fatalf("wakes = %v", life.WakesByDay)
	}
}
