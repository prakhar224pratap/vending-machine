package game

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"vending/internal/hub"
)

// lap drives the whole track at a steady speed, sampling ten times a second, the way the
// game records a ghost.
func lap(track, car string, lapMs int) Lap {
	length := float64(Tracks[track])
	n := lapMs * SampleHz / 1000
	ghost := make([]Sample, n)
	for i := range ghost {
		ghost[i] = Sample{float64(int(length * float64(i) / float64(n-1) * 0.9999)), 0.2, 0}
	}
	return Lap{Track: track, Car: car, Initials: "prk", LapMs: lapMs, Ghost: ghost}
}

func TestCheck(t *testing.T) {
	good := lap("sunset-coast", "gt", 52000)
	if err := good.Check(); err != nil || good.Initials != "PRK" {
		t.Fatalf("a steady lap: %v (%s)", err, good.Initials)
	}
	bad := map[string]func(*Lap){
		"unknown track":             func(l *Lap) { l.Track = "monaco" },
		"unknown car":               func(l *Lap) { l.Car = "rocket" },
		"four letters":              func(l *Lap) { l.Initials = "ABCD" },
		"digits":                    func(l *Lap) { l.Initials = "AB1" },
		"blocked":                   func(l *Lap) { l.Initials = "kkk" },
		"faster than the car":       func(l *Lap) { l.LapMs = 30000 },
		"samples do not match time": func(l *Lap) { l.LapMs = 60000 },
		"goes backwards":            func(l *Lap) { l.Ghost[200][0] = l.Ghost[199][0] - 10 },
		"teleports":                 func(l *Lap) { l.Ghost[200][0] += 5000 },
		"off the track":             func(l *Lap) { l.Ghost[10][1] = 4 },
		"stops short":               func(l *Lap) { l.Ghost = l.Ghost[:len(l.Ghost)-60]; l.LapMs -= 6000 },
		"odd steering":              func(l *Lap) { l.Ghost[5][2] = 0.5 },
		"speeds up too fast": func(l *Lap) {
			for i := 200; i <= 300; i++ {
				l.Ghost[i][0] += 400 // still under top speed, but 400 units faster in a tenth
			}
		},
	}
	for name, spoil := range bad {
		l := lap("sunset-coast", "gt", 52000)
		spoil(&l)
		if err := l.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// a slow car cannot post a time only a fast one could
	if l := lap("sunset-coast", "hatch", 45000); !errors.Is(l.Check(), ErrReplay) {
		t.Fatal("a hatchback lap faster than a hatchback can go was accepted")
	}
}

func TestKeepsTheFastestFifty(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "game.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, now := context.Background(), time.Unix(1_800_000_000, 0)
	for i := 0; i < Keep; i++ {
		l := lap("sunset-coast", "aero", 60000+i*100)
		if _, rank, err := s.Add(ctx, l, now); err != nil || rank != i+1 {
			t.Fatalf("lap %d: rank %d, %v", i, rank, err)
		}
	}
	slow := lap("sunset-coast", "aero", 90000)
	if id, rank, _ := s.Add(ctx, slow, now); id != 0 || rank != 0 {
		t.Fatalf("a 51st, slowest lap is not kept: id %d rank %d", id, rank)
	}
	fast := lap("sunset-coast", "aero", 59000)
	fast.Initials = "ACE"
	id, rank, _ := s.Add(ctx, fast, now)
	if rank != 1 {
		t.Fatalf("a new record: rank %d", rank)
	}
	board, total, _ := s.Board(ctx, "sunset-coast", BoardSize)
	if total != Keep || len(board) != BoardSize || board[0].Initials != "ACE" || board[0].ID != id {
		t.Fatalf("board: %d kept, %+v", total, board[:2])
	}
	if other, total, _ := s.Board(ctx, "neon-coast", BoardSize); len(other) != 0 || total != 0 {
		t.Fatal("tracks are kept apart")
	}
	e, ghost, track, err := s.Ghost(ctx, id)
	var samples []Sample
	json.Unmarshal(ghost, &samples)
	if err != nil || e.LapMs != 59000 || track != "sunset-coast" || len(samples) != 590 {
		t.Fatalf("ghost: %+v %d samples %v", e, len(samples), err)
	}
	if _, _, _, err := s.Ghost(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing ghost")
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Backup(ctx, dst); err != nil {
		t.Fatal(err)
	}
}

func TestRoutes(t *testing.T) {
	dir := t.TempDir()
	h, _ := hub.Open(filepath.Join(dir, "hub.db"))
	defer h.Close()
	s, _ := Open(filepath.Join(dir, "game.db"))
	defer s.Close()
	mux := http.NewServeMux()
	NewServer(Config{Store: s, Hub: h, Secret: []byte("test-secret-test-secret-test-secret"), TrustProxy: true}).Register(mux, "/game")
	do := func(method, path string, body any) (int, map[string]any) {
		var b bytes.Buffer
		if body != nil {
			json.NewEncoder(&b).Encode(body)
		}
		req := httptest.NewRequest(method, path, &b)
		req.Header.Set("X-Real-IP", "1.2.3.4")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	if code, out := do("POST", "/game/laps", lap("sunset-coast", "rally", 55000)); code != 201 || out["rank"] != float64(1) {
		t.Fatalf("post: %d %v", code, out)
	}
	if code, _ := do("POST", "/game/laps", lap("sunset-coast", "rally", 20000)); code != 422 {
		t.Fatalf("an impossible lap: %d", code)
	}
	code, out := do("GET", "/game/board?track=sunset-coast", nil)
	laps := out["laps"].([]any)
	if code != 200 || len(laps) != 1 || laps[0].(map[string]any)["initials"] != "PRK" {
		t.Fatalf("board: %d %v", code, out)
	}
	id := int(laps[0].(map[string]any)["id"].(float64))
	do("POST", "/game/laps", lap("sunset-coast", "gt", 56000))
	do("POST", "/game/laps", lap("sunset-coast", "gt", 57000))
	_, out = do("GET", "/game/board?track=sunset-coast", nil)
	fastest := out["fastest"].(map[string]any)
	if gt := fastest["gt"].(map[string]any); len(fastest) != 2 || gt["lap_ms"] != float64(56000) || gt["rank"] != float64(2) {
		t.Fatalf("fastest per car: %v", fastest)
	}
	if code, out := do("GET", "/game/ghost/"+strconv.Itoa(id), nil); code != 200 || len(out["ghost"].([]any)) != 550 {
		t.Fatalf("ghost: %d", code)
	}
	if code, _ := do("GET", "/game/board?track=nowhere", nil); code != 400 {
		t.Fatalf("unknown track: %d", code)
	}
	for i := 1; i < lapsPerHour; i++ {
		do("POST", "/game/laps", lap("neon-coast", "aero", 50000+i*10))
	}
	if code, _ := do("POST", "/game/laps", lap("neon-coast", "aero", 49000)); code != 429 {
		t.Fatalf("the hourly limit: %d", code)
	}
}
