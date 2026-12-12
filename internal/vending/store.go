package vending

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"time"

	_ "modernc.org/sqlite" // pure Go: no CGO, so one static binary runs on Alwaysdata
)

// Entry statuses.
const (
	StatusActive  = "active"  // in the pool, can be drawn
	StatusPending = "pending" // waiting for approval (MODERATION_MODE=queue)
	StatusFlagged = "flagged" // hit the report threshold; not drawn until restored
	StatusRemoved = "removed" // hidden by the admin; kept for the record
)

const schema = `
CREATE TABLE IF NOT EXISTS entries (
  id             INTEGER PRIMARY KEY AUTOINCREMENT, -- public receipt number, never reused
  category       TEXT    NOT NULL,
  body           TEXT    NOT NULL,
  author_tag     TEXT    NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL,
  served_count   INTEGER NOT NULL DEFAULT 0,
  report_count   INTEGER NOT NULL DEFAULT 0,
  status         TEXT    NOT NULL DEFAULT 'active'
                 CHECK (status IN ('active', 'pending', 'flagged', 'removed')),
  approved       INTEGER NOT NULL DEFAULT 0, -- 1 = admin-restored; reports no longer auto-flag it
  is_seed        INTEGER NOT NULL DEFAULT 0,
  submitter_hash TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS entries_pool    ON entries (category, status);
CREATE INDEX IF NOT EXISTS entries_created ON entries (created_at);
CREATE TABLE IF NOT EXISTS reports (
  entry_id      INTEGER NOT NULL REFERENCES entries (id) ON DELETE CASCADE,
  reporter_hash TEXT    NOT NULL,
  created_at    INTEGER NOT NULL,
  PRIMARY KEY (entry_id, reporter_hash)
) WITHOUT ROWID;
`

// Entry is what a visitor sees on a receipt.
type Entry struct {
	ID        int64  `json:"id"`
	Category  string `json:"category"`
	Body      string `json:"body"`
	AuthorTag string `json:"author_tag"`
	CreatedAt int64  `json:"created_at"`
}

// ModEntry is an entry as the admin sees it.
type ModEntry struct {
	Entry
	Status      string `json:"status"`
	ReportCount int64  `json:"report_count"`
	ServedCount int64  `json:"served_count"`
}

type Store struct {
	db *sql.DB
	// rand returns a float in [0, 1); swapped out in tests.
	rand func() float64
}

// Open opens (or creates) the SQLite file in WAL mode.
func Open(path string) (*Store, error) {
	dsn := "file:" + path +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serialises every write in this process. Alwaysdata runs at most
	// one instance of a site, so this is the only writer; busy_timeout covers backups.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{db: db, rand: rand.Float64}, nil
}

func (s *Store) Close() error { return s.db.Close() }

type SwapInput struct {
	Category      string
	Body          string
	AuthorTag     string
	Status        string // StatusActive or StatusPending
	SubmitterHash string
	Seen          []int64 // ids the visitor already received (kept in localStorage)
}

type SwapResult struct {
	ReceiptID int64
	Drawn     *Entry // nil only if the category has nothing else to give
}

// Swap stores the visitor's entry and draws a different one from the same category,
// in one transaction.
func (s *Store) Swap(ctx context.Context, in SwapInput, now time.Time) (SwapResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SwapResult{}, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO entries (category, body, author_tag, created_at, status, submitter_hash)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		in.Category, in.Body, in.AuthorTag, now.Unix(), in.Status, in.SubmitterHash)
	if err != nil {
		return SwapResult{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return SwapResult{}, err
	}

	drawn, err := s.draw(ctx, tx, in.Category, id, in.SubmitterHash, in.Seen)
	if err != nil {
		return SwapResult{}, err
	}
	if drawn == nil && len(in.Seen) > 0 {
		// They've seen everything in this category: allow repeats rather than nothing.
		if drawn, err = s.draw(ctx, tx, in.Category, id, in.SubmitterHash, nil); err != nil {
			return SwapResult{}, err
		}
	}
	if drawn != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET served_count = served_count + 1 WHERE id = ?`, drawn.ID); err != nil {
			return SwapResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return SwapResult{}, err
	}
	return SwapResult{ReceiptID: id, Drawn: drawn}, nil
}

// draw picks an active entry at random, favouring ones served less often:
// weight = 1/sqrt(served+1), so new entries surface quickly but nothing is predictable.
func (s *Store) draw(ctx context.Context, tx *sql.Tx, category string, ownID int64, submitter string, seen []int64) (*Entry, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, served_count FROM entries
		 WHERE category = ? AND status = 'active' AND id != ? AND (submitter_hash = '' OR submitter_hash != ?)`,
		category, ownID, submitter)
	if err != nil {
		return nil, err
	}
	var ids, served []int64
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if slices.Contains(seen, id) {
			continue
		}
		ids = append(ids, id)
		served = append(served, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	pick := ids[weightedIndex(served, s.rand())]

	var e Entry
	err = tx.QueryRowContext(ctx,
		`SELECT id, category, body, author_tag, created_at FROM entries WHERE id = ?`, pick,
	).Scan(&e.ID, &e.Category, &e.Body, &e.AuthorTag, &e.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// weightedIndex maps r in [0, 1) to an index, with weight 1/sqrt(served+1) per item.
func weightedIndex(served []int64, r float64) int {
	weights := make([]float64, len(served))
	total := 0.0
	for i, n := range served {
		weights[i] = 1 / math.Sqrt(float64(n)+1)
		total += weights[i]
	}
	x := r * total
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	return len(weights) - 1
}

// Report records one report per reporter per entry and flags the entry once it has
// `threshold` distinct reports (unless the admin already approved it).
// Returns false if the entry does not exist or is not live.
func (s *Store) Report(ctx context.Context, id int64, reporterHash string, threshold int, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM entries WHERE id = ?`, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != StatusActive && status != StatusFlagged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO reports (entry_id, reporter_hash, created_at) VALUES (?, ?, ?)`,
		id, reporterHash, now.Unix())
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET report_count = report_count + 1 WHERE id = ?`, id); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE entries SET status = 'flagged'
			 WHERE id = ? AND status = 'active' AND approved = 0 AND report_count >= ?`,
			id, threshold); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// ModerationQueue lists flagged and pending entries, newest first.
func (s *Store) ModerationQueue(ctx context.Context) ([]ModEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, category, body, author_tag, created_at, status, report_count, served_count
		 FROM entries WHERE status IN ('flagged', 'pending') ORDER BY id DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModEntry{}
	for rows.Next() {
		var m ModEntry
		if err := rows.Scan(&m.ID, &m.Category, &m.Body, &m.AuthorTag, &m.CreatedAt, &m.Status, &m.ReportCount, &m.ServedCount); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Restore puts an entry back in the pool and marks it approved so reports stop auto-flagging it.
// It also approves pending entries.
func (s *Store) Restore(ctx context.Context, id int64) (bool, error) {
	return s.exec1(ctx, `UPDATE entries SET status = 'active', approved = 1 WHERE id = ?`, id)
}

// Hide removes an entry from the pool for good (the row is kept).
func (s *Store) Hide(ctx context.Context, id int64) (bool, error) {
	return s.exec1(ctx, `UPDATE entries SET status = 'removed' WHERE id = ?`, id)
}

func (s *Store) exec1(ctx context.Context, q string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

type Stats struct {
	TotalSwaps int64            `json:"total_swaps"`
	SwapsToday int64            `json:"swaps_today"`
	Pool       map[string]int64 `json:"pool"`
}

// Stats counts visitor swaps (seeds excluded) and active entries per category.
// "Today" starts at midnight IST.
func (s *Store) Stats(ctx context.Context, now time.Time) (Stats, error) {
	st := Stats{Pool: map[string]int64{}}
	for _, c := range Categories {
		st.Pool[c] = 0
	}
	ist := now.In(IST)
	midnight := time.Date(ist.Year(), ist.Month(), ist.Day(), 0, 0, 0, 0, IST)
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(created_at >= ?), 0) FROM entries WHERE is_seed = 0`,
		midnight.Unix()).Scan(&st.TotalSwaps, &st.SwapsToday)
	if err != nil {
		return st, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT category, COUNT(*) FROM entries WHERE status = 'active' GROUP BY category`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		var n int64
		if err := rows.Scan(&c, &n); err != nil {
			return st, err
		}
		st.Pool[c] = n
	}
	return st, rows.Err()
}

type SeedEntry struct {
	Category  string `json:"category"`
	Body      string `json:"body"`
	AuthorTag string `json:"author_tag"`
}

// Seed inserts house entries, skipping any already present. Safe to re-run.
func (s *Store) Seed(ctx context.Context, entries []SeedEntry, now time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	added := 0
	for _, e := range entries {
		if !IsCategory(e.Category) {
			return 0, fmt.Errorf("seed %q: unknown category %q", e.Body, e.Category)
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO entries (category, body, author_tag, created_at, is_seed)
			 SELECT ?, ?, ?, ?, 1
			 WHERE NOT EXISTS (SELECT 1 FROM entries WHERE is_seed = 1 AND body = ?)`,
			e.Category, e.Body, e.AuthorTag, now.Unix(), e.Body)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		added += int(n)
	}
	return added, tx.Commit()
}

// Backup writes a consistent copy of the live database to dst (which must not exist).
// Backup writes a consistent copy to dst. It goes to dst+".tmp" first, is opened and
// checked there, and only a copy that passes gets its real name, so a file without .tmp
// in the backups folder is always a whole, readable database.
func (s *Store) Backup(ctx context.Context, dst string) error {
	tmp := dst + ".tmp"
	os.Remove(tmp) // VACUUM INTO refuses to overwrite; a crashed run may have left one
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := quickCheck(ctx, tmp); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("the copy failed its check, so it was removed: %w", err)
	}
	return os.Rename(tmp, dst)
}

func quickCheck(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	var res string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return errors.New(res)
	}
	return nil
}

// Healthy proves the database still opens and reads, for the watchdog.
func (s *Store) Healthy(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n)
}

// Holdings counts what the vending machine keeps that came from visitors (not house slips).
type Holdings struct {
	Slips   int64 `json:"slips"`   // visitor slips, every status, with a daily visitor hash
	Reports int64 `json:"reports"` // one row per report, with the reporter's daily hash
}

func (s *Store) Holdings(ctx context.Context) (Holdings, error) {
	var h Holdings
	err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM entries WHERE is_seed = 0), (SELECT COUNT(*) FROM reports)`).
		Scan(&h.Slips, &h.Reports)
	return h, err
}
