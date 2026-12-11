package portfolio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"vending/internal/hub"
)

func TestWake(t *testing.T) {
	h, err := hub.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	boot := time.Date(2026, 12, 20, 12, 0, 0, 0, hub.IST)
	if err := h.Start(context.Background(), boot); err != nil {
		t.Fatal(err)
	}
	now := boot.Add(2 * time.Second)
	mux := http.NewServeMux()
	NewServer(Config{Hub: h, Now: func() time.Time { return now }}).Register(mux, "/portfolio")
	handler := h.Track(mux)

	get := func() map[string]any {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/portfolio/wake", nil))
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status %d, cache %q", rec.Code, rec.Header().Get("Cache-Control"))
		}
		out := map[string]any{}
		json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	out := get()
	if out["woke_me"] != true || out["this_request"] != "stored nothing" || out["host_logs"] != HostLogs {
		t.Fatalf("first request after boot: %v", out)
	}
	if b := out["boot"].(map[string]any); b["kind"] != "first" {
		t.Fatalf("boot = %v", b)
	}
	now = boot.Add(time.Minute)
	if out = get(); out["woke_me"] != false || out["requests_since_boot"] != 2.0 {
		t.Fatalf("a minute later: %v", out)
	}
}
