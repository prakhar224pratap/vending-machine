// Command hub is a small API hub for GitHub Pages projects, built to run as one
// Alwaysdata site. Each project mounts its routes under its own path prefix.
//
//	hub                      serve (IP/PORT from the environment, as Alwaysdata sets them)
//	hub seed <file.json>     add house entries to the vending machine (safe to re-run)
//	hub backup <dir>         write a dated, consistent copy of each database into dir
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"vending/internal/game"
	"vending/internal/hub"
	"vending/internal/portfolio"
	"vending/internal/vending"
	"vending/internal/watchdog"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	dataDir := env("DATA_DIR", "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	store, err := vending.Open(filepath.Join(dataDir, "vending.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	if len(args) > 0 {
		switch args[0] {
		case "seed":
			return seed(store, args[1:])
		case "backup":
			return backup(store, filepath.Join(dataDir, "game.db"), args[1:])
		case "sweep":
			return sweepDrops(filepath.Join(dataDir, "portfolio.db"))
		case "ping-phone":
			return pingPhone(dataDir)
		default:
			return fmt.Errorf("unknown command %q (want: seed, backup, sweep, ping-phone, or nothing to serve)", args[0])
		}
	}
	return serve(store, dataDir)
}

func serve(store *vending.Store, dataDir string) error {
	secret, err := loadSecret(dataDir)
	if err != nil {
		return err
	}
	hubPath := filepath.Join(dataDir, "hub.db")
	h, err := hub.Open(hubPath)
	if err != nil {
		return err
	}
	defer h.Close()
	if err := h.Start(context.Background(), time.Now()); err != nil {
		return err
	}

	cfg := vending.DefaultConfig()
	cfg.Secret = secret
	cfg.Limits = h
	// Prefer the file: Alwaysdata writes a site's environment, secrets included, into its
	// site log every time the site starts.
	cfg.AdminSecret = os.Getenv("ADMIN_SECRET")
	if b, err := os.ReadFile(filepath.Join(dataDir, "admin-secret")); err == nil {
		cfg.AdminSecret = strings.TrimSpace(string(b))
	}
	cfg.ModerationMode = env("MODERATION_MODE", "live")
	if cfg.ModerationMode != "live" && cfg.ModerationMode != "queue" {
		return fmt.Errorf("MODERATION_MODE must be live or queue, got %q", cfg.ModerationMode)
	}
	cfg.TrustProxy = env("TRUST_PROXY", "true") == "true"
	if v := os.Getenv("SWAPS_PER_HOUR"); v != "" {
		if cfg.SwapsPerHour, err = strconv.Atoi(v); err != nil || cfg.SwapsPerHour < 1 {
			return fmt.Errorf("SWAPS_PER_HOUR must be a positive number")
		}
	}
	if cfg.AdminSecret != "" && len(cfg.AdminSecret) < 24 {
		return errors.New("ADMIN_SECRET must be at least 24 characters")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", index)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}` + "\n"))
	})
	vending.NewServer(store, cfg).Register(mux, "/vending")
	gamePath := filepath.Join(dataDir, "game.db")
	laps, err := game.Open(gamePath)
	if err != nil {
		return err
	}
	defer laps.Close()
	game.NewServer(game.Config{Store: laps, Hub: h, Secret: secret, TrustProxy: cfg.TrustProxy}).Register(mux, "/game")
	portPath := filepath.Join(dataDir, "portfolio.db")
	drops, err := portfolio.OpenStore(portPath)
	if err != nil {
		return err
	}
	defer drops.Close()
	// whatever fell due while the site slept goes first; from now on, deletions run on time
	if _, err := drops.Sweep(context.Background(), time.Now()); err != nil {
		log.Printf("dead drop: sweep on start: %v", err)
	}
	drops.KeepOnTime()
	// the watchdog's probe (a Convex cron reads it); see internal/watchdog
	absData, _ := filepath.Abs(dataDir)
	home := os.Getenv("HOME")
	if home == "" {
		home = filepath.Dir(filepath.Dir(absData))
	}
	mux.Handle("GET /watchdog", &watchdog.Probe{
		Home:      home,
		BackupDir: filepath.Join(filepath.Dir(absData), "backups"),
		Booted:    time.Now(),
		Sweep:     drops.Sweep,
		DBs: map[string]func(context.Context) error{
			"vending": store.Healthy, "portfolio": drops.Healthy, "hub": h.Healthy, "game": laps.Healthy,
		},
	})
	portfolio.NewServer(portfolio.Config{
		Hub:         h,
		Files:       []string{hubPath, filepath.Join(dataDir, "vending.db"), portPath, gamePath},
		Secret:      secret,
		AdminSecret: cfg.AdminSecret,
		TrustProxy:  cfg.TrustProxy,
		Drops:       drops,
		InboxKey:    readSecretFile(dataDir, "inbox-key"),
		InboxURL:    env("PUBLIC_URL", "https://prakhar.alwaysdata.net") + "/portfolio/inbox",
		Push:        phonePush(dataDir),
		Holdings: func(ctx context.Context, _ time.Time) ([]portfolio.Holding, error) {
			v, err := store.Holdings(ctx)
			if err != nil {
				return nil, err
			}
			n, err := laps.Count(ctx)
			return []portfolio.Holding{
				{What: "vending slips people fed in, with a scrambled daily code", Rows: v.Slips, Kept: "until I hide them"},
				{What: "vending reports, with a scrambled daily code", Rows: v.Reports, Kept: "kept with the slip"},
				{What: "racing laps: three initials, a car, a time and the lap's path", Rows: n, Kept: "while among the 50 fastest on their track"},
			}, err
		},
	}).Register(mux, "/portfolio")
	// Future projects: mount them here under their own prefix.

	upgrade := watchBinary()
	origins := splitList(env("ALLOWED_ORIGINS", "http://localhost:8000,http://127.0.0.1:8000"))
	addr := net.JoinHostPort(env("IP", "127.0.0.1"), env("PORT", "8080"))
	srv := &http.Server{
		Addr:              addr,
		Handler:           quietProbe(h.Track, upgrade.wrap(logRequests(cors(origins, mux)))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("hub listening on %s (moderation: %s, admin: %v, origins: %s)",
		addr, cfg.ModerationMode, cfg.AdminSecret != "", strings.Join(origins, " "))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	case <-upgrade.changed:
		// deploy.sh replaced the binary. From SSH we cannot signal this process (Alwaysdata
		// keeps site processes apart), so it exits by itself and the next request starts
		// the new binary.
		log.Print("a new binary was installed; restarting")
	}
	// Alwaysdata sends SIGTERM and waits 30 s before SIGKILL.
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log.Print("shutting down")
	err = srv.Shutdown(shutdown)
	if _, serr := drops.Sweep(shutdown, time.Now()); serr != nil {
		log.Printf("dead drop: sweep on stop: %v", serr)
	}
	if serr := h.Stop(context.Background(), time.Now()); serr != nil {
		log.Printf("record stop: %v", serr)
	}
	return err
}

// loadSecret keeps one random secret in the data dir so form tokens and daily visitor
// hashes survive restarts (Alwaysdata stops idle sites). HUB_SECRET overrides it.
func loadSecret(dataDir string) ([]byte, error) {
	if s := os.Getenv("HUB_SECRET"); s != "" {
		return []byte(s), nil
	}
	path := filepath.Join(dataDir, "secret")
	if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
		return b, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, os.WriteFile(path, b, 0o600)
}

func seed(store *vending.Store, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: hub seed <file.json>")
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	var entries []vending.SeedEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	for i, e := range entries {
		body, tag, err := vending.ValidateEntry(e.Category, e.Body, e.AuthorTag)
		if err != nil {
			return fmt.Errorf("seed #%d (%q): %w", i+1, e.Body, err)
		}
		entries[i].Body, entries[i].AuthorTag = body, tag
	}
	added, err := store.Seed(context.Background(), entries, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("added %d of %d seed entries (the rest were already there)\n", added, len(entries))
	return nil
}

// backup copies the databases worth keeping: vending.db and game.db. Not portfolio.db (the
// dead drop promises to delete) and not hub.db (rate limits, gone in a day anyway).
func backup(store *vending.Store, gamePath string, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: hub backup <dir>")
	}
	if err := os.MkdirAll(args[0], 0o700); err != nil {
		return err
	}
	stamp := time.Now().In(vending.IST).Format("2006-01-02-150405")
	dst := filepath.Join(args[0], "vending-"+stamp+".db")
	if err := store.Backup(context.Background(), dst); err != nil {
		return err
	}
	fmt.Println("backed up to", dst)
	laps, err := game.Open(gamePath)
	if err != nil {
		return err
	}
	defer laps.Close()
	dst = filepath.Join(args[0], "game-"+stamp+".db")
	if err := laps.Backup(context.Background(), dst); err != nil {
		return err
	}
	fmt.Println("backed up to", dst)
	return nil
}

// quietProbe leaves the watchdog's probe out of the request counts and idle time that
// wake shows visitors: those should describe people, not a monitor. The probe still wakes
// the site (that is the point: it tests the cold start) and still lets a new binary in.
func quietProbe(track func(http.Handler) http.Handler, next http.Handler) http.Handler {
	tracked := track(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watchdog" {
			next.ServeHTTP(w, r)
			return
		}
		tracked.ServeHTTP(w, r)
	})
}

// pingPhone sends one test push the way a dead-drop notification goes (through the relay
// on Convex when one is set up). A weekly Scheduled task runs it, so the whole chain
// Alwaysdata -> relay -> ntfy -> phone is proven; a failure exits non-zero and Alwaysdata
// mails the error.
func pingPhone(dataDir string) error {
	send := phoneSender(dataDir)
	if send == nil {
		return errors.New("no phone push is set up in " + dataDir)
	}
	if err := send("Weekly test from the hub", "Alwaysdata can still reach your phone. Nothing to do.", ""); err != nil {
		return err
	}
	fmt.Println("test push sent")
	return nil
}

// sweepDrops runs the dead drop's deletions once and exits. backup.sh calls it nightly, for
// whatever falls due while the site sleeps (a pinned message, the 14-day expiry).
func sweepDrops(path string) error {
	drops, err := portfolio.OpenStore(path)
	if err != nil {
		return err
	}
	defer drops.Close()
	n, err := drops.Sweep(context.Background(), time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("dead drop swept (%d changed)\n", n)
	return nil
}

// cors lets the listed GitHub Pages origins call the API from the browser.
func cors(origins []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		allowed := origin != "" && slices.Contains(origins, origin)
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if allowed {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
				w.Header().Set("Access-Control-Max-Age", "86400")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// logRequests logs method, path, status and duration. No IPs or bodies.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
	})
}

func index(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>API hub</title>
<body style="font:16px/1.5 ui-monospace,monospace;max-width:36rem;margin:3rem auto;padding:0 1rem">
<h1 style="font-size:1.2rem">API hub</h1>
<p>Small backend for a few personal projects. Nothing to see here.</p>
<ul><li><code>/vending</code>: Give One, Get One vending machine</li><li><code>/portfolio</code>: prakhar224pratap.github.io</li><li><code>/healthz</code>: status</li></ul>
</body>`)
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimRight(strings.TrimSpace(p), "/"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// binaryWatch notices when the hub's own executable is replaced on disk. It checks at most
// every 15 s, only after serving a request, so an idle site does no work at all.
type binaryWatch struct {
	path    string
	orig    os.FileInfo
	next    atomic.Int64
	fired   atomic.Bool
	changed chan struct{}
}

func watchBinary() *binaryWatch {
	b := &binaryWatch{changed: make(chan struct{})}
	if p, err := os.Executable(); err == nil {
		if fi, err := os.Stat(p); err == nil {
			b.path, b.orig = p, fi
		}
	}
	return b
}

func (b *binaryWatch) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		now := time.Now().Unix()
		if b.orig == nil || now < b.next.Load() {
			return
		}
		b.next.Store(now + 15)
		if fi, err := os.Stat(b.path); err == nil && !os.SameFile(fi, b.orig) && b.fired.CompareAndSwap(false, true) {
			close(b.changed)
		}
	})
}

// phonePush returns a function that pings my phone, or nil if nothing is set up.
//
// ntfy.sh refuses anonymous pushes from Alwaysdata's shared IP (429), so the preferred
// route is DATA_DIR/push-relay: two lines, the URL of the relay in my Convex app and its
// Bearer secret. Convex forwards to a topic only it knows. Failing that, DATA_DIR/ntfy-topic
// (plus an optional DATA_DIR/ntfy-token) pushes to ntfy.sh directly. These are files
// (mode 600), not environment variables, because Alwaysdata copies a site's environment
// into its site log.
func phonePush(dataDir string) func(title, msg, click string) {
	send := phoneSender(dataDir)
	if send == nil {
		return nil
	}
	return func(title, msg, click string) {
		if err := send(title, msg, click); err != nil {
			log.Printf("%v; the message is still in the drop", err)
		}
	}
}

// phoneSender returns a function that pings my phone, trying twice, or nil if nothing is
// set up.
func phoneSender(dataDir string) func(title, msg, click string) error {
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dataDir, name))
		return strings.TrimSpace(string(b))
	}
	var build func(title, msg, click string) (*http.Request, error)
	if relay := strings.Fields(read("push-relay")); len(relay) == 2 {
		url, secret := relay[0], relay[1]
		build = func(title, msg, click string) (*http.Request, error) {
			body, _ := json.Marshal(map[string]string{"title": title, "message": msg, "click": click})
			req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+secret)
				req.Header.Set("Content-Type", "application/json")
			}
			return req, err
		}
	} else if topic := read("ntfy-topic"); topic != "" {
		token := read("ntfy-token")
		build = func(title, msg, click string) (*http.Request, error) {
			req, err := http.NewRequest(http.MethodPost, "https://ntfy.sh/"+topic, strings.NewReader(msg))
			if err == nil {
				req.Header.Set("Title", title)
				if click != "" {
					req.Header.Set("Click", click)
				}
				req.Header.Set("Tags", "envelope")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
			}
			return req, err
		}
	} else {
		return nil
	}

	client := &http.Client{Timeout: 15 * time.Second}
	send := func(title, msg, click string) (int, error) {
		req, err := build(title, msg, click)
		if err != nil {
			return 0, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	return func(title, msg, click string) error {
		for attempt := 1; ; attempt++ {
			status, err := send(title, msg, click)
			if err == nil && status < 300 {
				return nil
			}
			if attempt == 2 {
				return fmt.Errorf("phone push failed twice (status %d, %v)", status, err)
			}
			time.Sleep(20 * time.Second)
		}
	}
}

// readSecretFile returns the trimmed contents of DATA_DIR/name, or "" if it is missing.
func readSecretFile(dataDir, name string) string {
	b, err := os.ReadFile(filepath.Join(dataDir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
