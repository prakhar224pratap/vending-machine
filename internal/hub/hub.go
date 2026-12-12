// Package hub holds what every project on the hub shares: rate limits that survive the
// site going to sleep, and a record of when the process starts and stops.
package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// IST is India Standard Time, which has no daylight saving.
var IST = time.FixedZone("IST", 5*3600+1800)

// NapIdle is how long the site sat with no requests before a stop counts as Alwaysdata
// putting it to sleep (it does that after 30 idle minutes) rather than a deploy or restart.
const NapIdle = 25 * time.Minute

// MaxWindow is the longest rate-limit window; older hits are deleted.
const MaxWindow = 24 * time.Hour

const schema = `
CREATE TABLE IF NOT EXISTS rate_hits (
	action  TEXT    NOT NULL,
	visitor TEXT    NOT NULL, -- the daily-rotating visitor hash, never an IP
	at_ms   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS rate_hits_lookup ON rate_hits (action, visitor, at_ms);
CREATE INDEX IF NOT EXISTS rate_hits_age    ON rate_hits (at_ms);

-- One row: how the previous process ended. clean = 0 while a process is running, so a
-- crash or SIGKILL shows up as an unknown stop on the next boot.
CREATE TABLE IF NOT EXISTS lifecycle (
	id              INTEGER PRIMARY KEY CHECK (id = 1),
	stopped_at      INTEGER NOT NULL DEFAULT 0,
	last_request_at INTEGER NOT NULL DEFAULT 0,
	clean           INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS boots (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	booted_at     INTEGER NOT NULL,
	kind          TEXT    NOT NULL CHECK (kind IN ('first', 'nap', 'restart', 'unknown')),
	slept_s       INTEGER,
	idle_before_s INTEGER
);
`

type Hub struct {
	db *sql.DB

	bootedAt    time.Time
	boot        Boot
	requests    atomic.Int64
	lastRequest atomic.Int64 // unix seconds
	allowCalls  atomic.Int64
}

// Boot describes how this process came to be running.
type Boot struct {
	Kind        string `json:"kind"`                    // first, nap, restart or unknown
	SleptS      *int64 `json:"slept_s,omitempty"`       // stopped until this boot
	IdleBeforeS *int64 `json:"idle_before_s,omitempty"` // no requests for this long before the stop
}

func Open(path string) (*Hub, error) {
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // the only writer; a transaction holds the one connection
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create hub schema: %w", err)
	}
	return &Hub{db: db}, nil
}

func (h *Hub) Close() error { return h.db.Close() }

// Healthy proves hub.db still opens and reads, for the watchdog.
func (h *Hub) Healthy(ctx context.Context) error {
	var n int
	return h.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n)
}

// Start records this process starting and works out how the last one ended.
// Call it once when serving, not for one-off commands like seed or backup.
func (h *Hub) Start(ctx context.Context, now time.Time) error {
	var stopped, lastReq, clean int64
	err := h.db.QueryRowContext(ctx,
		`SELECT stopped_at, last_request_at, clean FROM lifecycle WHERE id = 1`).Scan(&stopped, &lastReq, &clean)
	b := Boot{Kind: "first"}
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case clean == 0:
		b.Kind = "unknown"
	default:
		slept := now.Unix() - stopped
		b.SleptS = &slept
		b.Kind = "restart"
		if lastReq > 0 {
			idle := stopped - lastReq
			b.IdleBeforeS = &idle
			if time.Duration(idle)*time.Second >= NapIdle {
				b.Kind = "nap"
			}
		}
	}
	h.bootedAt, h.boot = now, b
	h.lastRequest.Store(0)
	h.requests.Store(0)

	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO lifecycle (id, clean) VALUES (1, 0) ON CONFLICT (id) DO UPDATE SET clean = 0`, nil},
		{`INSERT INTO boots (booted_at, kind, slept_s, idle_before_s) VALUES (?, ?, ?, ?)`,
			[]any{now.Unix(), b.Kind, b.SleptS, b.IdleBeforeS}},
		{`DELETE FROM boots WHERE booted_at < ?`, []any{now.Add(-90 * 24 * time.Hour).Unix()}},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Stop records a clean shutdown (Alwaysdata sends SIGTERM when it puts the site to sleep).
func (h *Hub) Stop(ctx context.Context, now time.Time) error {
	_, err := h.db.ExecContext(ctx,
		`UPDATE lifecycle SET stopped_at = ?, last_request_at = ?, clean = 1 WHERE id = 1`,
		now.Unix(), h.lastRequest.Load())
	return err
}

// Track counts requests in memory. Nothing is written per request.
func (h *Hub) Track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		h.lastRequest.Store(time.Now().Unix())
		next.ServeHTTP(w, r)
	})
}

// Allow records one `action` by `visitor` and reports whether it stays within `limit`
// per sliding `window`. If not, nothing is recorded and it returns how long to wait.
// The hits live in SQLite, so a nap does not reset anyone's limit.
func (h *Hub) Allow(ctx context.Context, action, visitor string, limit int, window time.Duration, now time.Time) (bool, time.Duration, error) {
	if window > MaxWindow {
		return false, 0, fmt.Errorf("rate window %s is longer than %s", window, MaxWindow)
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()

	nowMs := now.UnixMilli()
	var n int
	var oldest sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), MIN(at_ms) FROM rate_hits WHERE action = ? AND visitor = ? AND at_ms > ?`,
		action, visitor, nowMs-window.Milliseconds()).Scan(&n, &oldest); err != nil {
		return false, 0, err
	}
	if n >= limit {
		wait := time.Duration(oldest.Int64+window.Milliseconds()-nowMs) * time.Millisecond
		return false, max(wait, time.Second), nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO rate_hits (action, visitor, at_ms) VALUES (?, ?, ?)`, action, visitor, nowMs); err != nil {
		return false, 0, err
	}
	if h.allowCalls.Add(1)%100 == 1 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM rate_hits WHERE at_ms <= ?`,
			nowMs-MaxWindow.Milliseconds()); err != nil {
			return false, 0, err
		}
	}
	return true, 0, tx.Commit()
}

// Life is what the hub can say about itself.
type Life struct {
	BootedAt     time.Time
	Requests     int64 // since this boot, including the current one
	Boot         Boot
	WakesByDay   []int // last 30 IST days, oldest first; boots that were not deploys or restarts
	RateLimitRow int   // visitor hashes held for rate limits (deleted within a day)
}

func (h *Hub) Life(ctx context.Context, now time.Time) (Life, error) {
	l := Life{BootedAt: h.bootedAt, Requests: h.requests.Load(), Boot: h.boot, WakesByDay: make([]int, 30)}
	today := now.In(IST)
	start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, IST).AddDate(0, 0, -29)
	rows, err := h.db.QueryContext(ctx,
		`SELECT booted_at FROM boots WHERE kind <> 'restart' AND booted_at >= ?`, start.Unix())
	if err != nil {
		return l, err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return l, err
		}
		d := time.Unix(at, 0).In(IST)
		day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, IST)
		if i := int(day.Sub(start).Hours() / 24); i >= 0 && i < 30 {
			l.WakesByDay[i]++
		}
	}
	if err := rows.Err(); err != nil {
		return l, err
	}
	err = h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rate_hits WHERE at_ms > ?`,
		now.Add(-MaxWindow).UnixMilli()).Scan(&l.RateLimitRow)
	return l, err
}
