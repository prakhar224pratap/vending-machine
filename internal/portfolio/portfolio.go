// Package portfolio is the backend for prakhar224pratap.github.io ("This terminal is
// watching you"). The page makes no requests on load; every call here starts with the
// visitor typing a command.
package portfolio

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"vending/internal/hub"
)

// HostLogs is said plainly in every answer: the hub's code stores nothing about this
// request, but the platform in front of it keeps an access log the code cannot switch off.
const HostLogs = "Alwaysdata, the host, writes every request to its own access log: your IP address, browser and the path you asked for. This code cannot read or switch off that log."

// Holding is one kind of visitor data the hub keeps somewhere.
type Holding struct {
	What string `json:"what"`
	Rows int64  `json:"rows"`
	Kept string `json:"kept"`
}

type Config struct {
	Hub      *hub.Hub
	Holdings func(ctx context.Context, now time.Time) ([]Holding, error)
	Files    []string // database files whose size `wake` reports
	Now      func() time.Time

	TrustProxy  bool   // read the visitor IP from X-Real-IP (Alwaysdata's proxy)
	Secret      []byte // signs form tokens and salts visitor hashes
	AdminSecret string // Bearer token for /admin; empty turns admin routes off
	InboxKey    string // opens only the dead drop's admin routes, for the phone inbox
	InboxURL    string // where a tapped notification leads (the inbox page)
	Drops       *Store // the dead drop; nil leaves it out
	// Push tells my phone a drop arrived, with a link to tap. It never sees the text.
	Push func(title, msg, click string)
}

type Server struct {
	cfg  Config
	pair pairing
}

func NewServer(cfg Config) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{cfg: cfg}
}

func (s *Server) Register(mux *http.ServeMux, prefix string) {
	mux.HandleFunc("GET "+prefix+"/wake", s.handleWake)
	s.registerDrop(mux, prefix)
}

// A request that arrives this soon after the process started is the one that woke it:
// Alwaysdata starts a sleeping site on the first request and hands that request over.
const wokeWindow = 5 * time.Second

type fileSize struct {
	File  string `json:"file"`
	Bytes int64  `json:"bytes"`
}

func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	life, err := s.cfg.Hub.Life(r.Context(), now)
	if err != nil {
		fail(w, err)
		return
	}
	holdings := []Holding{{
		What: "rate-limit marks, each a scrambled daily code and a time",
		Rows: int64(life.RateLimitRow),
		Kept: "gone within 24 hours",
	}}
	if s.cfg.Holdings != nil {
		more, err := s.cfg.Holdings(r.Context(), now)
		if err != nil {
			fail(w, err)
			return
		}
		holdings = append(holdings, more...)
	}
	if s.cfg.Drops != nil {
		unread, replies, err := s.cfg.Drops.Waiting(r.Context(), now)
		if err != nil {
			fail(w, err)
			return
		}
		holdings = append(holdings,
			Holding{What: "messages waiting for me to read them", Rows: unread, Kept: "deleted 10 min after I read them, or after 14 days"},
			Holding{What: "my replies waiting to be collected", Rows: replies, Kept: "deleted 10 min after collection, or after 14 days"})
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	var disk []fileSize
	for _, f := range s.cfg.Files {
		var n int64
		for _, suffix := range []string{"", "-wal"} {
			if st, err := os.Stat(f + suffix); err == nil {
				n += st.Size()
			}
		}
		disk = append(disk, fileSize{File: baseName(f), Bytes: n})
	}

	awake := now.Sub(life.BootedAt)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{
		"woke_me":             awake < wokeWindow,
		"awake_s":             int64(awake.Seconds()),
		"requests_since_boot": life.Requests,
		"boot":                life.Boot,
		"wakes_30d":           life.WakesByDay,
		"memory":              map[string]uint64{"heap_bytes": mem.HeapAlloc, "from_os_bytes": mem.Sys},
		"disk":                disk,
		"visitor_data":        holdings,
		"this_request":        "stored nothing",
		"your_request":        knock(r, s.cfg.TrustProxy),
		"host_logs":           HostLogs,
	})
}

func baseName(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	log.Printf("portfolio: %v", err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	w.Write([]byte(`{"error":"something went wrong on the server"}` + "\n"))
}

// knock is what any server learns from a request before a single line of page script
// runs. It is handed back to the visitor and not kept.
func knock(r *http.Request, trustProxy bool) map[string]any {
	hints := map[string]string{}
	for _, h := range []string{"Sec-CH-UA", "Sec-CH-UA-Mobile", "Sec-CH-UA-Platform"} {
		if v := r.Header.Get(h); v != "" {
			hints[strings.ToLower(h)] = v
		}
	}
	var names []string
	for k := range r.Header {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	return map[string]any{
		"ip":              hub.ClientIP(r, trustProxy),
		"user_agent":      r.Header.Get("User-Agent"),
		"accept_language": r.Header.Get("Accept-Language"),
		"client_hints":    hints,
		"privacy_signal":  r.Header.Get("Sec-GPC") == "1" || r.Header.Get("DNT") == "1",
		"header_names":    names,
	}
}
