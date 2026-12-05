package main

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	pb "github.com/webtor-io/magnet2torrent/proto"
	"google.golang.org/protobuf/proto"
)

const (
	mp4sig = "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"
	ebml   = "\x1A\x45\xDF\xA3\x01\x00\x00\x00"
	lm     = "Tue, 03 Nov 2026 10:00:00 GMT"
	// lmLong is a date http.ParseTime takes, of 70 bytes.
	lmLong = "Tue, 03 Nov 2026 10:00:00.0000000000000000000000000000000000000000 GMT"
	// asfHead is the ASF header object's GUID; mp3Head, an MPEG-1 Layer III
	// frame header (128 kbit/s, 44.1 kHz); adtsHead, an ADTS header.
	asfHead  = "\x30\x26\xB2\x75\x8E\x66\xCF\x11\xA6\xD9\x00\xAA\x00\x62\xCE\x6C\x00\x10\x00\x00"
	mp3Head  = "\xFF\xFB\x90\x64\x00\x00\x00\x00"
	adtsHead = "\xFF\xF1\x50\x80\x02\x1F\xFC\x00"
)

// ebmlHead is an EBML header of docType as a Matroska muxer writes it.
func ebmlHead(docType string) string {
	body := "\x42\x86\x81\x01\x42\xF7\x81\x01\x42\xF2\x81\x04\x42\xF3\x81\x08" +
		"\x42\x82" + string([]byte{0x80 | byte(len(docType))}) + docType + "\x42\x87\x81\x04\x42\x85\x81\x02"
	return "\x1A\x45\xDF\xA3" + string([]byte{0x80 | byte(len(body))}) + body
}

// ftyp is the ftyp box of an ISO BMFF file of brand.
func ftyp(brand string) string {
	return "\x00\x00\x00\x18ftyp" + brand + "\x00\x00\x00\x00" + brand + "isom"
}

// tsHead is three MPEG-TS packets of padding.
func tsHead() string {
	b := make([]byte, 3*188)
	for i := 0; i < len(b); i += 188 {
		copy(b[i:], "\x47\x1F\xFF\x10")
	}
	return string(b)
}

// gifTS is 512 bytes of a GIF with 0x47 at 188, the second TS packet.
func gifTS() string {
	b := make([]byte, 512)
	copy(b, "GIF89a")
	b[188] = 0x47
	return string(b)
}

// pattern is n bytes i % 251: the data of the fp vectors.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// hdr is a header of name, value pairs.
func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

// mediaHandler serves data through http.ServeContent under h; Last-Modified
// becomes its modtime.
func mediaHandler(data []byte, h http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var mod time.Time
		for k, v := range h {
			if k == "Last-Modified" {
				mod, _ = http.ParseTime(v[0])
				continue
			}
			w.Header()[k] = v
		}
		http.ServeContent(w, r, "", mod, bytes.NewReader(data))
	}
}

// rawHandler serves data through http.ServeContent under h as it is, without
// a modtime.
func rawHandler(data []byte, h http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		maps.Copy(w.Header(), h)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}
}

// rangeSource serves h and records the Range header of every request.
func rangeSource(t *testing.T, h http.HandlerFunc) (*httptest.Server, func() []string) {
	var (
		mu     sync.Mutex
		ranges []string
	)
	src, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		h(w, r)
	})
	return src, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(ranges)
	}
}

// mediaSource serves data through http.ServeContent under h (Last-Modified
// becomes its modtime) and records the Range header of every request.
func mediaSource(t *testing.T, data []byte, h http.Header) (*httptest.Server, func() []string) {
	return rangeSource(t, mediaHandler(data, h))
}

func mediaCall(t *testing.T, s *server, raw string) *pb.ProbeReply {
	t.Helper()
	rep, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: raw, Media: true})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	return rep
}

// TestKeysVector is the twin of torrent-store links' TestKeysVector and of
// link-seeder's: m2t keeps its own copy of the fp layout, not the store's
// module (url-import plan §3.1), so the same three vectors pin one formula
// on every side, or every first read of a link is 404 changed.
func TestKeysVector(t *testing.T) {
	p := pattern(200000)
	for _, c := range []struct {
		size, tailFrom int
		want           string
	}{
		{10, 10, "b916db2b9de78bb96909fde0924f935dbdb23522287e773856fb6f7397bd1514"},
		{100000, 65536, "40f4ef14b0a95f8a6d4d5ba6669f05d191a7b5425f50dc12ff4751f61327f88c"},
		{200000, 200000 - 65536, "ac8f496d20e77406f96afb3a55d6e3905b5fbde0dc6b5e86ee887407d42ac579"},
	} {
		d := p[:c.size]
		if got := mediaFP(int64(c.size), d[:min(65536, c.size)], d[c.tailFrom:]); got != c.want {
			t.Errorf("mediaFP(%d) = %s, want %s", c.size, got, c.want)
		}
	}
}

func TestMediaType(t *testing.T) {
	const octet = "application/octet-stream"
	for _, c := range []struct {
		contentType, head, name string
		typ, ext                string
	}{
		{"video/mp4", "", "a.mp4", "video/mp4", "mp4"},
		{`Video/MP4; codecs="avc1"`, "", "a", "video/mp4", "mp4"},
		{"video/x-matroska", "", "a.mp4", "video/x-matroska", "mkv"},
		{"audio/x-flac", "", "a", "audio/flac", "flac"},
		{"video/avi", "", "a", "video/x-msvideo", "avi"},
		{"audio/x-mpeg", "", "a", "audio/mpeg", "mp3"},
		{"audio/mpeg3", "", "a", "audio/mpeg", "mp3"},
		{"audio/vnd.dlna.adts", "", "a", "audio/aac", "aac"},
		{"video/vnd.dlna.mpeg-tts", "", "a", "video/mp2t", "ts"},
		// EBML: the DocType decides; the name only tells mka from mkv.
		{octet, ebmlHead("matroska"), "clip", "video/x-matroska", "mkv"},
		{octet, ebmlHead("matroska"), "a.webm", "video/x-matroska", "mkv"},
		{octet, ebmlHead("matroska"), "a.mka", "audio/x-matroska", "mka"},
		{octet, ebmlHead("webm"), "clip", "video/webm", "webm"},
		{octet, ebmlHead("webm"), "a.mkv", "video/webm", "webm"},
		{octet, ebmlHead("webm"), "a.mka", "video/webm", "webm"},
		{octet, ebml, "film.mkv", "video/x-matroska", "mkv"},
		{octet, ebml, "FILM.MKV", "video/x-matroska", "mkv"},
		{octet, ebml, "clip", "video/x-matroska", "mkv"}, // no DocType: matroska
		{octet, ebmlHead("x-other"), "a.mkv", "", ""},
		// A header cut short reads no DocType and does not panic.
		{octet, "\x1A\x45\xDF\xA3\x80\x42\x82", "a", "video/x-matroska", "mkv"},
		{octet, "\x1A\x45\xDF\xA3\x80\x42\x82\x00", "a", "video/x-matroska", "mkv"},
		{octet, "\x1A\x45\xDF\xA3\x80\x42\x82\x40", "a", "video/x-matroska", "mkv"},
		{octet, "\x1A\x45\xDF\xA3\x80\x42\x82\x88web", "a", "video/x-matroska", "mkv"},
		{octet, "fLaC\x00\x00\x00\x22", "x", "audio/flac", "flac"},
		{octet, "fLaC\x00\x00\x00\x22", "x.mp3", "audio/flac", "flac"},
		{octet, tsHead(), "x", "video/mp2t", "ts"},
		{octet, tsHead()[:188], "x.ts", "", ""}, // one packet tells nothing
		{octet, tsHead()[:376], "x.ts", "", ""}, // nor do two
		// A GIF starts with 0x47 too: a 0x47 at 188 alone makes no TS.
		{octet, gifTS(), "x", "", ""},
		// ISO BMFF: qt and the audio and m4v brands decide, else the name
		// within the family, else mp4.
		{octet, mp4sig, "download", "video/mp4", "mp4"},
		{octet, mp4sig, "a.mkv", "video/mp4", "mp4"},
		{octet, mp4sig, "a.mov", "video/quicktime", "mov"},
		{octet, mp4sig, "a.m4a", "audio/mp4", "m4a"},
		{octet, mp4sig, "a.m4v", "video/x-m4v", "m4v"},
		{octet, ftyp("qt  "), "x", "video/quicktime", "mov"},
		{octet, ftyp("qt  "), "x.mp4", "video/quicktime", "mov"},
		{octet, ftyp("M4A "), "x", "audio/mp4", "m4a"},
		{octet, ftyp("M4V "), "x.mp4", "video/x-m4v", "m4v"},
		{octet, ftyp("3gp5"), "x", "video/mp4", "mp4"},
		// The image brands of ISO BMFF are no media.
		{octet, ftyp("avif"), "x", "", ""},
		{octet, ftyp("heic"), "x.mp4", "", ""},
		// ASF: wma by the name; a video ASF has no type here.
		{octet, asfHead, "a.wma", "audio/x-ms-wma", "wma"},
		{octet, asfHead, "a.wmv", "", ""},
		{octet, asfHead, "a", "", ""},
		// A frame sync is weak: it counts only with its own extension.
		{octet, mp3Head, "a.mp3", "audio/mpeg", "mp3"},
		{octet, mp3Head, "a", "", ""},
		{octet, mp3Head, "a.aac", "", ""},
		{octet, adtsHead, "a.aac", "audio/aac", "aac"},
		{octet, adtsHead, "a", "", ""},
		{octet, adtsHead, "a.mp3", "", ""},
		{"", "ID3\x03\x00", "song", "audio/mpeg", "mp3"},
		{"", "ID3\x03\x00", "a.mp4", "audio/mpeg", "mp3"},
		{"", "ID3\x03\x00", "a.aac", "audio/aac", "aac"},
		{"binary/octet-stream", "OggS\x00\x02", "x", "audio/ogg", "ogg"},
		{"binary/octet-stream", "OggS\x00\x02", "x.opus", "audio/opus", "opus"},
		{"binary/octet-stream", "OggS\x00\x02", "x.mkv", "audio/ogg", "ogg"},
		{octet, "RIFF\x00\x00\x00\x00WAVEfmt ", "x.avi", "audio/wav", "wav"},
		// The signature is not media: the name's extension alone does not make it.
		{octet, "PK\x03\x04", "a.mp4", "", ""},
		{octet, "", "a.mp4", "", ""},
		{"application/zip", "PK\x03\x04", "a.zip", "", ""},
		{"video/ogg", "", "a.ogv", "", ""}, // not in the table
		{"image/png", "", "a.png", "", ""},
	} {
		typ, ext, ok := mediaType(c.contentType, []byte(c.head), c.name)
		if typ != c.typ || ext != c.ext || ok != (c.typ != "") {
			t.Errorf("mediaType(%q, %q, %q) = %q, %q, %v; want %q, %q", c.contentType, c.head, c.name, typ, ext, ok, c.typ, c.ext)
		}
	}
}

func TestMediaName(t *testing.T) {
	for _, c := range []struct {
		cd, urlPath, ext, want string
	}{
		{"", "/a/b.mp4", "mp4", "b.mp4"},
		{"", "/download", "mp4", "download.mp4"},
		{"", "/a.mp4", "mkv", "a.mkv"},
		{"", "/movie.2020", "mp4", "movie.2020.mp4"},
		{`attachment; filename="Some Film.mp4"`, "/get", "mp4", "Some Film.mp4"},
		{`attachment; filename="x.mp4"; filename*=UTF-8''%D1%84%D0%B8%D0%BB%D1%8C%D0%BC.mp4`, "/get", "mp4", "фильм.mp4"},
		{`attachment; filename="../../etc/a.mp4"`, "/get", "mp4", "a.mp4"},
		{`attachment; filename="..\\b.mp4"`, "/get", "mp4", "b.mp4"},
		// Two filenames do not parse: the name comes from the address.
		{`attachment; filename="a.mp4"; filename="b.mp4"`, "/c.mp4", "mp4", "c.mp4"},
		// A filename without a media extension gives way to an address
		// with one, not to an address without.
		{`attachment; filename="download"`, "/movie.mkv", "mkv", "movie.mkv"},
		{`attachment; filename="download"`, "/get", "mp4", "download.mp4"},
		{`attachment; filename="notes.txt"`, "/a/b.mp3", "mp3", "b.mp3"},
		{"", "/", "mp3", "file.mp3"},
		{"", "/..", "mp4", "file.mp4"},
		{"", "/a\nb.mp4", "mp4", "ab.mp4"},
		// What links.Verify of the store takes: the extension as the type
		// has it, UTF-8, no control characters.
		{"", "/FILM.MP4", "mp4", "FILM.mp4"},
		{"attachment; filename=\"a\xff.mp4\"", "/get", "mp4", "a\uFFFD.mp4"},
		{"", "/a\u0085b\x7f.mp4", "mp4", "ab.mp4"},
		{"", "/ . .a.mp4 ", "mp4", "a.mp4"},
		// Nor format characters, a bidi override among them, nor line or
		// paragraph separators.
		{"attachment; filename=\"a\u202Eexe.mp4\"", "/get", "mp4", "aexe.mp4"},
		{"", "/a\u2028b.mp4", "mp4", "ab.mp4"},
		{"", "/a\u2029b.mp4", "mp4", "ab.mp4"},
	} {
		got := mediaName(sourceName(c.cd, c.urlPath), c.ext)
		if got != c.want || strings.ContainsAny(got, "/\\") {
			t.Errorf("mediaName(%q, %q, %q) = %q, want %q", c.cd, c.urlPath, c.ext, got, c.want)
		}
	}
	long := mediaName(sourceName("", "/"+strings.Repeat("я", 300)+".mp4"), "mp4")
	if len(long) > maxMediaName || !strings.HasSuffix(long, ".mp4") || !utf8.ValidString(long) || strings.ContainsAny(long, "/\\") {
		t.Errorf("mediaName of 300 я: %q (%d bytes), want at most %d bytes of UTF-8 ending in .mp4", long, len(long), maxMediaName)
	}
}

func TestParseContentRange(t *testing.T) {
	for _, c := range []struct {
		v                 string
		start, end, total int64
	}{
		{"bytes 0-65535/734003200", 0, 65535, 734003200},
		{"bytes 0-9/10", 0, 9, 10},
	} {
		if start, end, total, ok := parseContentRange(c.v); !ok || start != c.start || end != c.end || total != c.total {
			t.Errorf("parseContentRange(%q) = %d, %d, %d, %v", c.v, start, end, total, ok)
		}
	}
	for _, v := range []string{"bytes 0-65535/*", "bytes */1000", "bytes 5-3/10", "bytes 0-10/10", "items 0-1/2", ""} {
		if _, _, _, ok := parseContentRange(v); ok {
			t.Errorf("parseContentRange(%q) ok, want not", v)
		}
	}
}

func TestCacheControl(t *testing.T) {
	for _, c := range []struct {
		v       string
		nostore bool
		maxage  *int64
	}{
		{"", false, nil},
		{"no-store", true, nil},
		{"No-Store", true, nil},
		{"private, max-age=600", true, proto.Int64(600)},
		{"public, max-age=600", false, proto.Int64(600)},
		{"max-age=600, s-maxage=60", false, proto.Int64(60)},
		{"max-age=0", false, proto.Int64(0)},
		{"max-age=abc", false, nil},
	} {
		nostore, maxage := cacheControl(c.v)
		if nostore != c.nostore || (maxage == nil) != (c.maxage == nil) || maxage != nil && *maxage != *c.maxage {
			t.Errorf("cacheControl(%q) = %v, %v; want %v, %v", c.v, nostore, fmtInt(maxage), c.nostore, fmtInt(c.maxage))
		}
	}
}

func fmtInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestProbeMedia(t *testing.T) {
	big := pattern(200000)
	mkv := append([]byte(ebml), pattern(200000-len(ebml))...)
	mkvDoc := append([]byte(ebmlHead("matroska")), pattern(200000-len(ebmlHead("matroska")))...)
	octet := func(filename string) http.Header {
		return hdr("Content-Type", "application/octet-stream", "ETag", `"k"`, "Content-Disposition", `attachment; filename="`+filename+`"`)
	}
	const (
		fp10     = "b916db2b9de78bb96909fde0924f935dbdb23522287e773856fb6f7397bd1514"
		fp100000 = "40f4ef14b0a95f8a6d4d5ba6669f05d191a7b5425f50dc12ff4751f61327f88c"
		fp200000 = "ac8f496d20e77406f96afb3a55d6e3905b5fbde0dc6b5e86ee887407d42ac579"
	)
	three := []string{"", "bytes=0-65535", "bytes=134464-199999"}
	two := three[:2]
	mp4 := hdr("Content-Type", "video/mp4", "ETag", `"5f3a"`, "Last-Modified", lm, "Cache-Control", "max-age=600")
	media := func(f func(m *pb.ProbeMedia) bool) func(*pb.ProbeReply) bool {
		return func(rep *pb.ProbeReply) bool { return rep.GetMedia() != nil && f(rep.GetMedia()) }
	}
	refusal := func(class string, status int32) func(*pb.ProbeReply) bool {
		return func(rep *pb.ProbeReply) bool {
			return rep.GetRefusal().GetClass() == class && (status == 0 || rep.GetRefusal().GetStatus() == status)
		}
	}
	for _, c := range []struct {
		name    string
		h       http.HandlerFunc
		path    string
		off     bool // a call without media
		want    func(*pb.ProbeReply) bool
		outcome string
		ranges  []string
	}{
		{"mp4", mediaHandler(big, mp4), "/files/b.mp4", false, func(rep *pb.ProbeReply) bool {
			return proto.Equal(rep.GetMedia(), &pb.ProbeMedia{
				Size: 200000, Etag: `"5f3a"`, Mtime: lm, Type: "video/mp4", Name: "b.mp4", Fp: fp200000, Nostore: false, Maxage: proto.Int64(600),
			})
		}, probeMedia, three},
		{"small", mediaHandler(pattern(10), hdr("Content-Type", "audio/mpeg", "ETag", `"s"`)), "/a/song", false, media(func(m *pb.ProbeMedia) bool {
			return m.Size == 10 && m.Name == "song.mp3" && m.Fp == fp10 && m.Maxage == nil
		}), probeMedia, two},
		{"between", mediaHandler(pattern(100000), hdr("Content-Type", "video/x-matroska", "Last-Modified", lm)), "/a.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Name == "a.mkv" && m.Etag == "" && m.Mtime == lm && m.Fp == fp100000
		}), probeMedia, []string{"", "bytes=0-65535", "bytes=65536-99999"}},
		{"weak etag, last-modified", mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", `W/"w"`, "Last-Modified", lm)), "/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Etag == "" && m.Mtime == lm
		}), probeMedia, three},
		// A proto string is UTF-8: an ETag that is not is no validator either.
		{"etag not utf-8", mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", "\"\xff\"", "Last-Modified", lm)), "/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Etag == "" && m.Mtime == lm
		}), probeMedia, three},
		// The store refuses a descriptor over 8 KiB: a validator that long, or
		// a Last-Modified that is no date, is none.
		{"etag over 256 bytes", mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", `"`+strings.Repeat("e", 8<<10)+`"`, "Last-Modified", lm)), "/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Etag == "" && m.Mtime == lm
		}), probeMedia, three},
		{"etag of 256 bytes", mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", `"`+strings.Repeat("e", 254)+`"`)), "/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return len(m.Etag) == 256
		}), probeMedia, three},
		{"last-modified no date", rawHandler(big, hdr("Content-Type", "video/mp4", "ETag", `"g"`, "Last-Modified", "yesterday")), "/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Etag == `"g"` && m.Mtime == ""
		}), probeMedia, three},
		// http.ParseTime takes any number of digits of a second.
		{"last-modified over 64 bytes", rawHandler(big, hdr("Content-Type", "video/mp4", "ETag", `"g"`, "Last-Modified", lmLong)), "/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Etag == `"g"` && m.Mtime == ""
		}), probeMedia, three},
		{"last-modified only, no date", rawHandler(big, hdr("Content-Type", "video/mp4", "Last-Modified", "yesterday")), "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, two},
		{"octet-stream", mediaHandler(append([]byte(mp4sig), pattern(200000-len(mp4sig))...), hdr("Content-Type", "application/octet-stream", "ETag", `"o"`)), "/download?id=1", false, media(func(m *pb.ProbeMedia) bool {
			return m.Type == "video/mp4" && m.Name == "download.mp4"
		}), probeMedia, three},
		// One name gives the type and the name: that of Content-Disposition
		// tells the container EBML leaves open, whatever the address says.
		{"disposition", mediaHandler(mkv, octet("Film.mkv")), "/dl?id=5", false, media(func(m *pb.ProbeMedia) bool {
			return m.Type == "video/x-matroska" && m.Name == "Film.mkv"
		}), probeMedia, three},
		{"disposition over address", mediaHandler(mkv, octet("film.mkv")), "/a.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Type == "video/x-matroska" && m.Name == "film.mkv"
		}), probeMedia, three},
		// The DocType tells Matroska from WebM where no name does.
		{"matroska, no name", mediaHandler(mkvDoc, hdr("Content-Type", "application/octet-stream", "ETag", `"m"`)), "/dl?id=5", false, media(func(m *pb.ProbeMedia) bool {
			return m.Type == "video/x-matroska" && m.Name == "dl.mkv"
		}), probeMedia, three},
		{"address over disposition", mediaHandler(mkvDoc, octet("download")), "/movie.mkv", false, media(func(m *pb.ProbeMedia) bool {
			return m.Type == "video/x-matroska" && m.Name == "movie.mkv"
		}), probeMedia, three},
		// The name picks within the family the signature names, and follows the type.
		{"mp4 named mkv", mediaHandler(append([]byte(mp4sig), pattern(200000-len(mp4sig))...), octet("a.mkv")), "/get", false, media(func(m *pb.ProbeMedia) bool {
			return m.Type == "video/mp4" && m.Name == "a.mp4"
		}), probeMedia, three},
		{"mp3 frame, no extension", mediaHandler(append([]byte(mp3Head), big...), hdr("Content-Type", "application/octet-stream", "ETag", `"f"`)), "/dl", false, refusal(probeType, 200), probeType, []string{""}},
		{"private", mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", `"5f3a"`, "Last-Modified", lm, "Cache-Control", "private, max-age=60")), "/files/b.mp4", false, media(func(m *pb.ProbeMedia) bool {
			return m.Nostore && m.Maxage != nil && *m.Maxage == 60
		}), probeMedia, three},
		{"no validator", mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", `W/"w"`)), "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, two},
		{"no range", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"n"`)
			_, _ = w.Write(big)
		}, "/b.mp4", false, refusal(probeNoRange, 200), probeNoRange, two},
		// A 200 is no range, whatever else it says.
		{"200 with content-range", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("ETag", `"c"`)
			w.Header().Set("Content-Range", "bytes 0-9/10")
			_, _ = w.Write(pattern(10))
		}, "/song", false, refusal(probeNoRange, 200), probeNoRange, two},
		{"unknown total", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"u"`)
			if r.Header.Get("Range") == "" {
				_, _ = w.Write(big)
				return
			}
			w.Header().Set("Content-Range", "bytes 0-65535/*")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(big[:65536])
		}, "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, two},
		{"changed", func(w http.ResponseWriter, r *http.Request) {
			etag := `"b"`
			if r.Header.Get("Range") == "bytes=0-65535" {
				etag = `"a"`
			}
			mediaHandler(big, hdr("Content-Type", "video/mp4", "ETag", etag))(w, r)
		}, "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, three},
		{"short body", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"s"`)
			if r.Header.Get("Range") == "" {
				_, _ = w.Write(big)
				return
			}
			w.Header().Set("Content-Range", "bytes 0-65535/200000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(big[:1000])
		}, "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, two},
		// Less than asked, of the right length: the head would be 1000 bytes.
		{"short range", func(w http.ResponseWriter, r *http.Request) {
			h := hdr("Content-Type", "video/mp4", "ETag", `"r"`)
			if r.Header.Get("Range") != "bytes=0-65535" {
				mediaHandler(big, h)(w, r)
				return
			}
			maps.Copy(w.Header(), h)
			w.Header().Set("Content-Range", "bytes 0-999/200000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(big[:1000])
		}, "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, two},
		// The tail from a later start, to the end: it would miss 1000 bytes.
		{"late tail", func(w http.ResponseWriter, r *http.Request) {
			h := hdr("Content-Type", "video/mp4", "ETag", `"t"`)
			if r.Header.Get("Range") != "bytes=134464-199999" {
				mediaHandler(big, h)(w, r)
				return
			}
			maps.Copy(w.Header(), h)
			w.Header().Set("Content-Range", "bytes 135464-199999/200000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(big[135464:])
		}, "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, three},
		// More body than the range: Probe keeps 64 KiB + 1 and does not take
		// the first 64 KiB of it for the head.
		{"long body", func(w http.ResponseWriter, r *http.Request) {
			h := hdr("Content-Type", "video/mp4", "ETag", `"l"`)
			if r.Header.Get("Range") != "bytes=0-65535" {
				mediaHandler(big, h)(w, r)
				return
			}
			maps.Copy(w.Header(), h)
			w.Header().Set("Content-Range", "bytes 0-65535/200000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(big[:70000])
		}, "/b.mp4", false, refusal(probeNoRange, 0), probeNoRange, two},
		{"range refused", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(big)
		}, "/b.mp4", false, refusal(probeRefused, 403), probeRefused, two},
		{"zip", mediaHandler(append([]byte("PK\x03\x04"), big...), hdr("Content-Type", "application/zip", "ETag", `"z"`)), "/a.zip", false, refusal(probeType, 200), probeType, []string{""}},
		{"media off", mediaHandler(big, mp4), "/files/b.mp4", true, refusal(probeFile, 200), probeFile, []string{""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, ranges := rangeSource(t, c.h)
			s := probeServer(src)
			var rep *pb.ProbeReply
			if n := counted(t, "file", c.outcome, func() {
				if c.off {
					rep = probeCall(t, s, src.URL+c.path, "")
				} else {
					rep = mediaCall(t, s, src.URL+c.path)
				}
			}); n != 1 {
				t.Errorf("m2t_probe_total{file, %s} +%v, want +1", c.outcome, n)
			}
			if !c.want(rep) {
				t.Errorf("reply %v", rep)
			}
			if got := ranges(); !slices.Equal(got, c.ranges) {
				t.Errorf("Range by request %q, want %q", got, c.ranges)
			}
		})
	}
}

// A source that ignores Range and streams the whole file answers norange
// at once: Probe keeps 64 KiB + 1 of each response and hangs up.
func TestProbeMediaIgnoresRange(t *testing.T) {
	src, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"e"`)
		chunk := make([]byte, 32<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	start := time.Now()
	rep := mediaCall(t, probeServer(src), src.URL+"/b.mp4")
	if rep.GetRefusal().GetClass() != probeNoRange || time.Since(start) > 2*time.Second {
		t.Fatalf("reply %v after %v, want norange under 2s", rep, time.Since(start))
	}
}
