package watchdog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReportAndCache(t *testing.T) {
	home := t.TempDir()
	backups := filepath.Join(home, "vending", "backups")
	os.MkdirAll(backups, 0o700)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	write := func(name string, size int, age time.Duration) {
		p := filepath.Join(backups, name)
		os.WriteFile(p, make([]byte, size), 0o600)
		os.Chtimes(p, now.Add(-age), now.Add(-age))
	}
	write("vending-2026-12-12-030000.db", 300, 31*time.Hour)
	write("vending-2026-12-13-030000.db", 500, 7*time.Hour)
	write("vending-2026-12-13-090000.db.tmp", 100, time.Hour) // a copy still being checked
	os.WriteFile(filepath.Join(home, "notes.log"), make([]byte, 100), 0o600)
	os.Symlink("/", filepath.Join(home, "snapshots")) // never followed

	sweeps := 0
	clock := now
	p := &Probe{
		Home: home, BackupDir: backups, Booted: now.Add(-90 * time.Second), Now: func() time.Time { return clock },
		DBs:   map[string]func(context.Context) error{"vending": func(context.Context) error { return nil }},
		Sweep: func(context.Context, time.Time) (int64, error) { sweeps++; return 2, nil },
	}
	get := func() (int, Report) {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest("GET", "/watchdog", nil))
		var r Report
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return rec.Code, r
	}

	code, r := get()
	if code != 200 || !r.OK || r.UpS != 90 || r.Swept != 2 || r.DBs["vending"] != "ok" || r.MemBytes == 0 {
		t.Fatalf("report: %d %+v", code, r)
	}
	if r.Backup == nil || r.Backup.Name != "vending-2026-12-13-030000.db" || r.Backup.AgeS != 7*3600 || r.Backup.Bytes != 500 {
		t.Fatalf("newest verified backup, ignoring .tmp: %+v", r.Backup)
	}
	if r.DiskBytes != 300+500+100+100 || r.Files != 4 {
		t.Fatalf("disk: %d bytes in %d files (the symlink must not be followed)", r.DiskBytes, r.Files)
	}

	clock = clock.Add(30 * time.Second)
	get()
	if sweeps != 1 {
		t.Fatalf("within a minute the cached report is served: %d sweeps", sweeps)
	}
	clock = clock.Add(CacheFor)
	get()
	if sweeps != 2 {
		t.Fatalf("after a minute a new report is built: %d sweeps", sweeps)
	}
}

func TestBrokenDatabaseOrNoBackup(t *testing.T) {
	p := &Probe{
		Home: t.TempDir(), BackupDir: filepath.Join(t.TempDir(), "missing"), Booted: time.Now(),
		DBs: map[string]func(context.Context) error{
			"vending":   func(context.Context) error { return nil },
			"portfolio": func(context.Context) error { return errors.New("database disk image is malformed") },
		},
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/watchdog", nil))
	var r Report
	json.Unmarshal(rec.Body.Bytes(), &r)
	if rec.Code != http.StatusServiceUnavailable || r.OK || r.DBs["portfolio"] != "database disk image is malformed" || r.DBs["vending"] != "ok" {
		t.Fatalf("a broken database: %d %+v", rec.Code, r)
	}
	if r.Backup != nil {
		t.Fatalf("no backups folder means no backup: %+v", r.Backup)
	}
}
