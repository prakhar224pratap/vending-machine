package game

import (
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"strconv"
	"time"

	"vending/internal/hub"
)

type Config struct {
	Store      *Store
	Hub        *hub.Hub
	Secret     []byte
	TrustProxy bool
	Now        func() time.Time
}

type Server struct{ cfg Config }

func NewServer(cfg Config) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{cfg: cfg}
}

const (
	lapsPerHour  = 12  // a race is three laps and saves one; this is generous
	readsPerHour = 240 // boards and ghosts
	maxLapBody   = 64 << 10
)

// Register mounts the routes under prefix (the hub uses /game):
//
//	GET  /game/board?track=sunset-coast   the 10 fastest laps and each car's fastest, without replays
//	GET  /game/ghost/{id}                 one lap with its replay, to race against
//	POST /game/laps                       {track, car, initials, lap_ms, ghost}
func (s *Server) Register(mux *http.ServeMux, prefix string) {
	mux.HandleFunc("GET "+prefix+"/board", s.handleBoard)
	mux.HandleFunc("GET "+prefix+"/ghost/{id}", s.handleGhost)
	mux.HandleFunc("POST "+prefix+"/laps", s.handleLap)
}

func (s *Server) limit(w http.ResponseWriter, r *http.Request, action string, n int, now time.Time) bool {
	visitor := hub.VisitorHash(s.cfg.Secret, hub.ClientIP(r, s.cfg.TrustProxy), now)
	ok, wait, err := s.cfg.Hub.Allow(r.Context(), action, visitor, n, time.Hour, now)
	if err != nil {
		fail(w, err)
		return false
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeErr(w, http.StatusTooManyRequests, "too many laps for now. try again later")
	}
	return ok
}

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	track := r.URL.Query().Get("track")
	if _, ok := Tracks[track]; !ok {
		writeErr(w, http.StatusBadRequest, ErrTrack.Error())
		return
	}
	if !s.limit(w, r, "game.read", readsPerHour, now) {
		return
	}
	board, total, err := s.cfg.Store.Board(r.Context(), track, BoardSize)
	if err != nil {
		fail(w, err)
		return
	}
	fastest, err := s.cfg.Store.Fastest(r.Context(), track)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"track": track, "laps": board, "fastest": fastest, "kept": total, "keeps": Keep})
}

func (s *Server) handleGhost(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, http.StatusBadRequest, "bad lap id")
		return
	}
	if !s.limit(w, r, "game.read", readsPerHour, now) {
		return
	}
	e, ghost, track, err := s.cfg.Store.Ghost(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeErr(w, http.StatusNotFound, "that lap is no longer kept")
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": e.ID, "track": track, "initials": e.Initials, "car": e.Car, "lap_ms": e.LapMs, "ghost": ghost})
}

func (s *Server) handleLap(w http.ResponseWriter, r *http.Request) {
	now := s.cfg.Now()
	r.Body = http.MaxBytesReader(w, r.Body, maxLapBody)
	var l Lap
	if err := json.NewDecoder(r.Body).Decode(&l); err != nil {
		writeErr(w, http.StatusBadRequest, "that is not a lap")
		return
	}
	if err := l.Check(); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if !s.limit(w, r, "game.lap", lapsPerHour, now) {
		return
	}
	id, rank, err := s.cfg.Store.Add(r.Context(), l, now)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "rank": rank, "kept": rank > 0})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func fail(w http.ResponseWriter, err error) {
	log.Printf("game: %v", err)
	writeErr(w, http.StatusInternalServerError, "something went wrong on my side")
}
