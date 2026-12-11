package portfolio

import (
	"crypto/subtle"
	"net/http"
	"sync"
	"time"

	"vending/internal/hub"
)

// Pairing puts the inbox key on a phone without typing it. From the laptop,
// deploy/drop.sh pair asks for a pairing link (admin secret only); the phone gets it as a
// notification, and tapping it trades the link's code for the inbox key. A code works
// once and only for PairTTL, so a notification that lingers in ntfy is useless later.
// It lives in memory: if the site restarts, ask for a new link.
const (
	PairTTL           = 10 * time.Minute
	pairMissesPerHour = 10
)

type pairing struct {
	mu      sync.Mutex
	code    string
	expires time.Time
}

// issue replaces any earlier code with a fresh one.
func (p *pairing) issue(now time.Time) (string, error) {
	code, _, err := NewTicket()
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.code, p.expires = code, now.Add(PairTTL)
	return code, nil
}

// redeem reports whether code is the live one, and uses it up if so.
func (p *pairing) redeem(code string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.code == "" || now.After(p.expires) ||
		subtle.ConstantTimeCompare([]byte(NormalizeKey(code)), []byte(p.code)) != 1 {
		return false
	}
	p.code = ""
	return true
}

// handlePairStart is laptop-only: the admin secret, never the inbox key.
func (s *Server) handlePairStart(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AdminSecret == "" || s.cfg.InboxKey == "" {
		http.NotFound(w, r)
		return
	}
	if !hub.AdminOK(s.cfg.AdminSecret, r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	code, err := s.pair.issue(s.cfg.Now())
	if err != nil {
		fail(w, err)
		return
	}
	link := s.cfg.InboxURL + "#pair=" + code
	pushed := s.cfg.Push != nil
	if pushed {
		go s.cfg.Push("Connect this phone to your inbox", "Tap within 10 minutes. The link works once.", link)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"link": link, "pushed": pushed, "expires_s": int(PairTTL.Seconds())})
}

// handlePairRedeem trades a live pairing code for the inbox key.
func (s *Server) handlePairRedeem(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	var req struct {
		Code string `json:"code"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if s.cfg.InboxKey == "" || !s.pair.redeem(req.Code, now) {
		if s.limit(w, r, "portfolio.pair-miss", pairMissesPerHour, time.Hour, now, "too many tries. ask for a new link in an hour") {
			writeErr(w, http.StatusGone, "this link has expired or was already used")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"key": s.cfg.InboxKey})
}
