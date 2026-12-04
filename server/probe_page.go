package main

import (
	"bytes"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/net/html"
)

const (
	probePageLimit    = 2 << 20
	probeTorrentLimit = 8 << 20
	maxCandidates     = 20
	maxCandidateName  = 80
	// probeBrowserUA is for the E0 measurement only: what a page answers to a browser.
	probeBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36"
)

// pageHash is one distribution a page names.
type pageHash struct {
	InfoHash string // 40 hex, lower case
	Name     string // dn=, at most maxCandidateName runes
	Size     int64  // xl=, 0 if none
	Magnet   string // empty for a hash that has only a label
}

var (
	magnetRe = regexp.MustCompile(`(?i)magnet:\?[^\s"'<>\\]+`)
	labelRe  = regexp.MustCompile(`(?i)\binfo[ _-]?hash\b\W{0,20}?([0-9a-f]{40})\b`)
)

type pageEvent struct {
	pos int // place on the page: byte offset in the text seen so far
	pageHash
}

// parsePage lists the distributions of a page in page order, one per hash
// whatever its spelling (hex of either case, base32), and the .torrent links,
// the host of base first. Comments are not read.
func parsePage(body []byte, base *url.URL) (hashes []pageHash, torrents []*url.URL) {
	var (
		events []pageEvent
		text   strings.Builder
		seen   = map[string]bool{}
		ownL   []*url.URL
		otherL []*url.URL
	)
	addMagnets := func(s string, pos int) {
		for _, loc := range magnetRe.FindAllStringIndex(s, -1) {
			raw := s[loc[0]:loc[1]]
			m, err := metainfo.ParseMagnetUri(raw)
			if err != nil || m.InfoHash.IsZero() {
				continue
			}
			ph := pageHash{InfoHash: m.InfoHash.HexString(), Name: truncRunes(m.DisplayName, maxCandidateName), Magnet: cleanMagnet(raw)}
			if xl := m.Params["xl"]; len(xl) > 0 {
				ph.Size, _ = strconv.ParseInt(xl[0], 10, 64)
			}
			events = append(events, pageEvent{pos + loc[0], ph})
		}
	}
	z := html.NewTokenizer(bytes.NewReader(body))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		switch tt {
		case html.TextToken:
			s := string(z.Text())
			addMagnets(s, text.Len())
			text.WriteString(s)
			text.WriteByte(' ')
		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := z.TagName()
			isA := len(name) == 1 && name[0] == 'a'
			for more {
				var k, v []byte
				k, v, more = z.TagAttr()
				addMagnets(string(v), text.Len())
				if !isA || string(k) != "href" {
					continue
				}
				u, err := base.Parse(strings.TrimSpace(string(v)))
				if err != nil || u.Scheme != "http" && u.Scheme != "https" || !strings.EqualFold(path.Ext(u.Path), ".torrent") {
					continue
				}
				if seen[u.String()] {
					continue
				}
				seen[u.String()] = true
				if u.Host == base.Host {
					ownL = append(ownL, u)
				} else {
					otherL = append(otherL, u)
				}
			}
		}
	}
	for _, m := range labelRe.FindAllStringSubmatchIndex(text.String(), -1) {
		ih := strings.ToLower(text.String()[m[2]:m[3]])
		if strings.Trim(ih, "0") == "" { // a placeholder, as a zero magnet
			continue
		}
		events = append(events, pageEvent{m[2], pageHash{InfoHash: ih}})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].pos < events[j].pos })
	idx := map[string]int{}
	for _, e := range events {
		i, ok := idx[e.InfoHash]
		if !ok {
			idx[e.InfoHash] = len(hashes)
			hashes = append(hashes, e.pageHash)
		} else if hashes[i].Magnet == "" && e.Magnet != "" {
			hashes[i] = e.pageHash
		}
	}
	return hashes, append(ownL, otherL...)
}

// truncRunes also makes s UTF-8: a dn= or a .torrent name in a legacy code
// page is not, and a proto string must be, or the reply does not marshal.
func truncRunes(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// cleanMagnet is a magnet the reply can carry and rest-api reads: the scheme
// in lower case, a byte past ASCII as %XX (the reply's string must be UTF-8).
func cleanMagnet(raw string) string {
	_, rest, _ := strings.Cut(raw, ":")
	var b strings.Builder
	b.WriteString("magnet:")
	for _, c := range []byte(rest) {
		if c < utf8.RuneSelf {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// isBencode: a dictionary opens with the length of its first key.
func isBencode(head []byte) bool {
	return len(head) > 1 && head[0] == 'd' && head[1] >= '0' && head[1] <= '9'
}

func isText(h http.Header, head []byte) bool {
	for _, ct := range []string{h.Get("Content-Type"), http.DetectContentType(head)} {
		mt, _, _ := mime.ParseMediaType(ct)
		if strings.HasPrefix(mt, "text/") || mt == "application/xhtml+xml" {
			return true
		}
	}
	return false
}

// probeLimit says how many bytes of body to keep: the look of the bytes
// (bencode) comes before the declared type.
func probeLimit(h http.Header, head []byte) int64 {
	switch {
	case isBencode(head):
		return probeTorrentLimit
	case isText(h, head):
		return probePageLimit
	}
	return 0
}
