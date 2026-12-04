package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
	pb "github.com/webtor-io/magnet2torrent/proto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// probeServer is a server whose Probe client reaches the given test servers.
func probeServer(srvs ...*httptest.Server) *server {
	s := newServer(nil)
	s.probe = newProbeClient(allowPorts(srvs...), probeUA)
	return s
}

func probeCall(t *testing.T, s *server, raw, pick string) *pb.ProbeReply {
	t.Helper()
	rep, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: raw, Pick: pick})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	return rep
}

// torrentFile is a .torrent named name with files of the given lengths (one
// length: a single file); pieces pads it to a size.
func torrentFile(t *testing.T, name string, pieces int, lengths ...int64) (b []byte, ih string) {
	t.Helper()
	info := metainfo.Info{Name: name, PieceLength: 16 << 10, Pieces: make([]byte, pieces)}
	if len(lengths) == 1 {
		info.Length = lengths[0]
	} else {
		for i, l := range lengths {
			info.Files = append(info.Files, metainfo.FileInfo{Length: l, Path: []string{fmt.Sprint(i)}})
		}
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if b, err = bencode.Marshal(metainfo.MetaInfo{InfoBytes: infoBytes}); err != nil {
		t.Fatal(err)
	}
	return b, metainfo.HashBytes(infoBytes).HexString()
}

func serveTorrent(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(b)
	}
}

func serveHTML(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>"+body+"</body></html>")
	}
}

func magnetA(ih, params string) string {
	return `<a href="magnet:?xt=urn:btih:` + ih + params + `">magnet</a>`
}

func linkA(href string) string { return `<a href="` + href + `">download</a>` }

// waitFor polls cond every 10 ms for up to 10 s.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not met in 10s")
}

func hasErrorInfo(err error, domain, reason string) bool {
	for _, d := range status.Convert(err).Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok && ei.Domain == domain && ei.Reason == reason {
			return true
		}
	}
	return false
}

func probeSeries(kind, outcome string) map[string]string {
	return map[string]string{"kind": kind, "outcome": outcome}
}

// counted runs f and returns how much it added to m2t_probe_total{kind, outcome}.
func counted(t *testing.T, kind, outcome string, f func()) float64 {
	t.Helper()
	before := counterValue(t, "m2t_probe_total", probeSeries(kind, outcome))
	f()
	return counterValue(t, "m2t_probe_total", probeSeries(kind, outcome)) - before
}

func TestProbeTorrentFile(t *testing.T) {
	b, _ := torrentFile(t, "A", 20, 7)
	src, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b)
	})
	var got []byte
	if n := counted(t, "torrent", "torrent", func() {
		got = probeCall(t, probeServer(src), src.URL+"/download.php?id=1", "").GetTorrent()
	}); n != 1 {
		t.Errorf("m2t_probe_total{torrent, torrent} +%v, want +1", n)
	}
	if !bytes.Equal(got, b) {
		t.Fatalf("torrent %d bytes, want the %d served", len(got), len(b))
	}
}

func TestProbePageMagnet(t *testing.T) {
	ih := strings.Repeat("ab", 20)
	t.Run("magnet", func(t *testing.T) {
		src, _ := countingServer(t, serveHTML(magnetA(ih, "&amp;dn=A")))
		if got, want := probeCall(t, probeServer(src), src.URL+"/t/1", "").GetMagnet(), "magnet:?xt=urn:btih:"+ih+"&dn=A"; got != want {
			t.Fatalf("magnet %q, want %q", got, want)
		}
	})
	t.Run("labelled hash only", func(t *testing.T) {
		src, _ := countingServer(t, serveHTML(`<table><tr><td>Info Hash:</td><td>`+strings.ToUpper(ih)+`</td></tr></table>`))
		if got, want := probeCall(t, probeServer(src), src.URL+"/t/1", "").GetMagnet(), "magnet:?xt=urn:btih:"+ih; got != want {
			t.Fatalf("magnet %q, want %q", got, want)
		}
	})
}

func TestProbePageCandidates(t *testing.T) {
	ih1, ih2, ih3 := strings.Repeat("ab", 20), strings.Repeat("cd", 20), strings.Repeat("ef", 20)
	long := url.QueryEscape(strings.Repeat("я", 100))
	src, _ := countingServer(t, serveHTML(magnetA(ih1, "&amp;dn=A")+magnetA(ih2, "&amp;dn="+long+"&amp;xl=7")+magnetA(ih3, "")))
	items := probeCall(t, probeServer(src), src.URL+"/t/1", "").GetCandidates().GetItems()
	if len(items) != 3 {
		t.Fatalf("%d candidates, want 3: %v", len(items), items)
	}
	var hashes []string
	for _, it := range items {
		hashes = append(hashes, it.Infohash)
	}
	if want := []string{ih1, ih2, ih3}; !slices.Equal(hashes, want) {
		t.Errorf("hashes %v, want %v", hashes, want)
	}
	if n := utf8.RuneCountInString(items[1].Name); n != maxCandidateName || items[1].Size != 7 {
		t.Errorf("second candidate: name of %d runes, size %d; want %d and 7", n, items[1].Size, maxCandidateName)
	}
	if items[0].Name != "A" || items[0].Size != 0 {
		t.Errorf("first candidate %v, want name A and size 0", items[0])
	}
}

func TestProbePageListing(t *testing.T) {
	var page strings.Builder
	for i := range 21 {
		page.WriteString(magnetA(fmt.Sprintf("%040x", i+1), ""))
	}
	src, _ := countingServer(t, serveHTML(page.String()))
	if got := probeCall(t, probeServer(src), src.URL+"/", "").GetRefusal().GetClass(); got != probeListing {
		t.Fatalf("class %q, want %q", got, probeListing)
	}
}

// The same .torrent on the page's host and on another: one distribution.
func TestProbePageTorrentLink(t *testing.T) {
	b, _ := torrentFile(t, "A", 20, 7)
	other, _ := countingServer(t, serveTorrent(b))
	mux := http.NewServeMux()
	mux.Handle("/dl/a.torrent", serveTorrent(b))
	mux.Handle("/t/1", serveHTML(linkA(other.URL+"/a.torrent")+linkA("/dl/a.torrent")))
	src, _ := countingServer(t, mux.ServeHTTP)
	var got []byte
	if n := counted(t, "page", "torrent", func() {
		got = probeCall(t, probeServer(src, other), src.URL+"/t/1", "").GetTorrent()
	}); n != 1 {
		t.Errorf("m2t_probe_total{page, torrent} +%v, want +1", n)
	}
	if !bytes.Equal(got, b) {
		t.Fatalf("torrent %d bytes, want the %d of a.torrent", len(got), len(b))
	}
}

func TestProbePageTorrentLinks(t *testing.T) {
	a, ihA := torrentFile(t, "A", 20, 3, 4)
	b, ihB := torrentFile(t, "B", 20, 5)
	var torrents atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		torrents.Add(1)
		switch r.URL.Path {
		case "/dl/a.torrent":
			serveTorrent(a)(w, r)
		case "/dl/b.torrent":
			serveTorrent(b)(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	mux.Handle("/t/1", serveHTML(linkA("/dl/a.torrent")+linkA("/dl/b.torrent")+linkA("/dl/c.torrent")))
	var many strings.Builder
	for i := range maxCandidates + 1 {
		many.WriteString(linkA(fmt.Sprintf("/dl/%d.torrent", i)))
	}
	mux.Handle("/t/many", serveHTML(many.String()))
	src, _ := countingServer(t, mux.ServeHTTP)
	s := probeServer(src)

	t.Run("candidates", func(t *testing.T) {
		var got []*pb.ProbeCandidate
		if n := counted(t, "page", "candidates", func() {
			got = probeCall(t, s, src.URL+"/t/1", "").GetCandidates().GetItems()
		}); n != 1 {
			t.Errorf("m2t_probe_total{page, candidates} +%v, want +1", n)
		}
		want := []*pb.ProbeCandidate{{Name: "A", Size: 7, Infohash: ihA}, {Name: "B", Size: 5, Infohash: ihB}}
		if !slices.EqualFunc(got, want, func(x, y *pb.ProbeCandidate) bool {
			return x.Name == y.Name && x.Size == y.Size && x.Infohash == y.Infohash
		}) {
			t.Fatalf("candidates %v, want %v", got, want)
		}
	})
	t.Run("pick", func(t *testing.T) {
		if got := probeCall(t, s, src.URL+"/t/1", ihB).GetTorrent(); !bytes.Equal(got, b) {
			t.Fatalf("torrent %d bytes, want the %d of b.torrent", len(got), len(b))
		}
	})
	t.Run("pick of none", func(t *testing.T) {
		if got := probeCall(t, s, src.URL+"/t/1", strings.Repeat("cc", 20)).GetRefusal().GetClass(); got != probeNone {
			t.Fatalf("class %q, want %q", got, probeNone)
		}
	})
	// More links than a choice holds: a listing, nothing downloaded.
	t.Run("21 links", func(t *testing.T) {
		before := torrents.Load()
		if got := probeCall(t, s, src.URL+"/t/many", "").GetRefusal().GetClass(); got != probeListing {
			t.Fatalf("class %q, want %q", got, probeListing)
		}
		if n := torrents.Load() - before; n != 0 {
			t.Fatalf("%d .torrent requests, want 0", n)
		}
	})
}

// The bodies of one call share probeTorrentLimit, the page's included: two
// .torrent of 3 MiB fit and the third is cut and skipped; after a page of
// 2 MiB, two of 2.5 MiB fit, where without the page all three would.
func TestProbePageTorrentLinksBudget(t *testing.T) {
	for _, c := range []struct {
		name        string
		pad, pieces int
	}{
		{"three of 3 MiB", 0, 3 << 20},
		{"page of 2 MiB, three of 2.5 MiB", probePageLimit, 5 << 19},
	} {
		t.Run(c.name, func(t *testing.T) {
			var torrents atomic.Int64
			mux := http.NewServeMux()
			for _, name := range []string{"a", "b", "c"} {
				b, _ := torrentFile(t, name, c.pieces, 1)
				mux.HandleFunc("/dl/"+name+".torrent", func(w http.ResponseWriter, r *http.Request) {
					torrents.Add(1)
					serveTorrent(b)(w, r)
				})
			}
			mux.Handle("/t/1", serveHTML(linkA("/dl/a.torrent")+linkA("/dl/b.torrent")+linkA("/dl/c.torrent")+"<!--"+strings.Repeat("x", c.pad)+"-->"))
			src, _ := countingServer(t, mux.ServeHTTP)
			var got []*pb.ProbeCandidate
			if n := counted(t, "page", "candidates", func() {
				got = probeCall(t, probeServer(src), src.URL+"/t/1", "").GetCandidates().GetItems()
			}); n != 1 {
				t.Errorf("m2t_probe_total{page, candidates} +%v, want +1", n)
			}
			if n := torrents.Load(); n != 3 {
				t.Errorf("%d .torrent requests, want 3", n)
			}
			if len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
				t.Fatalf("candidates %v, want a and b", got)
			}
		})
	}
}

// A page in a legacy code page: a dn= or a .torrent name that is not UTF-8,
// bytes past ASCII in a magnet. The reply still goes through the codec,
// where a proto string that is not UTF-8 fails it with INTERNAL.
func TestProbeNotUTF8(t *testing.T) {
	ih1, ih2 := strings.Repeat("ab", 20), strings.Repeat("cd", 20)
	const dn = "%D4%E8%EB%FC%EC" // a word in cp1251
	ta, _ := torrentFile(t, "\xd4\xe8\xeb\xfc\xec", 20, 7)
	tb, _ := torrentFile(t, "\xc0", 20, 5)
	mux := http.NewServeMux()
	mux.Handle("/dn", serveHTML(magnetA(ih1, "&amp;dn="+dn)+magnetA(ih2, "&amp;dn="+dn)))
	mux.Handle("/torrents", serveHTML(linkA("/a.torrent")+linkA("/b.torrent")))
	mux.Handle("/a.torrent", serveTorrent(ta))
	mux.Handle("/b.torrent", serveTorrent(tb))
	mux.Handle("/href", serveHTML(magnetA(ih1, "&amp;dn=\xd4\xe8")))
	mux.Handle("/location", redirectTo("MAGNET:?xt=urn:btih:"+ih1+"&dn=\xd4\xe8"))
	src, _ := countingServer(t, mux.ServeHTTP)
	client, _ := probeOverGRPC(t, probeServer(src))
	call := func(t *testing.T, path string) *pb.ProbeReply {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		rep, err := client.Probe(ctx, &pb.ProbeRequest{Url: src.URL + path})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		return rep
	}
	for _, path := range []string{"/dn", "/torrents"} {
		t.Run(path, func(t *testing.T) {
			items := call(t, path).GetCandidates().GetItems()
			if len(items) != 2 || items[0].Name != "\uFFFD" || items[1].Name != "\uFFFD" {
				t.Fatalf("candidates %v, want two named U+FFFD", items)
			}
		})
	}
	for _, path := range []string{"/href", "/location"} {
		t.Run(path, func(t *testing.T) {
			if got, want := call(t, path).GetMagnet(), "magnet:?xt=urn:btih:"+ih1+"&dn=%D4%E8"; got != want {
				t.Fatalf("magnet %q, want %q", got, want)
			}
		})
	}
}

func TestProbePick(t *testing.T) {
	ih1, ih2, ih3 := strings.Repeat("ab", 20), strings.Repeat("cd", 20), strings.Repeat("ef", 20)
	src, _ := countingServer(t, serveHTML(magnetA(ih1, "")+magnetA(ih2, "&amp;dn=Two")+magnetA(ih3, "")))
	s := probeServer(src)
	for _, pick := range []string{ih2, strings.ToUpper(ih2)} {
		if got, want := probeCall(t, s, src.URL+"/", pick).GetMagnet(), "magnet:?xt=urn:btih:"+ih2+"&dn=Two"; got != want {
			t.Errorf("pick %s: magnet %q, want %q", pick, got, want)
		}
	}
	if got := probeCall(t, s, src.URL+"/", strings.Repeat("ee", 20)).GetRefusal().GetClass(); got != probeNone {
		t.Errorf("pick of none: class %q, want %q", got, probeNone)
	}
	if _, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: src.URL + "/", Pick: "XYZ"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("pick XYZ: %v, want InvalidArgument", err)
	}
}

func TestProbeInvalidURL(t *testing.T) {
	s := newServer(nil)
	for _, raw := range []string{"", "ftp://example.org/a", "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20), "http:///a", "http://example.org/%zz", "/relative"} {
		if n := counted(t, "none", outcomeError, func() {
			if _, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: raw}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("%q: %v, want InvalidArgument", raw, err)
			}
		}); n != 1 {
			t.Errorf("%q: m2t_probe_total{none, error} +%v, want +1", raw, n)
		}
	}
}

func TestProbeRefusals(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20) + "&dn=A"
	for _, c := range []struct {
		name         string
		h            http.HandlerFunc
		class        string
		status       int32
		kind, magnet string
	}{
		{"403", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, probeRefused, 403, "none", ""},
		{"challenge", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
		}, probeProtected, 403, "none", ""},
		{"429", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, probeProtected, 429, "none", ""},
		{"404", http.NotFound, probeNone, 404, "none", ""},
		{"video", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(append([]byte("\x00\x00\x00\x18ftypmp42"), make([]byte, 64<<10)...))
		}, probeFile, 200, "file", ""},
		{"redirect to a magnet", redirectTo(magnet), "", 0, "none", magnet},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, _ := countingServer(t, c.h)
			outcome := c.class
			if c.magnet != "" {
				outcome = "magnet"
			}
			var rep *pb.ProbeReply
			if n := counted(t, c.kind, outcome, func() { rep = probeCall(t, probeServer(src), src.URL+"/x", "") }); n != 1 {
				t.Errorf("m2t_probe_total{%s, %s} +%v, want +1", c.kind, outcome, n)
			}
			if rep.GetMagnet() != c.magnet || rep.GetRefusal().GetClass() != c.class || rep.GetRefusal().GetStatus() != c.status {
				t.Fatalf("reply %v, want class %q status %d magnet %q", rep, c.class, c.status, c.magnet)
			}
		})
	}
}

// The hosts are judged before DNS, on the address and on every redirect.
func TestProbeHosts(t *testing.T) {
	hosts := probeHosts{"drive.example.org": probeCloud, "video.example.net": probePlatform}
	check := func(u *url.URL) string { return hosts.class(u.Hostname()) }
	t.Run("cloud", func(t *testing.T) {
		var calls atomic.Int64
		s := newServer(nil)
		s.probe = newProbeClient(func(string, string, syscall.RawConn) error {
			calls.Add(1)
			return errProbeAddress
		}, probeUA)
		s.probe.check = check
		if got := probeCall(t, s, "https://a.drive.example.org/x", "").GetRefusal().GetClass(); got != probeCloud {
			t.Fatalf("class %q, want %q", got, probeCloud)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("control called %d times, want 0", n)
		}
	})
	t.Run("platform after a redirect", func(t *testing.T) {
		src, _ := countingServer(t, redirectTo("https://video.example.net/v"))
		s := probeServer(src)
		s.probe.check = check
		if got := probeCall(t, s, src.URL+"/x", "").GetRefusal().GetClass(); got != probePlatform {
			t.Fatalf("class %q, want %q", got, probePlatform)
		}
	})
}

func TestParseProbeHosts(t *testing.T) {
	h, err := parseProbeHosts(strings.NewReader("# c\ncloud Drive.Example.org.\n\nplatform video.example.net\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 2 {
		t.Fatalf("%d hosts, want 2: %v", len(h), h)
	}
	for host, want := range map[string]string{
		"A.Drive.Example.org": probeCloud, "drive.example.org.": probeCloud, "video.example.net": probePlatform,
		"notdrive.example.org": "", "example.org": "", "drive.example.org.example.net": "",
	} {
		if got := h.class(host); got != want {
			t.Errorf("class(%q) = %q, want %q", host, got, want)
		}
	}
	if _, err := parseProbeHosts(strings.NewReader("music example.org\n")); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("err %v, want one naming line 1", err)
	}
}

// ALLOW_LOCAL_NETWORKS is for trackers: Probe's own filter refuses loopback
// whatever it says.
func TestProbeLocalEvenWhenAllowed(t *testing.T) {
	src, conns := countingServer(t, servePage)
	s := newServer(nil)
	s.allowLocalNetworks = true
	if got := probeCall(t, s, src.URL+"/", "").GetRefusal().GetClass(); got != probeLocal {
		t.Fatalf("class %q, want %q", got, probeLocal)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("%d connections, want 0", n)
	}
}

func silent(w http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func TestProbeTimeoutInReply(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", silent)
	// The page answers, its only .torrent does not: not "none", the site
	// was too slow.
	mux.Handle("/t/1", serveHTML(linkA("/dl/a.torrent")))
	src, _ := countingServer(t, mux.ServeHTTP)
	s := probeServer(src)
	s.probeTimeout = 300 * time.Millisecond
	for _, path := range []string{"/", "/t/1"} {
		start := time.Now()
		rep, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: src.URL + path})
		if took := time.Since(start); err != nil || rep.GetRefusal().GetClass() != probeTimeout || took > 2*time.Second {
			t.Fatalf("%s: reply %v, err %v after %v; want refusal %q under 2s", path, rep, err, took, probeTimeout)
		}
	}
}

func TestProbeCallerGaveUp(t *testing.T) {
	src, _ := countingServer(t, servePage)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n := counted(t, "none", outcomeCanceled, func() {
		if _, err := probeServer(src).Probe(ctx, &pb.ProbeRequest{Url: src.URL + "/"}); status.Code(err) != codes.Canceled {
			t.Errorf("%v, want Canceled", err)
		}
	}); n != 1 {
		t.Errorf("m2t_probe_total{none, canceled} +%v, want +1", n)
	}
}

// probeOverGRPC serves s on bufconn, so that a reply goes through the codec
// as in the pod. stop waits for the logging interceptor's lines.
func probeOverGRPC(t *testing.T, s *server) (client pb.Magnet2TorrentClient, stop func()) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := newGRPCServer(s)
	go func() { _ = g.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		g.Stop()
		t.Fatal(err)
	}
	stop = func() {
		_ = conn.Close()
		g.GracefulStop()
	}
	t.Cleanup(stop)
	return pb.NewMagnet2TorrentClient(conn), stop
}

// The address is the user's: no part of it reaches a log line, the logging
// interceptor's included, whatever the outcome.
func TestProbeNotLogged(t *testing.T) {
	const path = "/secret-path?key=abc"
	ih := strings.Repeat("ab", 20)
	tb, _ := torrentFile(t, "A", 20, 7)
	var many strings.Builder
	for i := range 21 {
		many.WriteString(magnetA(fmt.Sprintf("%040x", i+1), ""))
	}
	torrentPage := http.NewServeMux()
	torrentPage.Handle("/secret-path", serveHTML(linkA("/secret-path/a.torrent?key=abc")+linkA("/secret-path/b.torrent")))
	torrentPage.Handle("/secret-path/a.torrent", serveTorrent(tb))
	handlers := []http.HandlerFunc{
		serveTorrent(tb),
		serveHTML(magnetA(ih, "")),
		serveHTML(magnetA(ih, "") + magnetA(strings.Repeat("cd", 20), "")),
		serveHTML(many.String()),
		torrentPage.ServeHTTP,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
		http.NotFound,
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(make([]byte, 1024))
		},
		mediaHandler(pattern(200000), hdr("Content-Type", "video/mp4", "ETag", `"e"`)),
		redirectTo("magnet:?xt=urn:btih:" + ih),
		redirectTo("http://192.168.0.1/secret-path?key=abc"),
		silent,
	}
	var srvs []*httptest.Server
	for _, h := range handlers {
		src, _ := countingServer(t, h)
		srvs = append(srvs, src)
	}
	s := probeServer(srvs...)
	s.probeTimeout = 300 * time.Millisecond

	hook := logtest.NewGlobal()
	defer hook.Reset()
	client, stop := probeOverGRPC(t, s)
	for _, src := range srvs {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		for _, in := range []*pb.ProbeRequest{{Url: src.URL + path}, {Url: src.URL + path, Pick: "XYZ"}, {Url: "ftp" + strings.TrimPrefix(src.URL, "http") + path}, {Url: src.URL + path, Media: true}} {
			if _, err := client.Probe(ctx, in); err != nil && status.Code(err) != codes.InvalidArgument {
				t.Errorf("Probe: %v", err)
			}
		}
		cancel()
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		_, _ = s.Probe(gone, &pb.ProbeRequest{Url: src.URL + path})
	}
	// The interceptor logs after the reply is sent; GracefulStop waits for it.
	stop()

	finished := 0
	for _, e := range hook.AllEntries() {
		line, err := e.String()
		if err != nil {
			t.Fatal(err)
		}
		if e.Message == "probe finished" {
			finished++
		}
		for _, src := range srvs {
			for _, secret := range []string{"secret-path", "key=abc", src.Listener.Addr().String()} {
				if strings.Contains(line, secret) {
					t.Errorf("log line %q contains %q", line, secret)
				}
			}
		}
	}
	if want := 5 * len(srvs); finished != want {
		t.Errorf("%d probe finished lines, want %d", finished, want)
	}
}

// A busy refusal is counted, not timed: it would pile up at the bottom
// bucket and hide how long real calls take.
func TestProbeBusyNotTimed(t *testing.T) {
	s := newServer(nil)
	s.probeSlots = make(chan struct{}, 1)
	s.probeSlots <- struct{}{}
	timed := func() uint64 { return findMetric(t, "m2t_probe_seconds", nil).GetHistogram().GetSampleCount() }
	before := timed()
	if n := counted(t, "none", probeBusy, func() {
		if _, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: "https://example.org/"}); status.Code(err) != codes.ResourceExhausted {
			t.Errorf("%v, want ResourceExhausted", err)
		}
	}); n != 1 {
		t.Errorf("m2t_probe_total{none, busy} +%v, want +1", n)
	}
	if n := timed() - before; n != 0 {
		t.Fatalf("m2t_probe_seconds +%d samples, want 0", n)
	}
}

// Every series of m2t_probe_total exists from the start.
func TestProbeSeries(t *testing.T) {
	counterValue(t, "m2t_probe_total", probeSeries("none", "busy"))
	counterValue(t, "m2t_probe_total", probeSeries("page", "candidates"))
	counterValue(t, "m2t_probe_total", probeSeries("file", "norange"))
	counterValue(t, "m2t_probe_total", probeSeries("file", "type"))
}

func TestProbeFromFlags(t *testing.T) {
	parse := func(t *testing.T) (*server, error) {
		t.Helper()
		var s *server
		app := cli.NewApp()
		app.Flags = appFlags()
		app.Action = func(c *cli.Context) (err error) {
			s, err = serverFromFlags(c)
			return err
		}
		err := app.Run([]string{"magnet2torrent"})
		return s, err
	}
	logged := func(hook *logtest.Hook, msg string) bool {
		for _, e := range hook.AllEntries() {
			if e.Message == msg {
				return true
			}
		}
		return false
	}
	t.Run("set", func(t *testing.T) {
		hosts := filepath.Join(t.TempDir(), "hosts")
		if err := os.WriteFile(hosts, []byte("cloud drive.example.org\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PROBE_SLOTS", "4")
		t.Setenv("PROBE_TIMEOUT", "5s")
		t.Setenv("PROBE_HOSTS_FILE", hosts)
		hook := logtest.NewGlobal()
		defer hook.Reset()
		s, err := parse(t)
		if err != nil {
			t.Fatal(err)
		}
		if cap(s.probeSlots) != 4 || s.probeTimeout != 5*time.Second {
			t.Errorf("slots %d, timeout %v; want 4 and 5s", cap(s.probeSlots), s.probeTimeout)
		}
		if s.probe.check == nil || s.probe.check(&url.URL{Scheme: "https", Host: "a.drive.example.org"}) != probeCloud {
			t.Errorf("hosts not on the client")
		}
		if !logged(hook, "probe hosts: 1 cloud, 0 platform") {
			t.Errorf("no line probe hosts: 1 cloud, 0 platform")
		}
	})
	t.Run("missing file", func(t *testing.T) {
		t.Setenv("PROBE_HOSTS_FILE", "/nonexistent")
		if _, err := parse(t); err == nil {
			t.Fatal("started without its hosts file")
		}
	})
	t.Run("no slots", func(t *testing.T) {
		t.Setenv("PROBE_SLOTS", "0")
		if _, err := parse(t); err == nil {
			t.Fatal("started with no Probe slots")
		}
	})
	t.Run("bad file", func(t *testing.T) {
		hosts := filepath.Join(t.TempDir(), "hosts")
		if err := os.WriteFile(hosts, []byte("music example.org\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PROBE_HOSTS_FILE", hosts)
		if _, err := parse(t); err == nil {
			t.Fatal("started with a hosts file that does not parse")
		}
	})
	t.Run("unset", func(t *testing.T) {
		hook := logtest.NewGlobal()
		defer hook.Reset()
		s, err := parse(t)
		if err != nil {
			t.Fatal(err)
		}
		if cap(s.probeSlots) != 32 || s.probeTimeout != 45*time.Second || s.probe.check != nil {
			t.Errorf("slots %d, timeout %v, check set %v; want 32, 45s, no check", cap(s.probeSlots), s.probeTimeout, s.probe.check != nil)
		}
		if !logged(hook, "probe hosts: off, PROBE_HOSTS_FILE is not set") {
			t.Errorf("no line probe hosts: off, PROBE_HOSTS_FILE is not set")
		}
	})
}

// The spec, word for word: the 33rd Probe gets ResourceExhausted with
// ErrorInfo while a magnet resolves.
func TestProbe33rdBusyWhileMagnetResolves(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	src, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) { <-release })
	// After the server: cleanups run last first, and its Close waits for
	// the handlers this releases.
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	s := newServer(nil)
	s.probe = newProbeClient(allowPorts(src), probeUA)
	busy0 := counterValue(t, "m2t_probe_total", map[string]string{"kind": "none", "outcome": "busy"})
	flight0 := gaugeValue(t, "m2t_probe_in_flight")
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = s.Probe(context.Background(), &pb.ProbeRequest{Url: src.URL + "/p"}) }()
	}
	// The gauge goes up before a call takes its slot, so it does not say the
	// slots are full; the semaphore itself does.
	waitFor(t, func() bool { return len(s.probeSlots) == 32 })
	if got := gaugeValue(t, "m2t_probe_in_flight") - flight0; got != 32 {
		t.Fatalf("in flight %v, want 32", got)
	}

	_, err := s.Probe(context.Background(), &pb.ProbeRequest{Url: src.URL + "/p"})
	if status.Code(err) != codes.ResourceExhausted || !hasErrorInfo(err, "magnet2torrent", "probe_busy") {
		t.Fatalf("33rd: %v, want ResourceExhausted with ErrorInfo{magnet2torrent, probe_busy}", err)
	}
	// The same server whose 32 slots are taken resolves a magnet meanwhile.
	ih, peer := seedTorrent(t, nil) // private_magnet_test.go: a public torrent on loopback
	rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if rep, err := s.Magnet2Torrent(rctx, &pb.Magnet2TorrentRequest{Magnet: "magnet:?xt=urn:btih:" + ih + "&x.pe=" + peer}); err != nil || len(rep.Torrent) == 0 {
		t.Fatalf("magnet while 32 probes run: %v", err)
	}
	if got := counterValue(t, "m2t_probe_total", map[string]string{"kind": "none", "outcome": "busy"}) - busy0; got != 1 {
		t.Fatalf("busy +%v, want +1", got)
	}
	once.Do(func() { close(release) })
	wg.Wait()
}
