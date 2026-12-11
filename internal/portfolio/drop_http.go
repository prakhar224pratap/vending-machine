package portfolio

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"vending/internal/hub"
)

const (
	dropMinFormAge  = 2 * time.Second // the page waits this long before sending
	dropsPerDay     = 3               // per visitor
	checksPerHour   = 30              // per visitor; tickets are 128-bit, this just stops hammering
	tokensPerHour   = 60
	maxDropBody     = 16 << 10
	honeypotTicketN = 26
)

func (s *Server) registerDrop(mux *http.ServeMux, prefix string) {
	if s.cfg.Drops == nil {
		return
	}
	mux.HandleFunc("GET "+prefix+"/token", s.handleToken)
	mux.HandleFunc("POST "+prefix+"/drop", s.handleDrop)
	mux.HandleFunc("POST "+prefix+"/drop/check", s.handleCheck)
	mux.HandleFunc("GET "+prefix+"/admin/drops", s.admin(s.handleInbox))
	mux.HandleFunc("POST "+prefix+"/admin/drops/{id}/read", s.admin(s.handleRead))
	mux.HandleFunc("POST "+prefix+"/admin/drops/{id}/reply", s.admin(s.handleReply))
}

func (s *Server) visitor(r *http.Request, now time.Time) string {
	return hub.VisitorHash(s.cfg.Secret, hub.ClientIP(r, s.cfg.TrustProxy), now)
}

// limit applies a per-visitor rate limit and writes the refusal itself.
func (s *Server) limit(w http.ResponseWriter, r *http.Request, action string, n int, window time.Duration, now time.Time, msg string) bool {
	ok, wait, err := s.cfg.Hub.Allow(r.Context(), action, s.visitor(r, now), n, window, now)
	if err != nil {
		fail(w, err)
		return false
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeErr(w, http.StatusTooManyRequests, msg)
	}
	return ok
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	if !s.limit(w, r, "portfolio.token", tokensPerHour, time.Hour, now, "too many tries. wait a while") {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"token": hub.NewFormToken(s.cfg.Secret, now), "wait_ms": dropMinFormAge.Milliseconds()})
}

func (s *Server) handleDrop(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	var req struct {
		Message string `json:"message"`
		Token   string `json:"token"`
		Website string `json:"website"` // honeypot: people never see this field
	}
	if !readJSON(w, r, &req) {
		return
	}
	if req.Website != "" {
		// Pretend it worked so the bot learns nothing. Nothing is stored.
		t, _, _ := NewTicket()
		writeJSON(w, map[string]any{"ticket": t[:honeypotTicketN]})
		return
	}
	if err := hub.CheckFormToken(s.cfg.Secret, req.Token, now, dropMinFormAge); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	body, err := CleanText(req.Message, MessageMin, MessageMax)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.limit(w, r, "portfolio.drop", dropsPerDay, 24*time.Hour, now,
		"you have already left three messages today. that is plenty, I will read them") {
		return
	}
	ticket, hash, err := NewTicket()
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.cfg.Drops.Put(r.Context(), hash, body, now); errors.Is(err, ErrFull) {
		writeErr(w, http.StatusServiceUnavailable, "the drop is full right now. use mail instead")
		return
	} else if err != nil {
		fail(w, err)
		return
	}
	if s.cfg.Push != nil {
		// Only the length goes to the phone. The text stays here until I read it.
		go s.cfg.Push("Someone left a message", fmt.Sprintf(
			"%d characters, waiting in the dead drop. Read it with deploy/drop.sh.", utf8.RuneCountInString(body)))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"ticket": ticket, "expires_days": int(UnreadTTL.Hours() / 24)})
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	var req struct {
		Ticket string `json:"ticket"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if !s.limit(w, r, "portfolio.check", checksPerHour, time.Hour, now, "too many checks. try again later") {
		return
	}
	st, err := s.cfg.Drops.Check(r.Context(), TicketHash(req.Ticket), now)
	if errors.Is(err, ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no message with that ticket. it may have expired")
		return
	} else if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"status": st, "grace_s": int(Grace.Seconds())})
}

// admin wraps my own routes. Without an admin secret they do not exist.
func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminSecret == "" {
			http.NotFound(w, r)
			return
		}
		if !hub.AdminOK(s.cfg.AdminSecret, r) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	}
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	list, err := s.cfg.Drops.List(r.Context(), s.cfg.Now())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"drops": list})
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad id")
		return
	}
	body, err := s.cfg.Drops.Read(r.Context(), id, s.cfg.Now())
	if s.storeErr(w, err) {
		return
	}
	writeJSON(w, map[string]any{"id": id, "message": body, "deleted_in_s": int(Grace.Seconds())})
}

func (s *Server) handleReply(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var req struct {
		Reply string `json:"reply"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	reply, err := CleanText(req.Reply, 1, ReplyMax)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.storeErr(w, s.cfg.Drops.Reply(r.Context(), id, reply, s.cfg.Now())) {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "id": id})
}

// storeErr maps the store's errors to answers; it reports whether it wrote one.
func (s *Server) storeErr(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrGone), errors.Is(err, ErrNotRead), errors.Is(err, ErrTooLate):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		fail(w, err)
	}
	return true
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxDropBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return false
	}
	return true
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
