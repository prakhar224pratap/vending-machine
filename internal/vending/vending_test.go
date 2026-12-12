package vending

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vending/internal/hub"
)

const adminSecret = "test-admin-secret-0123456789"

var t0 = time.Date(2026, 12, 20, 12, 0, 0, 0, IST)

type harness struct {
	t     *testing.T
	store *Store
	srv   *Server
	mux   *http.ServeMux
	now   time.Time
}

func newHarness(t *testing.T, tweak ...func(*Config)) *harness {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	limits, err := hub.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { limits.Close() })
	h := &harness{t: t, store: store, now: t0}
	cfg := DefaultConfig()
	cfg.Limits = limits
	cfg.Secret = []byte("test-secret-test-secret-test-secret")
	cfg.AdminSecret = adminSecret
	cfg.Now = func() time.Time { return h.now }
	for _, f := range tweak {
		f(&cfg)
	}
	h.srv = NewServer(store, cfg)
	h.mux = http.NewServeMux()
	h.srv.Register(h.mux, "/vending")
	return h
}

func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

func (h *harness) seed(entries ...SeedEntry) {
	h.t.Helper()
	if _, err := h.store.Seed(context.Background(), entries, h.now); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) do(method, path, ip string, body any, header ...string) (int, map[string]any) {
	h.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Real-IP", ip)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	out := map[string]any{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// token fetches a form token from /stats and waits past the minimum age.
func (h *harness) token() string {
	h.t.Helper()
	_, out := h.do("GET", "/vending/stats", "1.1.1.1", nil)
	h.advance(2 * time.Second)
	return out["form_token"].(string)
}

func (h *harness) swap(ip, category, body string, seen ...int64) (int, map[string]any) {
	h.t.Helper()
	return h.do("POST", "/vending/swap", ip, map[string]any{
		"category": category, "body": body, "author_tag": "", "seen": seen, "token": h.token(),
	})
}

func drawnID(out map[string]any) int64 {
	d, ok := out["drawn"].(map[string]any)
	if !ok {
		return 0
	}
	return int64(d["id"].(float64))
}

func receiptID(out map[string]any) int64 {
	return int64(out["your_receipt"].(map[string]any)["id"].(float64))
}

func status(t *testing.T, s *Store, id int64) string {
	t.Helper()
	var st string
	if err := s.db.QueryRow(`SELECT status FROM entries WHERE id = ?`, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

var songs = []SeedEntry{
	{Category: "song", Body: "Kun Faya Kun by A.R. Rahman, at 2am"},
	{Category: "song", Body: "Iktara by Amit Trivedi, rainy evenings"},
	{Category: "quote", Body: "Done is better than perfect, mostly."},
}

func TestSwapGivesAnotherEntryFromTheSameCategory(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...)
	code, out := h.swap("10.0.0.1", "song", "Tum Se Hi by Mohit Chauhan")
	if code != 200 {
		t.Fatalf("swap: %d %v", code, out)
	}
	mine, got := receiptID(out), drawnID(out)
	if got == 0 || got == mine {
		t.Fatalf("drew %d, own receipt %d", got, mine)
	}
	if c := out["drawn"].(map[string]any)["category"]; c != "song" {
		t.Fatalf("drew category %v", c)
	}
	var served int
	h.store.db.QueryRow(`SELECT served_count FROM entries WHERE id = ?`, got).Scan(&served)
	if served != 1 {
		t.Fatalf("served_count = %d", served)
	}
}

func TestSeenEntriesAreSkippedUntilEverythingIsSeen(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...) // songs are ids 1 and 2
	// Pool for visitor A: 1, 2 (own entry 4 excluded). Seen 1 → must draw 2.
	_, out := h.swap("10.0.1.1", "song", "A song worth hearing again", 1)
	if drawnID(out) != 2 {
		t.Fatalf("drew %d despite seen=[1]", drawnID(out))
	}
	// Pool for visitor B: 1, 2, 4. Seen 1 and 2 → must draw A's entry 4.
	_, out = h.swap("10.0.1.2", "song", "Another song for the pool", 1, 2)
	if drawnID(out) != 4 {
		t.Fatalf("drew %d despite seen=[1 2]", drawnID(out))
	}
	// Visitor C has seen everything: repeats are allowed rather than nothing.
	_, out = h.swap("10.0.1.3", "song", "Yet another song entry", 1, 2, 4, 5)
	if drawnID(out) == 0 {
		t.Fatal("got nothing when everything was seen")
	}
}

func TestOwnEntriesAreNeverDrawnBack(t *testing.T) {
	h := newHarness(t)
	h.seed(SeedEntry{Category: "tip", Body: "Drink water before coffee."})
	_, first := h.swap("10.0.0.9", "tip", "Name your files with dates first")
	_, second := h.swap("10.0.0.9", "tip", "Write the README before the code")
	if drawnID(first) != 1 || drawnID(second) != 1 {
		t.Fatalf("same visitor drew own entry: %d, %d", drawnID(first), drawnID(second))
	}
}

func TestEmptyCategoryReturnsNoDraw(t *testing.T) {
	h := newHarness(t)
	code, out := h.swap("10.0.0.1", "snack", "Maggi with a spoon of peanut butter")
	if code != 200 || out["drawn"] != nil {
		t.Fatalf("got %d %v", code, out)
	}
}

func TestWeightedDrawFavoursFreshButStaysRandom(t *testing.T) {
	// served counts 0 and 99: weights 1 and 0.1, so the fresh one wins ~91% of draws.
	counts := map[int]int{}
	for i := 0; i < 1000; i++ {
		counts[weightedIndex([]int64{0, 99}, float64(i)/1000)]++
	}
	if counts[0] < 880 || counts[0] > 940 || counts[1] == 0 {
		t.Fatalf("distribution %v", counts)
	}
	if weightedIndex([]int64{3}, 0.999) != 0 {
		t.Fatal("single item")
	}
}

func TestValidation(t *testing.T) {
	cases := []struct {
		cat, body, tag string
		ok             bool
	}{
		{"song", "Kun Faya Kun by A.R. Rahman", "", true},
		{"song", "Listen: https://open.spotify.com/track/abc123", "", true},
		{"song", "https://youtu.be/xyz on loop", "", true},
		{"quote", "see https://open.spotify.com/track/abc for more", "", false}, // links only in song
		{"song", "Buy now at http://open.spotify.com.evil.ru/x", "", false},
		{"song", "http://open.spotify.com/track/x is http", "", false},
		{"tip", "Visit cheap-pills.xyz today", "", false},
		{"tip", "Check www.example.org later", "", false},
		{"tip", "short", "", false},
		{"tip", strings.Repeat("a", 281), "", false},
		{"tip", strings.Repeat("a", 280), "", true},
		{"tip", "Fine tip text here", strings.Repeat("x", 33), false},
		{"tip", "Fine tip text here", "spam.com", false},
		{"recipe", "Not a real category", "", false},
		{"wildcard", "Node.js and e.g. Rs.999 are not links", "Anonymous · Kanpur", true},
	}
	for _, c := range cases {
		_, _, err := ValidateEntry(c.cat, c.body, c.tag)
		if (err == nil) != c.ok {
			t.Errorf("%s %q tag %q: err=%v, want ok=%v", c.cat, c.body, c.tag, err, c.ok)
		}
	}
	body, _, _ := ValidateEntry("tip", "  two\n\nlines\tand\x00 spaces  ", "")
	if body != "two lines and spaces" {
		t.Errorf("clean: %q", body)
	}
}

func TestBotTraps(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...)
	// Honeypot: looks like success, stores nothing.
	code, out := h.do("POST", "/vending/swap", "10.0.0.1", map[string]any{
		"category": "song", "body": "Spam spam spam spam", "token": h.token(), "website": "http://x",
	})
	if code != 200 || receiptID(out) != 0 {
		t.Fatalf("honeypot: %d %v", code, out)
	}
	// Too fast after page load.
	_, st := h.do("GET", "/vending/stats", "10.0.0.1", nil)
	code, out = h.do("POST", "/vending/swap", "10.0.0.1", map[string]any{
		"category": "song", "body": "Too quick to be human", "token": st["form_token"],
	})
	if code != 400 || !strings.Contains(out["error"].(string), "fast") {
		t.Fatalf("fast: %d %v", code, out)
	}
	// Forged and expired tokens.
	code, _ = h.do("POST", "/vending/swap", "10.0.0.1", map[string]any{"category": "song", "body": "Forged token entry", "token": "AAAA"})
	if code != 400 {
		t.Fatalf("forged: %d", code)
	}
	old := h.token()
	h.advance(13 * time.Hour)
	code, _ = h.do("POST", "/vending/swap", "10.0.0.1", map[string]any{"category": "song", "body": "Stale page entry", "token": old})
	if code != 400 {
		t.Fatalf("expired: %d", code)
	}
	var n int
	h.store.db.QueryRow(`SELECT COUNT(*) FROM entries WHERE is_seed = 0`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d bot entries stored", n)
	}
}

func TestRateLimitFivePerHour(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...)
	for i := 0; i < 5; i++ {
		if code, out := h.swap("10.9.9.9", "song", "A perfectly fine song"); code != 200 {
			t.Fatalf("swap %d: %d %v", i+1, code, out)
		}
	}
	if code, _ := h.swap("10.9.9.9", "song", "One more song please"); code != 429 {
		t.Fatalf("6th swap: %d", code)
	}
	if code, _ := h.swap("10.8.8.8", "song", "Different visitor song"); code != 200 {
		t.Fatalf("other visitor: %d", code)
	}
	h.advance(time.Hour)
	if code, _ := h.swap("10.9.9.9", "song", "Back after an hour"); code != 200 {
		t.Fatalf("after an hour: %d", code)
	}
}

func TestReportsFlagAfterThreeDistinctVisitors(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...)
	report := func(ip string, id int64) int {
		code, _ := h.do("POST", "/vending/report", ip, map[string]any{"id": id})
		return code
	}
	report("10.0.0.1", 1)
	report("10.0.0.1", 1) // same visitor twice counts once
	report("10.0.0.2", 1)
	if s := status(t, h.store, 1); s != StatusActive {
		t.Fatalf("after 2 reporters: %s", s)
	}
	report("10.0.0.3", 1)
	if s := status(t, h.store, 1); s != StatusFlagged {
		t.Fatalf("after 3 reporters: %s", s)
	}
	// Flagged entries are not drawn: only song 2 remains.
	for i := 0; i < 3; i++ {
		if _, out := h.swap(fmt.Sprintf("10.1.0.%d", i), "song", "Some song to swap"); drawnID(out) == 1 {
			t.Fatal("flagged entry was drawn")
		}
	}
	if code := report("10.0.0.4", 999); code != 404 {
		t.Fatalf("unknown id: %d", code)
	}
}

func TestAdminQueueRestoreAndHide(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...)
	auth := []string{"Authorization", "Bearer " + adminSecret}
	for _, ip := range []string{"1.0.0.1", "1.0.0.2", "1.0.0.3"} {
		h.do("POST", "/vending/report", ip, map[string]any{"id": 1})
	}
	if code, _ := h.do("GET", "/vending/admin/flagged", "9.9.9.9", nil); code != 401 {
		t.Fatalf("no auth: %d", code)
	}
	if code, _ := h.do("GET", "/vending/admin/flagged", "9.9.9.9", nil, "Authorization", "Bearer wrong"); code != 401 {
		t.Fatalf("wrong auth: %d", code)
	}
	code, out := h.do("GET", "/vending/admin/flagged", "9.9.9.9", nil, auth...)
	items := out["items"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["status"] != StatusFlagged {
		t.Fatalf("queue: %d %v", code, out)
	}

	// Restore: back in the pool, and further reports no longer auto-flag it.
	if code, _ := h.do("POST", "/vending/admin/restore/1", "9.9.9.9", nil, auth...); code != 200 {
		t.Fatalf("restore: %d", code)
	}
	for _, ip := range []string{"2.0.0.1", "2.0.0.2", "2.0.0.3"} {
		h.do("POST", "/vending/report", ip, map[string]any{"id": 1})
	}
	if s := status(t, h.store, 1); s != StatusActive {
		t.Fatalf("restored entry re-flagged: %s", s)
	}

	// Hide: removed for good.
	if code, _ := h.do("POST", "/vending/admin/hide/1", "9.9.9.9", nil, auth...); code != 200 {
		t.Fatalf("hide: %d", code)
	}
	if s := status(t, h.store, 1); s != StatusRemoved {
		t.Fatalf("hidden: %s", s)
	}
	if code, _ := h.do("POST", "/vending/admin/hide/999", "9.9.9.9", nil, auth...); code != 404 {
		t.Fatalf("hide unknown: %d", code)
	}
}

func TestAdminDisabledWithoutSecret(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.AdminSecret = "" })
	if code, _ := h.do("GET", "/vending/admin/flagged", "1.1.1.1", nil, "Authorization", "Bearer "); code != 404 {
		t.Fatalf("got %d", code)
	}
}

func TestQueueModeHoldsNewEntriesUntilApproved(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.ModerationMode = "queue" })
	code, out := h.swap("10.0.0.1", "snack", "Banana with salt and chilli")
	if code != 200 || out["your_receipt"].(map[string]any)["status"] != StatusPending {
		t.Fatalf("queue swap: %d %v", code, out)
	}
	id := receiptID(out)
	if _, out := h.swap("10.0.0.2", "snack", "Cold coffee with a pinch of salt"); drawnID(out) != 0 {
		t.Fatal("pending entry was drawn")
	}
	h.do("POST", "/vending/admin/restore/"+fmt.Sprint(id), "9.9.9.9", nil, "Authorization", "Bearer "+adminSecret)
	if _, out := h.swap("10.0.0.3", "snack", "Toast with chutney and cheese"); drawnID(out) != id {
		t.Fatalf("approved entry not drawn: %v", out)
	}
}

func TestStatsCountsVisitorsAndCaches(t *testing.T) {
	h := newHarness(t)
	h.seed(songs...)
	h.swap("10.0.0.1", "song", "A song from a visitor")
	h.advance(31 * time.Second)
	_, out := h.do("GET", "/vending/stats", "1.1.1.1", nil)
	if out["total_swaps"].(float64) != 1 || out["swaps_today"].(float64) != 1 {
		t.Fatalf("stats: %v", out)
	}
	if pool := out["pool"].(map[string]any); pool["song"].(float64) != 3 || pool["tip"].(float64) != 0 {
		t.Fatalf("pool: %v", pool)
	}
	h.advance(time.Second)
	_, cached := h.do("GET", "/vending/stats", "1.1.1.1", nil)
	h.store.db.Exec(`INSERT INTO entries (category, body, created_at) VALUES ('tip', 'written behind the cache', 0)`)
	_, cached = h.do("GET", "/vending/stats", "1.1.1.1", nil)
	if cached["total_swaps"].(float64) != 1 {
		t.Fatalf("not cached: %v", cached)
	}
	h.swap("10.0.0.2", "song", "Another visitor song") // a swap refreshes the counts at once
	_, fresh := h.do("GET", "/vending/stats", "1.1.1.1", nil)
	if fresh["total_swaps"].(float64) != 3 {
		t.Fatalf("swap did not refresh stats: %v", fresh)
	}
	if cached["form_token"] == out["form_token"] {
		t.Fatal("form token must be fresh on every call")
	}
	// Next IST day: today's count resets.
	h.advance(24 * time.Hour)
	_, next := h.do("GET", "/vending/stats", "1.1.1.1", nil)
	if next["total_swaps"].(float64) != 3 || next["swaps_today"].(float64) != 0 {
		t.Fatalf("next day: %v", next)
	}
}

func TestVisitorHashRotatesDaily(t *testing.T) {
	s := []byte("k")
	a := hub.VisitorHash(s, "1.2.3.4", t0)
	if a != hub.VisitorHash(s, "1.2.3.4", t0.Add(time.Hour)) {
		t.Fatal("same day should match")
	}
	if a == hub.VisitorHash(s, "1.2.3.4", t0.Add(24*time.Hour)) || a == hub.VisitorHash(s, "1.2.3.5", t0) {
		t.Fatal("must differ by day and by IP")
	}
	if strings.Contains(a, "1.2.3.4") || len(a) != 32 {
		t.Fatal("hash leaks the IP or has the wrong length")
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "[::1]:5555"
	// The visitor's own X-Forwarded-For passes through Alwaysdata's proxy untouched, so it
	// must never be believed; X-Real-IP is set by the proxy.
	r.Header.Set("X-Forwarded-For", "6.6.6.6")
	if ip := hub.ClientIP(r, true); ip != "::1" {
		t.Fatalf("believed a forged X-Forwarded-For: %s", ip)
	}
	r.Header.Set("X-Real-IP", "203.0.113.7")
	if ip := hub.ClientIP(r, true); ip != "203.0.113.7" {
		t.Fatalf("proxy: %s", ip)
	}
	if ip := hub.ClientIP(r, false); ip != "::1" {
		t.Fatalf("direct: %s", ip)
	}
}

func TestSeedIsIdempotentAndBackupWorks(t *testing.T) {
	h := newHarness(t)
	n1, _ := h.store.Seed(context.Background(), songs, t0)
	n2, _ := h.store.Seed(context.Background(), songs, t0)
	if n1 != 3 || n2 != 0 {
		t.Fatalf("seed added %d then %d", n1, n2)
	}
	if _, err := h.store.Seed(context.Background(), []SeedEntry{{Category: "nope", Body: "x"}}, t0); err == nil {
		t.Fatal("bad category accepted")
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	os.WriteFile(dst+".tmp", []byte("left by a crashed run"), 0o600) // VACUUM INTO would refuse this
	if err := h.store.Backup(context.Background(), dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("the checked copy keeps no .tmp behind: %v", err)
	}
	if err := h.store.Healthy(context.Background()); err != nil {
		t.Fatal(err)
	}
	copyStore, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	var n int
	copyStore.db.QueryRow(`SELECT COUNT(*) FROM entries`).Scan(&n)
	if fi, _ := os.Stat(dst); n != 3 || fi.Size() == 0 {
		t.Fatalf("backup has %d rows", n)
	}
}

func TestMalformedAndOversizedRequests(t *testing.T) {
	h := newHarness(t)
	req := httptest.NewRequest("POST", "/vending/swap", strings.NewReader(`{"category":`))
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("malformed: %d", rec.Code)
	}
	big := `{"category":"tip","body":"` + strings.Repeat("a", 9000) + `"}`
	rec = httptest.NewRecorder()
	h.mux.ServeHTTP(rec, httptest.NewRequest("POST", "/vending/swap", strings.NewReader(big)))
	if rec.Code != 400 {
		t.Fatalf("oversized: %d", rec.Code)
	}
	if code, _ := h.do("POST", "/vending/swap", "1.1.1.1", map[string]any{"category": "tip", "extra": 1}); code != 400 {
		t.Fatalf("unknown field: %d", code)
	}
}
