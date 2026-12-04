package main

import (
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestParsePage(t *testing.T) {
	ih1, ih2, ih3 := strings.Repeat("ab", 20), strings.Repeat("cd", 20), strings.Repeat("ef", 20)
	b32 := base32.StdEncoding.EncodeToString(mustHex(ih1))
	up := strings.ToUpper
	base, _ := url.Parse("https://www.example.org/t/1")
	mag := func(h string) string { return `<a href="magnet:?xt=urn:btih:` + h + `">x</a>` }
	var many strings.Builder
	for i := 0; i < 21; i++ {
		many.WriteString(mag(fmt.Sprintf("%040x", i+1)))
	}
	hashesOf := func(hs []pageHash) (r []string) {
		for _, h := range hs {
			r = append(r, h.InfoHash)
		}
		return
	}
	tests := []struct {
		name  string
		html  string
		check func(t *testing.T, hs []pageHash, ts []*url.URL)
	}{
		{"magnet in href", `<a href="magnet:?xt=urn:btih:` + up(ih1) + `&amp;dn=Some%20Name&amp;xl=1024">`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			want := pageHash{ih1, "Some Name", 1024, "magnet:?xt=urn:btih:" + up(ih1) + "&dn=Some%20Name&xl=1024"}
			if len(hs) != 1 || hs[0] != want {
				t.Fatalf("got %+v, want %+v", hs, want)
			}
		}},
		{"entities in href", `<a href="magnet:?xt=urn:btih:` + up(ih1) + `&amp;dn=Some%20Name&amp;tr=udp%3A%2F%2Ft.example.org%3A1">`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 1 || hs[0].Name != "Some Name" || !strings.Contains(hs[0].Magnet, "&tr=") || strings.Contains(hs[0].Magnet, "&amp;") {
				t.Fatalf("got %+v", hs)
			}
		}},
		{"one torrent, three spellings", `<a href="magnet:?xt=urn:btih:` + up(ih1) + `">x</a><p>magnet:?xt=urn:btih:` + ih1 + `</p><a href="magnet:?xt=urn:btih:` + b32 + `">y</a><td>Info Hash:</td><td>` + up(ih1) + `</td>`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 1 || hs[0].InfoHash != ih1 {
				t.Fatalf("got %+v", hs)
			}
		}},
		{"comment only", `<!-- ` + mag(ih1) + ` -->`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 0 {
				t.Fatalf("got %+v", hs)
			}
		}},
		{"labelled hash", `<tr><td>Info Hash:</td><td>` + up(ih2) + `</td></tr>`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 1 || hs[0] != (pageHash{InfoHash: ih2}) {
				t.Fatalf("got %+v", hs)
			}
		}},
		{"labelled, then magnet", `<td>Info Hash:</td><td>` + ih1 + `</td><a href="magnet:?xt=urn:btih:` + ih1 + `&dn=A">`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 1 || hs[0].Magnet == "" || hs[0].Name != "A" {
				t.Fatalf("got %+v", hs)
			}
		}},
		{"script", `<script>var m="magnet:?xt=urn:btih:` + ih3 + `&dn=x";</script>`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if got := hashesOf(hs); len(got) != 1 || got[0] != ih3 {
				t.Fatalf("got %v", got)
			}
		}},
		// Placeholders next to a real magnet: one distribution, not a choice.
		{"zero hash", mag(strings.Repeat("0", 40)) + `<td>Info Hash:</td><td>` + strings.Repeat("0", 40) + `</td>` + mag(ih1), func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if got := hashesOf(hs); len(got) != 1 || got[0] != ih1 {
				t.Fatalf("got %v", got)
			}
		}},
		{"upper-case scheme", `<a href="MAGNET:?xt=urn:btih:` + ih1 + `">`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if want := "magnet:?xt=urn:btih:" + ih1; len(hs) != 1 || hs[0].Magnet != want {
				t.Fatalf("got %+v, want magnet %q", hs, want)
			}
		}},
		{"page order", mag(ih2) + mag(ih1) + mag(ih2), func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if got := hashesOf(hs); len(got) != 2 || got[0] != ih2 || got[1] != ih1 {
				t.Fatalf("got %v", got)
			}
		}},
		{"long name", `<a href="magnet:?xt=urn:btih:` + ih1 + `&dn=` + url.QueryEscape(strings.Repeat("я", 100)) + `">`, func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 1 || utf8.RuneCountInString(hs[0].Name) != 80 {
				t.Fatalf("got %+v", hs)
			}
		}},
		{"21 torrents", many.String(), func(t *testing.T, hs []pageHash, _ []*url.URL) {
			if len(hs) != 21 {
				t.Fatalf("got %d", len(hs))
			}
		}},
		{"torrent links", `<a href="https://cdn.example.net/b.torrent">1</a><a href="/dl/a.TORRENT">2</a><a href="download.php?id=1">3</a><a href="a.torrent?x=1">4</a>`, func(t *testing.T, _ []pageHash, ts []*url.URL) {
			want := []string{"https://www.example.org/dl/a.TORRENT", "https://www.example.org/t/a.torrent?x=1", "https://cdn.example.net/b.torrent"}
			var got []string
			for _, u := range ts {
				got = append(got, u.String())
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("got %v, want %v", got, want)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hs, ts := parsePage([]byte(tc.html), base)
			tc.check(t, hs, ts)
		})
	}
}

func TestProbeLimit(t *testing.T) {
	for _, tc := range []struct {
		ct, head string
		want     int64
	}{
		{"application/x-bittorrent", "d8:announce", 8 << 20},
		{"text/html", "d8:announce", 8 << 20},
		{"text/html", "<!doctype html>", 2 << 20},
		{"", "<html><body>", 2 << 20},
		{"text/plain", "download: magnet:?", 2 << 20},
		{"video/mp4", "\x00\x00\x00\x18ftypmp42", 0},
	} {
		h := http.Header{}
		if tc.ct != "" {
			h.Set("Content-Type", tc.ct)
		}
		if got := probeLimit(h, []byte(tc.head)); got != tc.want {
			t.Errorf("%q %q: got %d, want %d", tc.ct, tc.head, got, tc.want)
		}
	}
}
