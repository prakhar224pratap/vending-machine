package hub

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

// VisitorHash is a salted hash of the visitor's IP that changes every IST day.
// Raw IPs are never stored; the same visitor can be told apart only within one day.
func VisitorHash(secret []byte, ip string, now time.Time) string {
	day := hmac.New(sha256.New, secret)
	day.Write([]byte("day:" + now.In(IST).Format("2006-01-02")))
	h := hmac.New(sha256.New, day.Sum(nil))
	h.Write([]byte(ip))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// ClientIP returns the visitor's IP. Behind Alwaysdata's proxy that's X-Real-IP, which the
// proxy sets from the connection itself. X-Real-IP is ignored: the proxy passes a
// visitor's own copy through untouched, so anyone could fake it to dodge rate limits.
func ClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Form tokens prove the page was loaded a moment before submitting (bots post instantly).
// Format: base64url(8-byte unix ms || first 16 bytes of HMAC).

func formMAC(secret []byte, ms []byte) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte("form:"))
	h.Write(ms)
	return h.Sum(nil)[:16]
}

func NewFormToken(secret []byte, now time.Time) string {
	ms := binary.BigEndian.AppendUint64(nil, uint64(now.UnixMilli()))
	return base64.RawURLEncoding.EncodeToString(append(ms, formMAC(secret, ms)...))
}

var (
	errTokenBad     = errors.New("this page is out of date. Reload and try again")
	errTokenTooSoon = errors.New("whoa, that was fast. Give it a second and press again")
)

const formTokenMaxAge = 12 * time.Hour

func CheckFormToken(secret []byte, token string, now time.Time, minAge time.Duration) error {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 24 || !hmac.Equal(raw[8:], formMAC(secret, raw[:8])) {
		return errTokenBad
	}
	issued := time.UnixMilli(int64(binary.BigEndian.Uint64(raw[:8])))
	age := now.Sub(issued)
	switch {
	case age < minAge:
		return errTokenTooSoon
	case age > formTokenMaxAge:
		return errTokenBad
	}
	return nil
}

// AdminOK reports whether the request carries `Authorization: Bearer <secret>`.
// An empty secret turns admin routes off.
func AdminOK(secret string, r *http.Request) bool {
	if secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret)) == 1
}
