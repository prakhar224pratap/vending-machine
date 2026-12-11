package vending

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// IST has no DST, so a fixed zone is exact and needs no tzdata on the server.
var IST = time.FixedZone("IST", 5*3600+30*60)

var Categories = []string{"song", "quote", "tip", "snack", "wildcard"}

func IsCategory(c string) bool { return slices.Contains(Categories, c) }

const (
	MinBody      = 10
	MaxBody      = 280
	MaxAuthorTag = 32
)

// Song links are the only links allowed, and only to these hosts.
var songHosts = []string{
	"open.spotify.com", "spotify.link",
	"youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com", "youtu.be",
	"music.apple.com",
}

// Anything that looks like a link: a scheme, "www.", or a bare domain with a common TLD.
var linkRe = regexp.MustCompile(
	`(?i)\b(?:https?://\S+|www\.\S+|[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:com|net|org|in|io|co|me|ly|app|link|xyz|info|biz|top|site|online|shop|live|ru|tk|gg)(?:/\S*)?)`)

// clean turns any run of whitespace or control characters into one space and trims.
func clean(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsSpace(r) || unicode.IsControl(r) ||
			unicode.Is(unicode.Cf, r) && r != '\u200d' { // keep ZWJ for emoji sequences
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

var (
	errCategory = errors.New("pick one of: song, quote, tip, snack, wildcard")
	errShort    = errors.New("write at least 10 characters")
	errLong     = errors.New("keep it under 280 characters")
	errTag      = errors.New("signature can be at most 32 characters")
	errLink     = errors.New("no links, please. Song links from Spotify, YouTube or Apple Music are fine in the song slot")
)

// ValidateEntry normalises and checks a submission. It returns the cleaned body and tag.
func ValidateEntry(category, body, tag string) (string, string, error) {
	if !IsCategory(category) {
		return "", "", errCategory
	}
	body, tag = clean(body), clean(tag)
	switch n := utf8.RuneCountInString(body); {
	case n < MinBody:
		return "", "", errShort
	case n > MaxBody:
		return "", "", errLong
	}
	if utf8.RuneCountInString(tag) > MaxAuthorTag {
		return "", "", errTag
	}
	for _, m := range linkRe.FindAllString(body, -1) {
		if category != "song" || !isSongLink(m) {
			return "", "", errLink
		}
	}
	if linkRe.MatchString(tag) {
		return "", "", errLink
	}
	return body, tag, nil
}

func isSongLink(s string) bool {
	u, err := url.Parse(strings.TrimRight(s, ".,!?)"))
	if err != nil || u.Scheme != "https" {
		return false
	}
	return slices.Contains(songHosts, strings.ToLower(u.Hostname()))
}
