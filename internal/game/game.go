// Package game stores the laps of Sunset Apex, a small pseudo-3D racer on GitHub Pages
// (prakhar224pratap.github.io/sunset-apex). Players race ghosts: the recorded path of a
// lap, sampled ten times a second. The hub keeps the 50 fastest laps per track, each with
// three initials, the car, the time and the ghost. Nothing else about the player.
//
// A replay is checked before it is kept: the samples must match the lap time, move
// forward at a speed the car can reach, and cover the whole track. That stops typos and
// lazy cheats, not a determined one; it is a toy leaderboard.
package game

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Track lengths in road units, and each car's top speed and acceleration in units a second
// (and a second squared). They must match js/track.js and js/config.js in the game; its
// test/lap.test.js checks they agree.
var Tracks = map[string]int{
	"sunset-coast": 520000,
	"neon-coast":   560000,
}

type Car struct{ Top, Accel float64 }

var Cars = map[string]Car{
	"hatch": {Top: 11000, Accel: 2600},
	"rally": {Top: 12000, Accel: 3000},
	"gt":    {Top: 13000, Accel: 3300},
	"aero":  {Top: 14000, Accel: 3700},
}

const (
	Keep        = 50 // laps kept per track
	BoardSize   = 10
	SampleHz    = 10
	MaxLapMs    = 5 * 60 * 1000
	MaxSamples  = MaxLapMs / 1000 * SampleHz
	sampleSlack = 5    // samples either way, for the frame the lap ended in
	speedSlack  = 1.15 // frames are uneven; a sample may cover a little more than 0.1 s
)

var initialsRe = regexp.MustCompile(`^[A-Z]{3}$`)

// three letters leave little room for abuse, but not none
var blocked = map[string]bool{}

func init() {
	for _, w := range strings.Fields("ASS CUM DIK DIC FAG FCK FUC FUK FUQ GAY JEW KKK KYS NIG NGR PIS POO SEX SHT TIT VAG WTF XXX COC COK HOE NAZ") {
		blocked[w] = true
	}
}

// Sample is one tenth of a second of a lap: distance along the track, lane position
// (-1 and 1 are the road's edges) and steering (-1, 0 or 1).
type Sample [3]float64

type Lap struct {
	Track    string   `json:"track"`
	Car      string   `json:"car"`
	Initials string   `json:"initials"`
	LapMs    int      `json:"lap_ms"`
	Ghost    []Sample `json:"ghost"`
}

var (
	ErrTrack    = errors.New("unknown track")
	ErrCar      = errors.New("unknown car")
	ErrInitials = errors.New("initials are three letters, A to Z")
	ErrReplay   = errors.New("that replay does not add up")
	ErrNotFound = errors.New("no such lap")
)

// Check says whether a lap is one this game could have produced.
func (l *Lap) Check() error {
	length, ok := Tracks[l.Track]
	if !ok {
		return ErrTrack
	}
	car, ok := Cars[l.Car]
	if !ok {
		return ErrCar
	}
	top := car.Top
	l.Initials = strings.ToUpper(strings.TrimSpace(l.Initials))
	if !initialsRe.MatchString(l.Initials) || blocked[l.Initials] {
		return ErrInitials
	}
	fastest := int(float64(length) / top * 1000 * 0.99) // flat out all lap, less 1% for rounding
	if l.LapMs < fastest || l.LapMs > MaxLapMs {
		return fmt.Errorf("%w: %d ms is not a possible lap here", ErrReplay, l.LapMs)
	}
	want := l.LapMs * SampleHz / 1000
	if n := len(l.Ghost); n < want-sampleSlack || n > want+sampleSlack {
		return fmt.Errorf("%w: %d samples for %d ms", ErrReplay, n, l.LapMs)
	}
	step := top / SampleHz * speedSlack
	// from one tenth of a second to the next, a step can grow by what the engine adds in a
	// tenth (accel / 100 units), plus slack for uneven frames and 3 units for rounding
	growth := car.Accel/SampleHz/SampleHz*speedSlack + 3
	for i, s := range l.Ghost {
		if s[0] < 0 || s[0] > float64(length) || s[1] < -2.5 || s[1] > 2.5 || (s[2] != -1 && s[2] != 0 && s[2] != 1) {
			return fmt.Errorf("%w: sample %d is off the track", ErrReplay, i)
		}
		if i > 0 {
			dz := s[0] - l.Ghost[i-1][0]
			if dz < 0 || dz > step {
				return fmt.Errorf("%w: sample %d moves %.0f units", ErrReplay, i, dz)
			}
			if i > 1 && dz-(l.Ghost[i-1][0]-l.Ghost[i-2][0]) > growth {
				return fmt.Errorf("%w: sample %d speeds up faster than the car can", ErrReplay, i)
			}
		}
	}
	if first, last := l.Ghost[0][0], l.Ghost[len(l.Ghost)-1][0]; first > step || last < float64(length)-2*step {
		return fmt.Errorf("%w: it does not cover the whole track", ErrReplay)
	}
	return nil
}

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS laps (
			id         INTEGER PRIMARY KEY,
			track      TEXT    NOT NULL,
			car        TEXT    NOT NULL,
			initials   TEXT    NOT NULL,
			lap_ms     INTEGER NOT NULL,
			ghost      TEXT    NOT NULL,
			created_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS laps_by_time ON laps(track, lap_ms, id);`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create game schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Healthy proves game.db still opens and reads, for the watchdog.
func (s *Store) Healthy(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n)
}

// Add keeps a checked lap and trims the track to its fastest 50. It returns the lap's
// rank (1 is fastest), or 0 if it was too slow to keep.
func (s *Store) Add(ctx context.Context, l Lap, now time.Time) (id int64, rank int, err error) {
	ghost, err := json.Marshal(l.Ghost)
	if err != nil {
		return 0, 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO laps (track, car, initials, lap_ms, ghost, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		l.Track, l.Car, l.Initials, l.LapMs, string(ghost), now.Unix())
	if err != nil {
		return 0, 0, err
	}
	id, _ = res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `DELETE FROM laps WHERE track = ? AND id NOT IN (
		SELECT id FROM laps WHERE track = ? ORDER BY lap_ms, id LIMIT ?)`, l.Track, l.Track, Keep); err != nil {
		return 0, 0, err
	}
	var kept int
	tx.QueryRowContext(ctx, `SELECT count(*) FROM laps WHERE id = ?`, id).Scan(&kept)
	if kept == 1 {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM laps WHERE track = ? AND (lap_ms < ? OR (lap_ms = ? AND id <= ?))`,
			l.Track, l.LapMs, l.LapMs, id).Scan(&rank); err != nil {
			return 0, 0, err
		}
	} else {
		id = 0
	}
	return id, rank, tx.Commit()
}

type Entry struct {
	ID       int64  `json:"id"`
	Rank     int    `json:"rank"`
	Initials string `json:"initials"`
	Car      string `json:"car"`
	LapMs    int    `json:"lap_ms"`
}

// Board lists a track's fastest laps, and how many it keeps in all.
func (s *Store) Board(ctx context.Context, track string, n int) ([]Entry, int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, initials, car, lap_ms FROM laps WHERE track = ? ORDER BY lap_ms, id LIMIT ?`, track, n)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		e := Entry{Rank: len(out) + 1}
		if err := rows.Scan(&e.ID, &e.Initials, &e.Car, &e.LapMs); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM laps WHERE track = ?`, track).Scan(&total); err != nil {
		return nil, 0, err
	}
	return out, total, rows.Err()
}

// Fastest returns each car's fastest lap on a track, with its rank among all the track's
// laps, so the game can offer a ghost in the car you drive.
func (s *Store) Fastest(ctx context.Context, track string) (map[string]Entry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.id, l.initials, l.car, l.lap_ms,
		       (SELECT count(*) FROM laps f WHERE f.track = l.track AND (f.lap_ms < l.lap_ms OR (f.lap_ms = l.lap_ms AND f.id <= l.id)))
		FROM laps l
		WHERE l.track = ? AND l.id = (SELECT id FROM laps c WHERE c.track = l.track AND c.car = l.car ORDER BY lap_ms, id LIMIT 1)`, track)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Entry{}
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Initials, &e.Car, &e.LapMs, &e.Rank); err != nil {
			return nil, err
		}
		out[e.Car] = e
	}
	return out, rows.Err()
}

// Ghost returns one lap with its replay.
func (s *Store) Ghost(ctx context.Context, id int64) (Entry, json.RawMessage, string, error) {
	var e Entry
	var ghost, track string
	err := s.db.QueryRowContext(ctx, `SELECT id, initials, car, lap_ms, ghost, track FROM laps WHERE id = ?`, id).
		Scan(&e.ID, &e.Initials, &e.Car, &e.LapMs, &ghost, &track)
	if errors.Is(err, sql.ErrNoRows) {
		return e, nil, "", ErrNotFound
	}
	return e, json.RawMessage(ghost), track, err
}

// Count is what wake shows visitors the hub keeps.
func (s *Store) Count(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM laps`).Scan(&n)
	return n, err
}

// Backup writes a checked copy to dst, the same way vending.Store.Backup does.
func (s *Store) Backup(ctx context.Context, dst string) error {
	tmp := dst + ".tmp"
	os.Remove(tmp)
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	check, err := sql.Open("sqlite", "file:"+tmp+"?mode=ro")
	if err != nil {
		os.Remove(tmp)
		return err
	}
	var res string
	err = check.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&res)
	check.Close()
	if err != nil || res != "ok" {
		os.Remove(tmp)
		return fmt.Errorf("the copy failed its check, so it was removed: %v %s", err, res)
	}
	return os.Rename(tmp, dst)
}
