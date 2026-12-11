package vending

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"vending/internal/hub"
)

type Config struct {
	Secret          []byte        // signs form tokens and salts visitor hashes
	AdminSecret     string        // Bearer token for /admin; empty disables admin routes
	ModerationMode  string        // "live" or "queue"
	ReportThreshold int           // distinct reporters (per day) that flag an entry
	SwapsPerHour    int           // per visitor
	ReportsPerHour  int           // per visitor
	MinFormAge      time.Duration // reject submissions faster than this after page load
	TrustProxy      bool          // read the visitor IP from X-Forwarded-For
	Limits          *hub.Hub      // rate limits kept in SQLite, so a nap does not reset them
	Now             func() time.Time
}

func DefaultConfig() Config {
	return Config{
		ModerationMode:  "live",
		ReportThreshold: 3,
		SwapsPerHour:    5,
		ReportsPerHour:  20,
		MinFormAge:      1500 * time.Millisecond,
		TrustProxy:      true,
		Now:             time.Now,
	}
}

type Server struct {
	store *Store
	cfg   Config

	statsMu sync.Mutex
	stats   Stats
	statsAt time.Time
}

func NewServer(store *Store, cfg Config) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{store: store, cfg: cfg}
}

// Register mounts the vending routes under prefix (e.g. "/vending").
func (s *Server) Register(mux *http.ServeMux, prefix string) {
	mux.HandleFunc("GET "+prefix+"/stats", s.handleStats)
	mux.HandleFunc("POST "+prefix+"/swap", s.handleSwap)
	mux.HandleFunc("POST "+prefix+"/report", s.handleReport)
	mux.HandleFunc("GET "+prefix+"/admin/flagged", s.admin(s.handleQueue))
	mux.HandleFunc("POST "+prefix+"/admin/restore/{id}", s.admin(s.handleRestore))
	mux.HandleFunc("POST "+prefix+"/admin/hide/{id}", s.admin(s.handleHide))
}

const statsTTL = 30 * time.Second

func (s *Server) cachedStats(r *http.Request, now time.Time) (Stats, error) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if !s.statsAt.IsZero() && now.Sub(s.statsAt) < statsTTL {
		return s.stats, nil
	}
	st, err := s.store.Stats(r.Context(), now)
	if err != nil {
		return st, err
	}
	s.stats, s.statsAt = st, now
	return st, nil
}

// invalidateStats makes the next /stats read fresh counts (after a swap or a moderation change).
// Between writes, /stats is served from memory for up to statsTTL.
func (s *Server) invalidateStats() {
	s.statsMu.Lock()
	s.statsAt = time.Time{}
	s.statsMu.Unlock()
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	st, err := s.cachedStats(r, now)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"total_swaps": st.TotalSwaps,
		"swaps_today": st.SwapsToday,
		"pool":        st.Pool,
		"form_token":  NewFormToken(s.cfg.Secret, now),
	})
}

type swapRequest struct {
	Category  string  `json:"category"`
	Body      string  `json:"body"`
	AuthorTag string  `json:"author_tag"`
	Seen      []int64 `json:"seen"`
	Token     string  `json:"token"`
	Website   string  `json:"website"` // honeypot: hidden from people, bots fill it in
}

const maxSeen = 30

func (s *Server) handleSwap(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	var req swapRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Website != "" {
		// Quietly pretend it worked so the bot learns nothing.
		writeJSON(w, http.StatusOK, map[string]any{"your_receipt": map[string]any{"id": 0, "status": StatusPending}, "drawn": nil})
		return
	}
	if err := CheckFormToken(s.cfg.Secret, req.Token, now, s.cfg.MinFormAge); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	body, tag, err := ValidateEntry(req.Category, req.Body, req.AuthorTag)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	visitor := VisitorHash(s.cfg.Secret, ClientIP(r, s.cfg.TrustProxy), now)
	ok, wait, err := s.cfg.Limits.Allow(r.Context(), "vending.swap", visitor, s.cfg.SwapsPerHour, time.Hour, now)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !ok {
		retryAfter(w, wait)
		writeError(w, http.StatusTooManyRequests, "the machine needs a breather. You've swapped plenty this hour, so come back later")
		return
	}
	if len(req.Seen) > maxSeen {
		req.Seen = req.Seen[len(req.Seen)-maxSeen:]
	}
	status := StatusActive
	if s.cfg.ModerationMode == "queue" {
		status = StatusPending
	}
	res, err := s.store.Swap(r.Context(), SwapInput{
		Category: req.Category, Body: body, AuthorTag: tag,
		Status: status, SubmitterHash: visitor, Seen: req.Seen,
	}, now)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateStats()
	writeJSON(w, http.StatusOK, map[string]any{
		"your_receipt": map[string]any{"id": res.ReceiptID, "status": status},
		"drawn":        res.Drawn,
		"swapped_at":   now.Unix(),
	})
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	var req struct {
		ID int64 `json:"id"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	visitor := VisitorHash(s.cfg.Secret, ClientIP(r, s.cfg.TrustProxy), now)
	ok, wait, err := s.cfg.Limits.Allow(r.Context(), "vending.report", visitor, s.cfg.ReportsPerHour, time.Hour, now)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !ok {
		retryAfter(w, wait)
		writeError(w, http.StatusTooManyRequests, "too many reports this hour")
		return
	}
	found, err := s.store.Report(r.Context(), req.ID, visitor, s.cfg.ReportThreshold, now)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "no such receipt")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin wraps a handler with a constant-time Bearer token check.
func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminSecret == "" {
			http.NotFound(w, r)
			return
		}
		want := []byte("Bearer " + s.cfg.AdminSecret)
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r)
	}
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ModerationQueue(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mode": s.cfg.ModerationMode, "items": items})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	s.adminUpdate(w, r, s.store.Restore)
}

func (s *Server) handleHide(w http.ResponseWriter, r *http.Request) {
	s.adminUpdate(w, r, s.store.Hide)
}

func (s *Server) adminUpdate(w http.ResponseWriter, r *http.Request, op func(context.Context, int64) (bool, error)) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	found, err := op(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "no such receipt")
		return
	}
	s.invalidateStats() // pool sizes changed
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// -- helpers ---------------------------------------------------------------

const maxBodyBytes = 8 << 10

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "malformed request")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func retryAfter(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	log.Printf("vending: %v", err)
	writeError(w, http.StatusInternalServerError, "something jammed inside the machine. Try again")
}
