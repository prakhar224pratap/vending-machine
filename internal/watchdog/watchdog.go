// Package watchdog answers GET /watchdog: one cheap report a monitor elsewhere (a Convex
// cron) reads to know the hub is alive, its databases open, the dead drop has deleted
// what fell due, the account is not filling up and last night's backup happened.
//
// It needs no secret: it shows only sizes, ages and "ok", and the one thing it does, the
// dead drop's sweep, already runs on every public dead-drop request. A report is cached
// for a minute so a scanner cannot make it walk the disk over and over.
package watchdog

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// CacheFor is how long one report is served before the next request builds a new one.
const CacheFor = time.Minute

type Probe struct {
	Home      string                                              // the account's home folder: its total is what the disk quota counts
	BackupDir string                                              // where backup.sh writes vending-*.db
	DBs       map[string]func(context.Context) error              // name -> a read that fails if the database does
	Sweep     func(context.Context, time.Time) (int64, error)     // the dead drop's deletions
	Booted    time.Time                                           // when this process started
	Now       func() time.Time

	mu     sync.Mutex
	cached []byte
	status int
	at     time.Time
}

type Backup struct {
	Name  string `json:"name"`
	AgeS  int64  `json:"age_s"`
	Bytes int64  `json:"bytes"`
}

type Report struct {
	OK        bool              `json:"ok"`
	At        int64             `json:"at"`
	UpS       int64             `json:"up_s"`      // how long this process has been running: small after a cold start
	MemBytes  uint64            `json:"mem_bytes"` // memory the Go runtime took from the OS
	DiskBytes int64             `json:"disk_bytes"`
	Files     int               `json:"files"`
	DBs       map[string]string `json:"dbs"`   // "ok", or what went wrong
	Swept     int64             `json:"swept"` // rows the dead drop changed just now
	SweepErr  string            `json:"sweep_error,omitempty"`
	Backup    *Backup           `json:"backup"` // the newest verified backup, or null
}

func (p *Probe) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Probe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if p.cached == nil || p.now().Sub(p.at) >= CacheFor {
		rep := p.Build(r.Context())
		p.cached, _ = json.Marshal(rep)
		p.status = http.StatusOK
		if !rep.OK {
			p.status = http.StatusServiceUnavailable
		}
		p.at = p.now()
	}
	body, status := p.cached, p.status
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

// Build makes a fresh report.
func (p *Probe) Build(ctx context.Context) Report {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := p.now()
	rep := Report{OK: true, At: now.Unix(), UpS: int64(now.Sub(p.Booted).Seconds()), DBs: map[string]string{}}

	if p.Sweep != nil {
		n, err := p.Sweep(ctx, now)
		rep.Swept = n
		if err != nil {
			rep.SweepErr, rep.OK = err.Error(), false
		}
	}
	for name, check := range p.DBs {
		rep.DBs[name] = "ok"
		if err := check(ctx); err != nil {
			rep.DBs[name], rep.OK = err.Error(), false
		}
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	rep.MemBytes = mem.Sys
	rep.DiskBytes, rep.Files = folderSize(p.Home)
	rep.Backup = newestBackup(p.BackupDir, now)
	return rep
}

// folderSize adds up the files under root. WalkDir does not follow symlinks, so Alwaysdata's
// own snapshots (~/admin/backup links to another server) are not counted; nor does the
// quota count them. Folders it may not read are skipped.
func folderSize(root string) (int64, int) {
	var total int64
	var files int
	if root == "" {
		return 0, 0
	}
	filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
				files++
			}
		}
		return nil
	})
	return total, files
}

// newestBackup finds the latest vending-*.db, ignoring .tmp copies still being checked.
func newestBackup(dir string, now time.Time) *Backup {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); e.Type().IsRegular() && strings.HasPrefix(n, "vending-") && strings.HasSuffix(n, ".db") {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil
	}
	// newest by modification time, not by name: the name's clock is IST, the server's is not
	sort.Slice(names, func(i, j int) bool { return mtime(dir, names[i]).After(mtime(dir, names[j])) })
	fi, err := os.Stat(filepath.Join(dir, names[0]))
	if err != nil {
		return nil
	}
	return &Backup{Name: names[0], AgeS: int64(now.Sub(fi.ModTime()).Seconds()), Bytes: fi.Size()}
}

func mtime(dir, name string) time.Time {
	fi, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
