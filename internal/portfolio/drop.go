package portfolio

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// The dead drop: a visitor leaves a message, I read it once, and it is deleted. If I
// reply, the visitor collects the reply once with their ticket, and that is deleted too.
//
// A message moves through: unread -> read (text deleted) -> replied -> collected (reply
// deleted). "Deleted" waits a short grace period after the read, so a dropped connection
// cannot destroy a message nobody actually saw.
const (
	MaxUnread    = 50               // the drop refuses new messages beyond this, so it cannot fill the disk
	MessageMin   = 2                // characters
	MessageMax   = 1500             // characters
	ReplyMax     = 2000             // characters
	Grace        = 10 * time.Minute // a read message or collected reply lingers this long, then goes
	KeepFor      = 24 * time.Hour   // a message I pin (to answer later) lasts this long after I read it
	UnreadTTL    = 14 * 24 * time.Hour
	TombstoneTTL = 30 * 24 * time.Hour
)

var (
	ErrFull     = errors.New("the drop is full right now")
	ErrNotFound = errors.New("no such message")
	ErrGone     = errors.New("that message was already read and deleted")
	ErrNotRead  = errors.New("read the message before replying")
	ErrTooLate  = errors.New("the reply was already collected")
	ErrUnread   = errors.New("read the message before keeping it")
)

const dropSchema = `
CREATE TABLE IF NOT EXISTS drops (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	ticket_hash  BLOB    NOT NULL UNIQUE, -- sha256 of the ticket; the ticket itself is never stored
	body         TEXT,                    -- NULL once read
	created_at   INTEGER NOT NULL,
	read_at      INTEGER,
	reply        TEXT,                    -- NULL once collected
	replied_at   INTEGER,
	collected_at INTEGER,
	kept_until   INTEGER                  -- set when I pin a read message: its text lasts until then
);
`

type Store struct {
	db *sql.DB

	// On time: the site only runs while it serves requests, so deleting "ten minutes after
	// I read it" cannot wait for the next visitor. After each dead-drop request the store
	// sets one timer for the next deletion that falls due; the process stays up well past
	// ten minutes after a request, so those deletions happen on the minute. Anything due
	// later (a pinned message, the 14-day expiry) runs when the hub starts or stops, and
	// nightly from backup.sh (hub sweep).
	mu     sync.Mutex
	onTime bool
	timer  *time.Timer
	closed bool
}

// OpenStore opens portfolio.db. secure_delete overwrites deleted text on disk instead of
// leaving it in free pages. It is never included in backups: a backup would keep what
// the dead drop promises to delete.
func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=secure_delete(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(dropSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create portfolio schema: %w", err)
	}
	// databases made before pinning existed lack the column
	if _, err := db.Exec(`ALTER TABLE drops ADD COLUMN kept_until INTEGER`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("add kept_until: %w", err)
	}
	// owner-only, as a second wall behind the home folder's own permissions
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		os.Chmod(f, 0o600)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
	return s.db.Close()
}

// Sweep does the deleting now, whatever else is happening, and says how many rows it
// changed.
func (s *Store) Sweep(ctx context.Context, now time.Time) (int64, error) {
	return s.txCount(ctx, now, func(*sql.Tx) error { return nil })
}

// KeepOnTime turns on the deletion timer. Only the running hub does this; tests and the
// one-shot commands do not.
func (s *Store) KeepOnTime() {
	s.mu.Lock()
	s.onTime = true
	s.mu.Unlock()
	s.plan()
}

// NextDue is the moment the next deletion falls due: each condition is the mirror of a
// line in sweep, so a sweep at that moment always removes it.
func (s *Store) NextDue(ctx context.Context) (time.Time, bool, error) {
	g, u := int64(Grace.Seconds()), int64(UnreadTTL.Seconds())
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(t) FROM (
		SELECT MAX(read_at + ?, COALESCE(kept_until, 0)) AS t FROM drops WHERE body IS NOT NULL AND read_at IS NOT NULL
		UNION ALL SELECT collected_at + ? FROM drops WHERE reply IS NOT NULL AND collected_at IS NOT NULL
		UNION ALL SELECT created_at + ? FROM drops WHERE read_at IS NULL
		UNION ALL SELECT replied_at + ? FROM drops WHERE reply IS NOT NULL AND collected_at IS NULL)`, g, g, u, u).Scan(&at)
	if err != nil || !at.Valid {
		return time.Time{}, false, err
	}
	return time.Unix(at.Int64, 0), true, nil
}

func (s *Store) plan() {
	s.mu.Lock()
	on := s.onTime && !s.closed
	s.mu.Unlock()
	if !on {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	at, ok, err := s.NextDue(ctx)
	if err != nil {
		log.Printf("dead drop: plan deletion: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if !ok || s.closed {
		return
	}
	wait := time.Until(at) + time.Second
	if wait < 5*time.Second {
		wait = 5 * time.Second // never a tight loop, whatever the clock says
	}
	s.timer = time.AfterFunc(wait, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := s.Sweep(ctx, time.Now()); err != nil {
			log.Printf("dead drop: timed deletion: %v", err)
		}
	})
}

// NewTicket returns a 26-character ticket (128 random bits) and the hash that is stored.
func NewTicket() (string, []byte, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	t := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	return t, TicketHash(t), nil
}

func TicketHash(ticket string) []byte {
	h := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(ticket))))
	return h[:]
}

// sweep does the deleting the promises above describe. It runs at the start of every
// dead-drop request instead of on a timer, so a sleeping site does nothing.
func (s *Store) sweep(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
	n := now.Unix()
	var changed int64
	grace, unread, tomb := n-int64(Grace.Seconds()), n-int64(UnreadTTL.Seconds()), n-int64(TombstoneTTL.Seconds())
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE drops SET body = NULL WHERE body IS NOT NULL AND read_at <= ? AND COALESCE(kept_until, 0) <= ?`, []any{grace, n}},
		{`UPDATE drops SET reply = NULL WHERE reply IS NOT NULL AND collected_at <= ?`, []any{grace}},
		{`DELETE FROM drops WHERE read_at IS NULL AND created_at <= ?`, []any{unread}},
		{`DELETE FROM drops WHERE reply IS NOT NULL AND collected_at IS NULL AND replied_at <= ?`, []any{unread}},
		{`DELETE FROM drops WHERE COALESCE(collected_at, replied_at, read_at, created_at) <= ?`, []any{tomb}},
	} {
		res, err := tx.ExecContext(ctx, q.sql, q.args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		changed += n
	}
	return changed, nil
}

func (s *Store) tx(ctx context.Context, now time.Time, fn func(*sql.Tx) error) error {
	_, err := s.txCount(ctx, now, fn)
	return err
}

// txCount runs fn after the sweep, in one transaction, and returns how many rows the
// sweep changed.
func (s *Store) txCount(ctx context.Context, now time.Time, fn func(*sql.Tx) error) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	swept, err := s.sweep(ctx, tx, now)
	if err != nil {
		return 0, err
	}
	if err := fn(tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if swept > 0 {
		s.truncateLog(ctx)
	}
	s.plan()
	return swept, nil
}

// truncateLog empties the write-ahead log after a deletion. secure_delete zeroes the page
// in its new version, but older versions of that page, with the text in them, stay in
// portfolio.db-wal until a checkpoint; a snapshot of the folder in between would copy
// them. Best-effort: if a reader is busy, SQLite skips it (busy=1) and the next deletion,
// or closing the database when the site sleeps, finishes the job.
func (s *Store) truncateLog(ctx context.Context) {
	var busy, frames, done int
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done); err != nil {
		log.Printf("dead drop: truncate log: %v", err)
	}
}

// Healthy proves portfolio.db still opens and reads, for the watchdog.
func (s *Store) Healthy(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n)
}

// Put stores a new message under the hash of its ticket.
func (s *Store) Put(ctx context.Context, ticketHash []byte, body string, now time.Time) error {
	return s.tx(ctx, now, func(tx *sql.Tx) error {
		var unread int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drops WHERE read_at IS NULL`).Scan(&unread); err != nil {
			return err
		}
		if unread >= MaxUnread {
			return ErrFull
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drops (ticket_hash, body, created_at) VALUES (?, ?, ?)`,
			ticketHash, body, now.Unix())
		return err
	})
}

// Status is what a ticket holder may learn. Reply is set only while it can be collected.
type Status struct {
	State       string  `json:"state"` // unread, read, replied, collected
	Reply       *string `json:"reply,omitempty"`
	ReadAt      *int64  `json:"read_at,omitempty"`
	RepliedAt   *int64  `json:"replied_at,omitempty"`
	CollectedAt *int64  `json:"collected_at,omitempty"`
}

// Check looks a ticket up. Handing over a reply marks it collected; it stays readable
// for the grace period (in case the answer never arrived) and is deleted after.
func (s *Store) Check(ctx context.Context, ticketHash []byte, now time.Time) (Status, error) {
	var st Status
	err := s.tx(ctx, now, func(tx *sql.Tx) error {
		var id int64
		var readAt, repliedAt, collectedAt sql.NullInt64
		var reply sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT id, read_at, reply, replied_at, collected_at FROM drops WHERE ticket_hash = ?`, ticketHash).
			Scan(&id, &readAt, &reply, &repliedAt, &collectedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		st.ReadAt, st.RepliedAt, st.CollectedAt = ptr(readAt), ptr(repliedAt), ptr(collectedAt)
		switch {
		case !readAt.Valid:
			st.State = "unread"
		case !repliedAt.Valid:
			st.State = "read"
		case !collectedAt.Valid:
			st.State = "replied"
			if _, err := tx.ExecContext(ctx, `UPDATE drops SET collected_at = ? WHERE id = ?`, now.Unix(), id); err != nil {
				return err
			}
			c := now.Unix()
			st.CollectedAt = &c
		default:
			st.State = "collected"
		}
		if reply.Valid {
			st.Reply = &reply.String
		}
		return nil
	})
	return st, err
}

// Summary is one row of my inbox. It never includes the text.
type Summary struct {
	ID        int64  `json:"id"`
	CreatedAt int64  `json:"created_at"`
	State     string `json:"state"`
	Chars     int    `json:"chars,omitempty"`
	KeptUntil *int64 `json:"kept_until,omitempty"` // only while the text is still there
}

func (s *Store) List(ctx context.Context, now time.Time) ([]Summary, error) {
	out := []Summary{}
	err := s.tx(ctx, now, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, created_at, COALESCE(length(body), 0), CASE WHEN body IS NOT NULL THEN kept_until END,
			       CASE WHEN read_at IS NULL THEN 'unread'
			            WHEN replied_at IS NULL THEN 'read'
			            WHEN collected_at IS NULL THEN 'replied'
			            ELSE 'collected' END
			FROM drops ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m Summary
			var kept sql.NullInt64
			if err := rows.Scan(&m.ID, &m.CreatedAt, &m.Chars, &kept, &m.State); err != nil {
				return err
			}
			m.KeptUntil = ptr(kept)
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// Read hands me a message's text and starts its deletion clock. It also says when the
// text will be deleted.
func (s *Store) Read(ctx context.Context, id int64, now time.Time) (string, time.Time, error) {
	var body string
	var gone time.Time
	err := s.tx(ctx, now, func(tx *sql.Tx) error {
		var b sql.NullString
		var readAt, kept sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT body, read_at, kept_until FROM drops WHERE id = ?`, id).Scan(&b, &readAt, &kept)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !b.Valid {
			return ErrGone
		}
		body = b.String
		first := now.Unix()
		if readAt.Valid {
			first = readAt.Int64
		}
		gone = time.Unix(max(first+int64(Grace.Seconds()), kept.Int64), 0)
		_, err = tx.ExecContext(ctx, `UPDATE drops SET read_at = ? WHERE id = ?`, first, id)
		return err
	})
	return body, gone, err
}

// Keep pins a read message so its text lasts KeepFor after the first read instead of
// Grace: time to answer a real lead. It cannot bring back text that is already gone.
func (s *Store) Keep(ctx context.Context, id int64, now time.Time) (time.Time, error) {
	var until int64
	err := s.tx(ctx, now, func(tx *sql.Tx) error {
		var b sql.NullString
		var readAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT body, read_at FROM drops WHERE id = ?`, id).Scan(&b, &readAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case !readAt.Valid:
			return ErrUnread
		case !b.Valid:
			return ErrGone
		}
		until = readAt.Int64 + int64(KeepFor.Seconds())
		_, err = tx.ExecContext(ctx, `UPDATE drops SET kept_until = ? WHERE id = ?`, until, id)
		return err
	})
	return time.Unix(until, 0), err
}

// Reply attaches my answer. It can be changed until the visitor collects it.
func (s *Store) Reply(ctx context.Context, id int64, reply string, now time.Time) error {
	return s.tx(ctx, now, func(tx *sql.Tx) error {
		var readAt, collectedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT read_at, collected_at FROM drops WHERE id = ?`, id).Scan(&readAt, &collectedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case !readAt.Valid:
			return ErrNotRead
		case collectedAt.Valid:
			return ErrTooLate
		}
		_, err = tx.ExecContext(ctx, `UPDATE drops SET reply = ?, replied_at = ? WHERE id = ?`, reply, now.Unix(), id)
		return err
	})
}

// Waiting counts unread messages and uncollected replies, for `wake`.
func (s *Store) Waiting(ctx context.Context, now time.Time) (unread, replies int64, err error) {
	err = s.tx(ctx, now, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(body IS NOT NULL), 0),
			COALESCE(SUM(reply IS NOT NULL), 0) FROM drops`).Scan(&unread, &replies)
	})
	return
}

func ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// CleanText keeps line breaks, drops control characters and invisible formatting,
// trims, and squeezes runs of blank lines. It returns an error outside [min, max] runes.
func CleanText(s string, min, max int) (string, error) {
	if !utf8.ValidString(s) {
		return "", errors.New("that text is not valid UTF-8")
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t' || r == '\u200d': // keep ZWJ so joined emoji survive
			b.WriteRune(r)
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
		default:
			b.WriteRune(r)
		}
	}
	s = strings.TrimSpace(b.String())
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	if n := utf8.RuneCountInString(s); n < min {
		return "", fmt.Errorf("that is too short to send")
	} else if n > max {
		return "", fmt.Errorf("keep it under %d characters (that was %d)", max, n)
	}
	return s, nil
}
