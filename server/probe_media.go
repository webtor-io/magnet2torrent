package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	pb "github.com/webtor-io/magnet2torrent/proto"
)

// A media file is read at both ends: the first and the last mediaEdge bytes
// make its fp, a file of less than two edges is read whole.
const (
	mediaEdge    = 64 << 10
	maxMediaName = 255
	// The longest ETag and Last-Modified a descriptor keeps.
	maxMediaETag  = 256
	maxMediaMtime = 64
)

// mediaTypes are the media types Probe takes, canonical, and the extension
// rest-api plays them by (formats in rest-api services/content_info.go).
var mediaTypes = map[string]string{
	"video/mp4": "mp4", "video/webm": "webm", "video/x-matroska": "mkv", "video/quicktime": "mov",
	"video/x-msvideo": "avi", "video/mp2t": "ts", "video/x-m4v": "m4v",
	"audio/mpeg": "mp3", "audio/wav": "wav", "audio/ogg": "ogg", "audio/flac": "flac", "audio/mp4": "m4a",
	"audio/aac": "aac", "audio/opus": "opus", "audio/x-matroska": "mka", "audio/x-ms-wma": "wma",
}

// mediaAliases fold the other spellings, the sniffer's among them, into mediaTypes.
var mediaAliases = map[string]string{
	"video/avi": "video/x-msvideo", "video/msvideo": "video/x-msvideo", "audio/mp3": "audio/mpeg",
	"audio/x-wav": "audio/wav", "audio/wave": "audio/wav", "audio/vnd.wave": "audio/wav",
	"application/ogg": "audio/ogg", "audio/x-flac": "audio/flac", "audio/x-m4a": "audio/mp4",
	"audio/m4a": "audio/mp4", "audio/x-aac": "audio/aac",
}

// octetTypes say nothing of the content: the first 512 bytes decide.
var octetTypes = map[string]bool{"": true, "application/octet-stream": true, "binary/octet-stream": true,
	"application/x-octet-stream": true, "application/force-download": true, "application/download": true}

// mediaExts is mediaTypes the other way round: the type of an extension.
var mediaExts = func() map[string]string {
	m := make(map[string]string, len(mediaTypes))
	for t, e := range mediaTypes {
		m[e] = t
	}
	return m
}()

// extOf is the extension of name, lower case, without the dot.
func extOf(name string) string { return strings.ToLower(strings.TrimPrefix(path.Ext(name), ".")) }

// mediaType is the canonical type of a file and its extension: the declared
// type, or else the signature of head. A signature tells a family, not the
// container (EBML is webm and mkv alike), so a media extension of name
// decides then.
func mediaType(contentType string, head []byte, name string) (typ, ext string, ok bool) {
	typ, _, _ = mime.ParseMediaType(contentType)
	sniffed := octetTypes[typ]
	if sniffed {
		typ, _, _ = mime.ParseMediaType(http.DetectContentType(head))
	}
	typ = cmp.Or(mediaAliases[typ], typ)
	if ext, ok = mediaTypes[typ]; !ok {
		return "", "", false
	}
	if t, named := mediaExts[extOf(name)]; sniffed && named {
		return t, mediaTypes[t], true
	}
	return typ, ext, true
}

// sourceName is the name the source gives the file, the one both its type
// and its name are read from: the filename of Content-Disposition (none when
// that does not parse), else the last segment of urlPath; the segment also
// when only it has a media extension. Each is cleanName.
func sourceName(contentDisposition, urlPath string) string {
	_, params, _ := mime.ParseMediaType(contentDisposition)
	name, seg := cleanName(params["filename"]), cleanName(path.Base(urlPath))
	if mediaExts[extOf(name)] == "" && mediaExts[extOf(seg)] != "" {
		return seg
	}
	return cmp.Or(name, seg)
}

// cleanName is name as one segment of UTF-8 without the characters
// links.Verify of the store refuses: control, format (bidi overrides among
// them) and line or paragraph separators; no spaces at the ends or dots in
// front. "" when nothing is left.
func cleanName(name string) string {
	name = strings.ToValidUTF8(name, "\uFFFD")
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeftFunc(name, func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
	return strings.TrimRightFunc(name, unicode.IsSpace)
}

// mediaName is the reply's name of a file sourceName named name: at most
// maxMediaName bytes, ending in "." + ext, which links.Verify of the store
// asks of it.
func mediaName(name, ext string) string {
	base := cmp.Or(name, "file")
	// A media extension, this one or another, gives way to ext.
	if mediaExts[extOf(base)] != "" {
		base = strings.TrimSuffix(base, path.Ext(base))
	}
	for len(base)+1+len(ext) > maxMediaName {
		_, n := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-n]
	}
	return base + "." + ext
}

// mediaFP is the fp of a link: sha256 of "wlfp1", the size as uint64 big
// endian, head = [0, min(mediaEdge, size)) and tail = [max(mediaEdge,
// size-mediaEdge), size). links.ContentFP of the store is the same formula;
// TestKeysVector holds both to it.
func mediaFP(size int64, head, tail []byte) string {
	h := sha256.New()
	h.Write([]byte("wlfp1"))
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(size)))
	h.Write(head)
	h.Write(tail)
	return hex.EncodeToString(h.Sum(nil))
}

// parseContentRange reads "bytes a-b/n" with 0 <= a <= b < n, nothing else.
func parseContentRange(v string) (start, end, total int64, ok bool) {
	rng, ok1 := strings.CutPrefix(v, "bytes ")
	rng, n, ok2 := strings.Cut(rng, "/")
	a, b, ok3 := strings.Cut(rng, "-")
	start, err1 := strconv.ParseInt(a, 10, 64)
	end, err2 := strconv.ParseInt(b, 10, 64)
	total, err3 := strconv.ParseInt(n, 10, 64)
	ok = ok1 && ok2 && ok3 && err1 == nil && err2 == nil && err3 == nil && 0 <= start && start <= end && end < total
	return
}

// cacheControl reads what the descriptor keeps of Cache-Control: no-store or
// private, and s-maxage, else max-age.
func cacheControl(v string) (nostore bool, maxage *int64) {
	var maxAge, sMaxAge *int64
	for d := range strings.SplitSeq(v, ",") {
		name, val, _ := strings.Cut(d, "=")
		switch name = strings.ToLower(strings.TrimSpace(name)); name {
		case "no-store", "private":
			nostore = true
		case "max-age", "s-maxage":
			n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
			if err != nil || n < 0 {
				continue
			}
			if name == "s-maxage" {
				sMaxAge = &n
			} else {
				maxAge = &n
			}
		}
	}
	return nostore, cmp.Or(sMaxAge, maxAge)
}

// mediaPart is one range of a media file.
type mediaPart struct {
	body        []byte
	total       int64
	etag, mtime string // a strong ETag, Last-Modified; "" when absent
	header      http.Header
}

// mediaRange fetches bytes start to end of the file at u. A class comes
// instead of a part: the request's, the status's, or norange when the
// response is not exactly that range of a known total.
func (s *server) mediaRange(ctx context.Context, u *url.URL, start, end int64) (p mediaPart, class string, status int) {
	res, class, _ := s.probe.get(ctx, u, http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", start, end)}},
		func(http.Header, []byte) int64 { return end - start + 1 })
	if class != "" {
		return p, class, 0
	}
	if class := statusClass(res.Status, res.Header); class != "" {
		return p, class, res.Status
	}
	a, b, total, ok := parseContentRange(res.Header.Get("Content-Range"))
	if res.Status != http.StatusPartialContent || res.Truncated || !ok || a != start || b != min(end, total-1) || int64(len(res.Body)) != b-a+1 {
		return p, probeNoRange, res.Status
	}
	// A weak ETag validates nothing byte for byte; a header that is not UTF-8
	// is no proto string; a long one or a Last-Modified that is no date would
	// take the descriptor over the 8 KiB the store keeps.
	p = mediaPart{body: res.Body, total: total, etag: res.Header.Get("ETag"), mtime: res.Header.Get("Last-Modified"), header: res.Header}
	if strings.HasPrefix(p.etag, "W/") || !utf8.ValidString(p.etag) || len(p.etag) > maxMediaETag {
		p.etag = ""
	}
	if _, err := http.ParseTime(p.mtime); err != nil || len(p.mtime) > maxMediaMtime {
		p.mtime = ""
	}
	return p, "", res.Status
}

// readMedia answers for the file first is the start of: its size,
// validators, type, name and fp, read from two ranges at the address the
// redirects of first led to. The name comes from first's Content-Disposition,
// else from src, the address pasted; its extension tells the container a
// signature leaves open.
func (s *server) readMedia(ctx context.Context, src *url.URL, first *probeResult) *pb.ProbeReply {
	name := sourceName(first.Header.Get("Content-Disposition"), src.Path)
	typ, ext, ok := mediaType(first.Header.Get("Content-Type"), first.Body, name)
	if !ok {
		return probeRefusal(probeType, first.Status)
	}
	head, class, status := s.mediaRange(ctx, first.Final, 0, mediaEdge-1)
	if class != "" {
		return probeRefusal(class, status)
	}
	if head.etag == "" && head.mtime == "" {
		return probeRefusal(probeNoRange, status)
	}
	var tail []byte
	if head.total > mediaEdge {
		t, class, status := s.mediaRange(ctx, first.Final, max(mediaEdge, head.total-mediaEdge), head.total-1)
		if class != "" {
			return probeRefusal(class, status)
		}
		if t.total != head.total || t.etag != head.etag || t.mtime != head.mtime {
			return probeRefusal(probeNoRange, status)
		}
		tail = t.body
	}
	nostore, maxage := cacheControl(strings.Join(head.header.Values("Cache-Control"), ","))
	return &pb.ProbeReply{Result: &pb.ProbeReply_Media{Media: &pb.ProbeMedia{
		Size: head.total, Etag: head.etag, Mtime: head.mtime, Type: typ,
		Name: mediaName(name, ext),
		Fp:   mediaFP(head.total, head.body, tail), Nostore: nostore, Maxage: maxage,
	}}}
}
