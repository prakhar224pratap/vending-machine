package vending

import (
	"sync"
	"time"
)

// Limiter allows `limit` events per key per sliding `window`. It lives in memory, so it
// resets when Alwaysdata stops the idle site; during a burst the process stays awake.
type Limiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string][]time.Time
	calls  int
}

func NewLimiter(limit int, window time.Duration) *Limiter {
	return &Limiter{limit: limit, window: window, hits: map[string][]time.Time{}}
}

// Allow records an event for key and reports whether it is within the limit.
// If not, it also returns how long until the oldest event leaves the window.
func (l *Limiter) Allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.calls++
	if l.calls%1000 == 0 {
		l.sweep(now)
	}
	recent := l.recent(key, now)
	if len(recent) >= l.limit {
		l.hits[key] = recent
		return false, recent[0].Add(l.window).Sub(now)
	}
	l.hits[key] = append(recent, now)
	return true, 0
}

func (l *Limiter) recent(key string, now time.Time) []time.Time {
	ts := l.hits[key]
	cut := 0
	for cut < len(ts) && now.Sub(ts[cut]) >= l.window {
		cut++
	}
	return ts[cut:]
}

func (l *Limiter) sweep(now time.Time) {
	for k := range l.hits {
		if r := l.recent(k, now); len(r) == 0 {
			delete(l.hits, k)
		} else {
			l.hits[k] = r
		}
	}
}
