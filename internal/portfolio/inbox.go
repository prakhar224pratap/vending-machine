package portfolio

import (
	"embed"
	"net/http"
)

//go:embed inbox/inbox.html inbox/inbox.css inbox/inbox.js
var inboxFiles embed.FS

// The phone inbox: a small page on the hub itself, so it shares an origin with the API
// and the key never crosses sites. It holds no data; it calls the admin routes.
const inboxCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func (s *Server) registerInbox(mux *http.ServeMux, prefix string) {
	for path, f := range map[string]struct{ file, ctype string }{
		"/inbox":     {"inbox/inbox.html", "text/html; charset=utf-8"},
		"/inbox.css": {"inbox/inbox.css", "text/css; charset=utf-8"},
		"/inbox.js":  {"inbox/inbox.js", "text/javascript; charset=utf-8"},
	} {
		body, err := inboxFiles.ReadFile(f.file)
		if err != nil {
			panic(err) // embedded at build time; cannot fail at run time
		}
		ctype := f.ctype
		mux.HandleFunc("GET "+prefix+path, func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Type", ctype)
			h.Set("Content-Security-Policy", inboxCSP)
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Robots-Tag", "noindex")
			h.Set("Cache-Control", "no-cache")
			w.Write(body)
		})
	}
}
