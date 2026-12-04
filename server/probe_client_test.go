package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// allowPorts lets the test servers' loopback ports through and judges every
// other address as production does: a redirect off them meets probeControl.
func allowPorts(srvs ...*httptest.Server) func(string, string, syscall.RawConn) error {
	allowed := map[string]bool{}
	for _, s := range srvs {
		allowed[s.Listener.Addr().String()] = true
	}
	return func(network, address string, c syscall.RawConn) error {
		if allowed[address] {
			return nil
		}
		return probeControl(network, address, c)
	}
}

// countingServer serves h and counts TCP connections, not requests.
func countingServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &conns
}

func keepBytes(n int64) func(http.Header, []byte) int64 {
	return func(http.Header, []byte) int64 { return n }
}

func redirectTo(loc string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	}
}

func servePage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	_, _ = io.WriteString(w, "<p>x</p>")
}

func TestProbeControl(t *testing.T) {
	for addr, ok := range map[string]bool{
		"192.0.2.1:80": true, "192.0.2.1:443": true, "[2001:db8::1]:443": true,
		"192.0.2.1:8080": false, "192.0.2.1:22": false, "127.0.0.1:80": false, "[::1]:443": false,
		"10.0.0.1:443": false, "169.254.169.254:80": false, "[::ffff:10.0.0.1]:80": false, "not an address": false,
	} {
		err := probeControl("tcp", addr, nil)
		if ok != (err == nil) || !ok && !errors.Is(err, errProbeAddress) {
			t.Errorf("probeControl(%q) = %v, want ok=%v", addr, err, ok)
		}
	}
}

// allowPorts passes only the servers it names: another loopback port is
// refused, so the redirect tests through it are not vacuous.
func TestAllowPorts(t *testing.T) {
	a, _ := countingServer(t, servePage)
	b, _ := countingServer(t, servePage)
	control := allowPorts(a)
	if err := control("tcp4", a.Listener.Addr().String(), nil); err != nil {
		t.Errorf("named server: %v", err)
	}
	if err := control("tcp4", b.Listener.Addr().String(), nil); !errors.Is(err, errProbeAddress) {
		t.Errorf("another loopback port: %v, want %v", err, errProbeAddress)
	}
}

func TestStatusClass(t *testing.T) {
	cf := http.Header{"Cf-Mitigated": {"challenge"}}
	for _, c := range []struct {
		status int
		h      http.Header
		want   string
	}{
		{200, nil, ""}, {206, nil, ""}, {200, cf, probeProtected}, {403, cf, probeProtected},
		{429, nil, probeProtected}, {503, nil, probeProtected}, {401, nil, probeRefused},
		{403, nil, probeRefused}, {404, nil, probeNone}, {410, nil, probeNone}, {500, nil, probeRefused},
	} {
		if got := statusClass(c.status, c.h); got != c.want {
			t.Errorf("statusClass(%d, %v) = %q, want %q", c.status, c.h, got, c.want)
		}
	}
}

func TestProbeGet(t *testing.T) {
	const path = "/secret-path?k=v"
	get := func(t *testing.T, c *probeClient, raw string) (*probeResult, string, error) {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return c.get(context.Background(), u, nil, keepBytes(2<<20))
	}

	t.Run("200", func(t *testing.T) {
		seen := make(chan [2]string, 1)
		a, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
			seen <- [2]string{r.UserAgent(), r.Method}
			servePage(w, r)
		})
		res, class, err := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != "" || err != nil {
			t.Fatalf("class %q, err %v", class, err)
		}
		if res.Status != 200 || string(res.Body) != "<p>x</p>" || res.Truncated || res.Final.Host != a.Listener.Addr().String() || res.Redirects != 0 {
			t.Fatalf("got %+v", res)
		}
		if got := <-seen; got != [2]string{probeUA, http.MethodGet} {
			t.Fatalf("User-Agent and method %q", got)
		}
	})

	// The status is the caller's to judge (statusClass).
	t.Run("403", func(t *testing.T) {
		a, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
		res, class, err := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != "" || err != nil || res.Status != 403 {
			t.Fatalf("class %q, err %v, result %+v", class, err, res)
		}
	})

	t.Run("redirect", func(t *testing.T) {
		b, _ := countingServer(t, servePage)
		a, _ := countingServer(t, redirectTo(b.URL+"/b"))
		res, class, err := get(t, newProbeClient(allowPorts(a, b), probeUA), a.URL+path)
		if class != "" || err != nil {
			t.Fatalf("class %q, err %v", class, err)
		}
		if res.Status != 200 || res.Final.Host != b.Listener.Addr().String() || res.Redirects != 1 {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("five redirects", func(t *testing.T) {
		var n atomic.Int64
		a, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) <= 5 {
				redirectTo("/again")(w, r) // relative: resolved against the current address
				return
			}
			servePage(w, r)
		})
		res, class, err := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != "" || err != nil {
			t.Fatalf("class %q, err %v", class, err)
		}
		if res.Status != 200 || res.Redirects != 5 {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("six redirects", func(t *testing.T) {
		var n atomic.Int64
		a, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			redirectTo("/again")(w, r)
		})
		_, class, _ := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != probeRefused {
			t.Fatalf("class %q, want %q", class, probeRefused)
		}
		if got := n.Load(); got != probeMaxRedirects+1 {
			t.Fatalf("%d requests, want %d", got, probeMaxRedirects+1)
		}
	})

	t.Run("magnet", func(t *testing.T) {
		magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20)
		a, _ := countingServer(t, redirectTo(magnet))
		res, class, err := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != "" || err != nil {
			t.Fatalf("class %q, err %v", class, err)
		}
		if res.Magnet != magnet || res.Status != 0 {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("other scheme", func(t *testing.T) {
		a, _ := countingServer(t, redirectTo("ftp://example.org/a"))
		if _, class, _ := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path); class != probeRefused {
			t.Fatalf("class %q, want %q", class, probeRefused)
		}
	})

	// The site's broken redirect, not our way out closed: refused, not timeout.
	t.Run("no host in Location", func(t *testing.T) {
		a, _ := countingServer(t, redirectTo("http:///x"))
		if _, class, _ := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path); class != probeRefused {
			t.Fatalf("class %q, want %q", class, probeRefused)
		}
	})

	// http.Client fails on a Location that does not parse, quoting it.
	t.Run("unparseable Location", func(t *testing.T) {
		a, _ := countingServer(t, redirectTo("http://example.org/secret-path%zz"))
		_, class, err := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != probeRefused || err == nil || strings.Contains(err.Error(), "secret-path") {
			t.Fatalf("class %q, err %v; want %q and no address", class, err, probeRefused)
		}
	})

	t.Run("userinfo in Location", func(t *testing.T) {
		b, bConns := countingServer(t, servePage)
		a, _ := countingServer(t, redirectTo("http://u:p@"+b.Listener.Addr().String()+"/"))
		if _, class, _ := get(t, newProbeClient(allowPorts(a, b), probeUA), a.URL+path); class != probeSigned {
			t.Fatalf("class %q, want %q", class, probeSigned)
		}
		if n := bConns.Load(); n != 0 {
			t.Fatalf("redirect target got %d connections, want 0", n)
		}
	})

	t.Run("userinfo in u", func(t *testing.T) {
		a, aConns := countingServer(t, servePage)
		u, _ := url.Parse(a.URL + path)
		u.User = url.UserPassword("u", "p")
		if _, class, _ := newProbeClient(allowPorts(a), probeUA).get(context.Background(), u, nil, keepBytes(2<<20)); class != probeSigned {
			t.Fatalf("class %q, want %q", class, probeSigned)
		}
		if n := aConns.Load(); n != 0 {
			t.Fatalf("got %d connections, want 0", n)
		}
	})

	// check judges the first address and every redirect target before DNS:
	// the control, which sees resolved addresses, never meets b.example.org.
	t.Run("check on a hop", func(t *testing.T) {
		a, _ := countingServer(t, redirectTo("http://b.example.org/x"))
		var others atomic.Int64
		c := newProbeClient(func(_, address string, _ syscall.RawConn) error {
			if address == a.Listener.Addr().String() {
				return nil
			}
			others.Add(1)
			return errProbeAddress
		}, probeUA)
		var hosts []string
		c.check = func(u *url.URL) string {
			hosts = append(hosts, u.Host)
			if u.Hostname() == "b.example.org" {
				return probeCloud
			}
			return ""
		}
		if _, class, _ := get(t, c, a.URL+path); class != probeCloud {
			t.Fatalf("class %q, want %q", class, probeCloud)
		}
		if want := []string{a.Listener.Addr().String(), "b.example.org"}; !slices.Equal(hosts, want) {
			t.Fatalf("checked %q, want %q", hosts, want)
		}
		if n := others.Load(); n != 0 {
			t.Fatalf("control called for %d other addresses, want 0", n)
		}
	})

	stall := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}
	for name, h := range map[string]http.HandlerFunc{
		"step timeout": stall,
		"step timeout in body": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			stall(w, r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := countingServer(t, h)
			c := newProbeClient(allowPorts(a), probeUA)
			c.step = 200 * time.Millisecond
			start := time.Now()
			_, class, _ := get(t, c, a.URL+path)
			if took := time.Since(start); class != probeTimeout || took > time.Second {
				t.Fatalf("class %q after %v, want %q under 1s", class, took, probeTimeout)
			}
		})
	}

	t.Run("body cut", func(t *testing.T) {
		a, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(bytes.Repeat([]byte("a"), 3<<20))
		})
		res, class, err := get(t, newProbeClient(allowPorts(a), probeUA), a.URL+path)
		if class != "" || err != nil {
			t.Fatalf("class %q, err %v", class, err)
		}
		if len(res.Body) != 2<<20 || !res.Truncated {
			t.Fatalf("body %d bytes, truncated %v", len(res.Body), res.Truncated)
		}
	})

	t.Run("head only", func(t *testing.T) {
		a, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(bytes.Repeat([]byte("a"), 1<<20))
		})
		u, _ := url.Parse(a.URL + path)
		var contentType string
		var head int
		res, class, err := newProbeClient(allowPorts(a), probeUA).get(context.Background(), u, nil, func(h http.Header, b []byte) int64 {
			contentType, head = h.Get("Content-Type"), len(b)
			return 0
		})
		if class != "" || err != nil {
			t.Fatalf("class %q, err %v", class, err)
		}
		if len(res.Body) > probeHeadLen || !res.Truncated {
			t.Fatalf("body %d bytes, truncated %v", len(res.Body), res.Truncated)
		}
		if contentType != "video/mp4" || head != probeHeadLen {
			t.Fatalf("limit saw %q and %d bytes, want video/mp4 and %d", contentType, head, probeHeadLen)
		}
	})

	// The environment's proxy skips loopback hosts, so the address is a name
	// that the test's dialer maps to A: through a proxy the dial goes to C.
	t.Run("proxy ignored", func(t *testing.T) {
		a, _ := countingServer(t, servePage)
		proxy, proxyConns := countingServer(t, servePage)
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
			t.Setenv(k, proxy.URL)
		}
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			t.Setenv(k, "")
		}
		c := newProbeClient(allowPorts(a, proxy), probeUA)
		tr := c.http.Transport.(*http.Transport)
		dial := tr.DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "a.example.org:80" {
				addr = a.Listener.Addr().String()
			}
			return dial(ctx, network, addr)
		}
		res, class, err := get(t, c, "http://a.example.org"+path)
		if class != "" || err != nil || res.Status != 200 {
			t.Fatalf("class %q, err %v, result %+v", class, err, res)
		}
		if n := proxyConns.Load(); n != 0 {
			t.Fatalf("proxy got %d connections, want 0", n)
		}
	})

	t.Run("no URL in error", func(t *testing.T) {
		a, _ := countingServer(t, servePage)
		c := newProbeClient(allowPorts(a), probeUA)
		a.Close()
		_, class, err := get(t, c, a.URL+path)
		if class != probeTimeout || err == nil || strings.Contains(err.Error(), "secret-path") {
			t.Fatalf("class %q, err %v; want %q and no address", class, err, probeTimeout)
		}
	})
}

// A redirect is dialled through the filter again: the first hop may be
// public, the second must still not reach a local address or another port.
func TestProbeGetRedirectFiltered(t *testing.T) {
	b, bConns := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {})
	for name, to := range map[string]string{
		"loopback": b.URL + "/", "metadata": "http://169.254.169.254/latest/meta-data/", "port": "http://192.0.2.1:8080/",
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusFound) })
			u, _ := url.Parse(a.URL + "/")
			_, class, _ := newProbeClient(allowPorts(a), probeUA).get(context.Background(), u, nil, func(http.Header, []byte) int64 { return 2 << 20 })
			if class != probeLocal {
				t.Fatalf("class %q, want %q", class, probeLocal)
			}
		})
	}
	if n := bConns.Load(); n != 0 {
		t.Fatalf("redirect target got %d connections, want 0", n)
	}
}
