package portfolio

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vending/internal/hub"
)

const testAdmin = "test-admin-secret-0123456789"
const testInboxKey = "abcde-fghij-klmno-pqrst"

type dropHarness struct {
	t      *testing.T
	now    time.Time
	mux    http.Handler
	store  *Store
	mu     sync.Mutex
	pushed []string
}

func newDropHarness(t *testing.T) *dropHarness {
	t.Helper()
	dir := t.TempDir()
	h, err := hub.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	store, err := OpenStore(filepath.Join(dir, "portfolio.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	d := &dropHarness{t: t, now: time.Date(2026, 12, 20, 12, 0, 0, 0, hub.IST), store: store}
	mux := http.NewServeMux()
	NewServer(Config{
		Hub: h, Drops: store, Secret: []byte("test-secret-test-secret-test-secret"),
		AdminSecret: testAdmin, TrustProxy: true,
		Now:      func() time.Time { return d.now },
		InboxKey: testInboxKey, InboxURL: "https://hub.test/portfolio/inbox",
		Push: func(title, msg, click string) {
			d.mu.Lock()
			d.pushed = append(d.pushed, title+"|"+msg+"|"+click)
			d.mu.Unlock()
		},
	}).Register(mux, "/portfolio")
	d.mux = mux
	return d
}

func (d *dropHarness) do(method, path, ip string, body any, admin bool) (int, map[string]any) {
	d.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Real-IP", ip)
	if admin {
		req.Header.Set("Authorization", "Bearer "+testAdmin)
	}
	rec := httptest.NewRecorder()
	d.mux.ServeHTTP(rec, req)
	out := map[string]any{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (d *dropHarness) send(ip, msg string) (int, map[string]any) {
	d.t.Helper()
	_, tok := d.do("GET", "/portfolio/token", ip, nil, false)
	d.now = d.now.Add(dropMinFormAge)
	return d.do("POST", "/portfolio/drop", ip, map[string]any{"message": msg, "token": tok["token"]}, false)
}

func (d *dropHarness) check(ip, ticket string) (int, map[string]any) {
	d.t.Helper()
	code, out := d.do("POST", "/portfolio/drop/check", ip, map[string]any{"ticket": ticket}, false)
	if st, ok := out["status"].(map[string]any); ok {
		return code, st
	}
	return code, out
}

func TestDeadDropLifecycle(t *testing.T) {
	d := newDropHarness(t)
	code, out := d.send("1.1.1.1", "  hello,\r\n\r\n\r\n\r\nloved the receipt\u0007  ")
	if code != 200 {
		t.Fatalf("send: %d %v", code, out)
	}
	ticket := out["ticket"].(string)
	if out["chars"] != float64(25) || out["notified"] != true {
		t.Fatalf("send should report the cleaned length and the push: %v", out)
	}
	if len(ticket) != 26 {
		t.Fatalf("ticket %q is not 26 characters", ticket)
	}
	if _, st := d.check("1.1.1.1", ticket); st["state"] != "unread" {
		t.Fatalf("fresh: %v", st)
	}
	// Tickets are not case sensitive and survive stray spaces.
	if code, _ := d.check("9.9.9.9", " "+strings.ToUpper(ticket)+" "); code != 200 {
		t.Fatalf("upper-case ticket: %d", code)
	}
	if code, _ := d.check("1.1.1.1", "nope"); code != 404 {
		t.Fatalf("unknown ticket: %d", code)
	}

	// My inbox shows the length, never the text.
	_, inbox := d.do("GET", "/portfolio/admin/drops", "", nil, true)
	raw, _ := json.Marshal(inbox)
	if strings.Contains(string(raw), "receipt") {
		t.Fatal("inbox leaked the message text")
	}
	id := int64(inbox["drops"].([]any)[0].(map[string]any)["id"].(float64))
	path := fmt.Sprintf("/portfolio/admin/drops/%d", id)

	if code, _ := d.do("POST", path+"/reply", "", map[string]any{"reply": "too early"}, true); code != 409 {
		t.Fatalf("reply before read: %d", code)
	}
	_, read := d.do("POST", path+"/read", "", nil, true)
	if read["message"] != "hello,\n\nloved the receipt" {
		t.Fatalf("read: %q", read["message"])
	}
	// Within the grace period I can read it again (the first answer may have been lost).
	d.now = d.now.Add(5 * time.Minute)
	if code, again := d.do("POST", path+"/read", "", nil, true); code != 200 || again["message"] == nil {
		t.Fatalf("re-read in grace: %d %v", code, again)
	}
	if _, st := d.check("1.1.1.1", ticket); st["state"] != "read" || st["reply"] != nil {
		t.Fatalf("after read: %v", st)
	}
	d.now = d.now.Add(Grace)
	if code, _ := d.do("POST", path+"/read", "", nil, true); code != 409 {
		t.Fatalf("text should be deleted after the grace period: %d", code)
	}

	if code, _ := d.do("POST", path+"/reply", "", map[string]any{"reply": "thanks! write back any time."}, true); code != 200 {
		t.Fatalf("reply: %d", code)
	}
	_, st := d.check("1.1.1.1", ticket)
	if st["state"] != "replied" || st["reply"] != "thanks! write back any time." || st["collected_at"] == nil {
		t.Fatalf("collect: %v", st)
	}
	if code, _ := d.do("POST", path+"/reply", "", map[string]any{"reply": "edit"}, true); code != 409 {
		t.Fatalf("editing a collected reply: %d", code)
	}
	d.now = d.now.Add(time.Minute)
	if _, st = d.check("1.1.1.1", ticket); st["state"] != "collected" || st["reply"] == nil {
		t.Fatalf("re-collect in grace: %v", st)
	}
	d.now = d.now.Add(Grace)
	if _, st = d.check("1.1.1.1", ticket); st["state"] != "collected" || st["reply"] != nil {
		t.Fatalf("reply should be gone after the grace period: %v", st)
	}
	d.now = d.now.Add(TombstoneTTL)
	if code, _ := d.check("1.1.1.1", ticket); code != 404 {
		t.Fatalf("tombstone should expire: %d", code)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pushed) != 1 || strings.Contains(d.pushed[0], "receipt") || !strings.Contains(d.pushed[0], "25 characters") ||
		!strings.HasSuffix(d.pushed[0], "|https://hub.test/portfolio/inbox") {
		t.Fatalf("push = %q (want the length only)", d.pushed)
	}
}

func TestDeadDropGuards(t *testing.T) {
	d := newDropHarness(t)

	// Honeypot: looks like success, stores nothing.
	_, tok := d.do("GET", "/portfolio/token", "2.2.2.2", nil, false)
	d.now = d.now.Add(dropMinFormAge)
	code, out := d.do("POST", "/portfolio/drop", "2.2.2.2", map[string]any{"message": "buy now", "token": tok["token"], "website": "x"}, false)
	if code != 200 || out["ticket"] == nil {
		t.Fatalf("honeypot: %d %v", code, out)
	}
	if code, _ := d.check("2.2.2.2", out["ticket"].(string)); code != 404 {
		t.Fatal("honeypot message was stored")
	}

	// Too fast, and a forged token.
	_, tok = d.do("GET", "/portfolio/token", "2.2.2.2", nil, false)
	if code, _ := d.do("POST", "/portfolio/drop", "2.2.2.2", map[string]any{"message": "hello there", "token": tok["token"]}, false); code != 400 {
		t.Fatalf("instant send: %d", code)
	}
	if code, _ := d.do("POST", "/portfolio/drop", "2.2.2.2", map[string]any{"message": "hello there", "token": "AAAA"}, false); code != 400 {
		t.Fatalf("forged token: %d", code)
	}
	if code, _ := d.send("2.2.2.2", " a "); code != 400 {
		t.Fatalf("too short: %d", code)
	}
	if code, _ := d.send("2.2.2.2", strings.Repeat("x", MessageMax+1)); code != 400 {
		t.Fatalf("too long: %d", code)
	}

	// Three a day per visitor.
	for i := range dropsPerDay {
		if code, out := d.send("3.3.3.3", fmt.Sprintf("message number %d", i)); code != 200 {
			t.Fatalf("message %d: %d %v", i, code, out)
		}
	}
	if code, _ := d.send("3.3.3.3", "one too many"); code != 429 {
		t.Fatalf("fourth message: %d", code)
	}

	// Admin routes need the secret.
	if code, _ := d.do("GET", "/portfolio/admin/drops", "", nil, false); code != 401 {
		t.Fatalf("inbox without secret: %d", code)
	}
}

func TestDeadDropCapAndExpiry(t *testing.T) {
	d := newDropHarness(t)
	ctx := context.Background()
	for i := range MaxUnread {
		_, h, _ := NewTicket()
		if err := d.store.Put(ctx, h, fmt.Sprintf("message %d", i), d.now); err != nil {
			t.Fatal(err)
		}
	}
	_, h, _ := NewTicket()
	if err := d.store.Put(ctx, h, "one more", d.now); err != ErrFull {
		t.Fatalf("over the cap: %v", err)
	}
	// Unread messages expire after two weeks, which frees the drop.
	d.now = d.now.Add(UnreadTTL + time.Minute)
	if err := d.store.Put(ctx, h, "one more", d.now); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	unread, _, err := d.store.Waiting(ctx, d.now)
	if err != nil || unread != 1 {
		t.Fatalf("waiting = %d, %v", unread, err)
	}
}

func TestInboxKeyOpensOnlyTheDrop(t *testing.T) {
	d := newDropHarness(t)
	get := func(auth string) int {
		req := httptest.NewRequest("GET", "/portfolio/admin/drops", nil)
		req.Header.Set("X-Real-IP", "7.7.7.7")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		d.mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, k := range []string{testInboxKey, "ABCDE FGHIJ KLMNO PQRST", "abcdefghijklmnopqrst"} {
		if code := get("Bearer " + k); code != 200 {
			t.Fatalf("key %q: %d", k, code)
		}
	}
	if code := get("Bearer " + testAdmin); code != 200 {
		t.Fatalf("admin secret: %d", code)
	}
	for i := range inboxMissesPerHour {
		if code := get("Bearer wrong-key-wrong-key-x"); code != 401 {
			t.Fatalf("wrong key %d: %d", i, code)
		}
	}
	if code := get("Bearer wrong-key-wrong-key-x"); code != 429 {
		t.Fatalf("wrong keys should be limited: %d", code)
	}
}

func TestInboxPage(t *testing.T) {
	d := newDropHarness(t)
	for path, want := range map[string]string{
		"/portfolio/inbox": "text/html", "/portfolio/inbox.js": "text/javascript", "/portfolio/inbox.css": "text/css",
	} {
		rec := httptest.NewRecorder()
		d.mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), want) {
			t.Fatalf("%s: %d %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
			t.Fatalf("%s: no strict CSP", path)
		}
	}
}

func TestPairingPutsTheKeyOnAPhoneOnce(t *testing.T) {
	d := newDropHarness(t)
	start := func(auth string) (int, map[string]any) {
		req := httptest.NewRequest("POST", "/portfolio/admin/pair", nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		d.mux.ServeHTTP(rec, req)
		out := map[string]any{}
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	// Only the laptop's admin secret may ask for a link, not the inbox key.
	if code, _ := start("Bearer " + testInboxKey); code != 401 {
		t.Fatalf("inbox key started pairing: %d", code)
	}
	code, out := start("Bearer " + testAdmin)
	link, _ := out["link"].(string)
	if code != 200 || !strings.HasPrefix(link, "https://hub.test/portfolio/inbox#pair=") {
		t.Fatalf("start: %d %v", code, out)
	}
	pairCode := strings.TrimPrefix(link, "https://hub.test/portfolio/inbox#pair=")

	redeem := func(c string) (int, map[string]any) {
		return d.do("POST", "/portfolio/inbox/pair", "4.4.4.4", map[string]any{"code": c}, false)
	}
	if code, _ := redeem("not-the-code"); code != 410 {
		t.Fatalf("wrong code: %d", code)
	}
	code, out = redeem(pairCode)
	if code != 200 || out["key"] != testInboxKey {
		t.Fatalf("redeem: %d %v", code, out)
	}
	if code, _ := redeem(pairCode); code != 410 {
		t.Fatalf("a used code worked twice: %d", code)
	}

	// A code expires, and a new one replaces the old.
	_, out = start("Bearer " + testAdmin)
	old := strings.TrimPrefix(out["link"].(string), "https://hub.test/portfolio/inbox#pair=")
	_, out = start("Bearer " + testAdmin)
	fresh := strings.TrimPrefix(out["link"].(string), "https://hub.test/portfolio/inbox#pair=")
	if code, _ := redeem(old); code != 410 {
		t.Fatalf("a replaced code still worked: %d", code)
	}
	d.now = d.now.Add(PairTTL + time.Second)
	if code, _ := redeem(fresh); code != 410 {
		t.Fatalf("an expired code worked: %d", code)
	}
}

func TestKeepPinsAMessageForADay(t *testing.T) {
	d := newDropHarness(t)
	d.send("1.1.1.1", "a real lead, call me")
	d.send("2.2.2.2", "just saying hi")
	_, inbox := d.do("GET", "/portfolio/admin/drops", "", nil, true)
	ids := []string{}
	for _, m := range inbox["drops"].([]any) {
		ids = append(ids, fmt.Sprintf("/portfolio/admin/drops/%d", int64(m.(map[string]any)["id"].(float64))))
	}
	lead, hi := ids[0], ids[1]

	if code, _ := d.do("POST", lead+"/keep", "", nil, true); code != 409 {
		t.Fatalf("keep before read: %d", code)
	}
	_, read := d.do("POST", lead+"/read", "", nil, true)
	if read["deleted_in_s"] != float64(Grace.Seconds()) {
		t.Fatalf("unpinned read: %v", read)
	}
	d.do("POST", hi+"/read", "", nil, true)
	d.now = d.now.Add(5 * time.Minute)
	code, kept := d.do("POST", lead+"/keep", "", nil, true)
	if code != 200 || kept["kept_until"] != float64(d.now.Add(-5*time.Minute).Add(KeepFor).Unix()) {
		t.Fatalf("keep: %d %v (it lasts a day from the first read, not from the pin)", code, kept)
	}
	if code, _ := d.do("POST", lead+"/keep", "", nil, false); code != 401 {
		t.Fatalf("keep without a key: %d", code)
	}

	d.now = d.now.Add(time.Hour)
	if code, again := d.do("POST", lead+"/read", "", nil, true); code != 200 || again["message"] != "a real lead, call me" {
		t.Fatalf("pinned message after an hour: %d %v", code, again)
	}
	if code, _ := d.do("POST", hi+"/read", "", nil, true); code != 409 {
		t.Fatalf("unpinned message should be gone after the grace period: %d", code)
	}
	if code, _ := d.do("POST", hi+"/keep", "", nil, true); code != 409 {
		t.Fatalf("keep cannot bring text back: %d", code)
	}
	_, inbox = d.do("GET", "/portfolio/admin/drops", "", nil, true)
	if raw, _ := json.Marshal(inbox); !strings.Contains(string(raw), "kept_until") {
		t.Fatalf("inbox should show the pin: %s", raw)
	}

	d.now = d.now.Add(KeepFor)
	if code, _ := d.do("POST", lead+"/read", "", nil, true); code != 409 {
		t.Fatalf("pinned message should be gone after a day: %d", code)
	}
}

func TestNextDueMirrorsTheSweep(t *testing.T) {
	d := newDropHarness(t)
	ctx := context.Background()
	if _, ok, err := d.store.NextDue(ctx); err != nil || ok {
		t.Fatalf("an empty drop has nothing due: %v %v", ok, err)
	}
	d.send("1.1.1.1", "first, read and pinned")
	d.send("2.2.2.2", "second, read only")
	var created int64
	if err := d.store.db.QueryRow(`SELECT MIN(created_at) FROM drops`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	at, ok, _ := d.store.NextDue(ctx)
	if !ok || !at.Equal(time.Unix(created, 0).Add(UnreadTTL)) {
		t.Fatalf("unread: due %v, want the 14-day expiry", at)
	}
	pinnedRead := d.now
	d.do("POST", "/portfolio/admin/drops/1/read", "", nil, true)
	d.do("POST", "/portfolio/admin/drops/1/keep", "", nil, true)
	d.now = d.now.Add(time.Minute)
	d.do("POST", "/portfolio/admin/drops/2/read", "", nil, true)
	at, _, _ = d.store.NextDue(ctx)
	if want := d.now.Add(Grace); !at.Equal(time.Unix(want.Unix(), 0)) {
		t.Fatalf("read message: due %v, want %v (ten minutes after the read; the pinned one waits)", at, want)
	}
	// a sweep exactly at the due moment removes it, so the timer never loops
	if _, err := d.store.Sweep(ctx, at); err != nil {
		t.Fatal(err)
	}
	at, _, _ = d.store.NextDue(ctx)
	if want := pinnedRead.Add(KeepFor); !at.Equal(time.Unix(want.Unix(), 0)) {
		t.Fatalf("after the sweep: due %v, want the pin's end %v", at, want)
	}
}

func TestTimerDeletesWithoutAnotherRequest(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "portfolio.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	h := TicketHash("timer-test-ticket")
	// read so long ago that the deletion falls due about a second from now
	readAt := time.Now().Add(-Grace + time.Second)
	if err := store.Put(ctx, h, "should vanish on its own", readAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Read(ctx, 1, readAt); err != nil {
		t.Fatal(err)
	}
	store.KeepOnTime()
	var body sql.NullString
	for i := 0; i < 80; i++ { // the timer waits at least 5 s; give it up to 8
		time.Sleep(100 * time.Millisecond)
		if err := store.db.QueryRow(`SELECT body FROM drops WHERE id = 1`).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !body.Valid {
			return
		}
	}
	t.Fatalf("the text is still on disk with no request since: %q", body.String)
}
