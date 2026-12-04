package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

// Probe fetches a page or a .torrent at an address a user pasted, so the
// address is the user's to choose: its own HTTP client dials only public
// addresses on 80 and 443, whatever ALLOW_LOCAL_NETWORKS says (that one is
// for trackers), and follows redirects by hand, each one through the filter.

const (
	probeUA             = "Webtor/1 (+https://webtor.io)"
	probeMaxRedirects   = 5
	probeConnTimeout    = 10 * time.Second // connection, TLS handshake, response headers
	probeStepTimeout    = 15 * time.Second // one request with its body
	defaultProbeTimeout = 45 * time.Second
	probeHeadLen        = 512
)

// Refusal classes: the class of ProbeRefusal and the outcome of the metrics.
const (
	probeNone      = "none"
	probeListing   = "listing"
	probeProtected = "protected"
	probeRefused   = "refused"
	probeTimeout   = "timeout"
	probeLocal     = "local"
	probeCloud     = "cloud"
	probePlatform  = "platform"
	probeFile      = "file"
	probeSigned    = "signed"
	probeNoRange   = "norange" // a media file not read as ranges of a known total with a strong ETag or Last-Modified
	probeType      = "type"    // a file asked as media that is not in the media table
)

var errProbeAddress = errors.New("address refused: not a public address on port 80 or 443")

const (
	linkSourcesAllowPrivateFlag = "link-sources-allow-private"
	linkSourcesAllowPrivateEnv  = "LINK_SOURCES_ALLOW_PRIVATE"
	refusedPrivateSourceMsg     = "probe: refused a source on a private network (allow with --link-sources-allow-private or LINK_SOURCES_ALLOW_PRIVATE=true; loopback, link-local and the other local classes stay refused; logged at most once a minute)"
)

// newProbeControl makes the net.Dialer Control hook of the Probe client: it
// judges every address a host resolves to, right before connect. Only ports
// 80 and 443. With allowPrivate the private class (RFC 1918, fc00::/7)
// passes; loopback, link-local and the rest stay refused. A private address
// refused without the flag is logged through warn (nil: not logged), without
// the address; the other local classes are never logged. No
// m2t_local_network_refusals_total: those count trackers.
func newProbeControl(allowPrivate bool, warn *rate.Limiter) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || ap.Port() != 80 && ap.Port() != 443 {
			return errProbeAddress
		}
		ip := ap.Addr()
		if !isLocalNetworkAddr(ip) {
			return nil
		}
		// IsPrivate unmaps ::ffff:a.b.c.d itself; NAT64 and 6to4 are not private.
		if !ip.IsPrivate() {
			return errProbeAddress
		}
		if allowPrivate {
			return nil
		}
		if warn != nil && warn.Allow() {
			log.Warn(refusedPrivateSourceMsg)
		}
		return errProbeAddress
	}
}

// probeControl: no private networks, no log; the probe command and the tests.
var probeControl = newProbeControl(false, nil)

type probeClient struct {
	http    *http.Client
	control func(network, address string, c syscall.RawConn) error
	ua      string
	step    time.Duration
	// check judges the address before each request, the first and every
	// redirect target, before DNS: a non-empty class stops the chain.
	check func(u *url.URL) string
}

func newProbeClient(control func(network, address string, c syscall.RawConn) error, ua string) *probeClient {
	return &probeClient{
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:                 nil, // a proxy would dial the address instead of the filter
				DialContext:           (&net.Dialer{Timeout: probeConnTimeout, Control: control}).DialContext,
				TLSHandshakeTimeout:   probeConnTimeout,
				ResponseHeaderTimeout: probeConnTimeout,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          64,
				IdleConnTimeout:       30 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		control: control,
		ua:      ua,
		step:    probeStepTimeout,
	}
}

type probeResult struct {
	Status    int
	Header    http.Header
	Body      []byte
	Truncated bool
	Final     *url.URL
	Magnet    string // set instead of a response: a redirect to a magnet
	Redirects int
}

// get fetches u, following up to probeMaxRedirects redirects. A class comes
// instead of a result; err then says why, without the address. The status
// is not judged here: statusClass is the caller's. limit gets the headers and
// the first probeHeadLen bytes and says how many bytes of body to keep.
func (c *probeClient) get(ctx context.Context, u *url.URL, header http.Header, limit func(h http.Header, head []byte) int64) (res *probeResult, class string, err error) {
	for redirects := 0; ; redirects++ {
		// A Location of http:///x has no host: the site's fault, not a timeout.
		if u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
			return nil, probeRefused, errors.New("not an http or https address with a host")
		}
		if u.User != nil {
			return nil, probeSigned, errors.New("credentials in the address")
		}
		if c.check != nil {
			if class = c.check(u); class != "" {
				return nil, class, fmt.Errorf("%s host", class)
			}
		}
		var loc string
		if res, loc, err = c.fetch(ctx, u, header, limit); err != nil {
			class, err = fetchError(err)
			return nil, class, err
		}
		if loc == "" {
			res.Final, res.Redirects = u, redirects
			return res, "", nil
		}
		if redirects == probeMaxRedirects {
			return nil, probeRefused, fmt.Errorf("more than %d redirects", probeMaxRedirects)
		}
		next, perr := u.Parse(loc)
		if perr != nil {
			return nil, probeRefused, errBadLocation
		}
		if next.Scheme == "magnet" {
			return &probeResult{Final: u, Magnet: cleanMagnet(loc), Redirects: redirects + 1}, "", nil
		}
		u = next
	}
}

// fetch makes one request under its own step timeout, body included. A
// redirect comes back as its Location, with the body unread.
func (c *probeClient) fetch(ctx context.Context, u *url.URL, header http.Header, limit func(h http.Header, head []byte) int64) (*probeResult, string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.step)
	defer cancel()
	h := http.Header{
		"User-Agent": {c.ua},
		"Accept":     {"text/html,application/xhtml+xml,application/x-bittorrent;q=0.9,*/*;q=0.8"},
	}
	for k, v := range header {
		h[k] = v
	}
	resp, err := c.http.Do((&http.Request{Method: http.MethodGet, URL: u, Header: h}).WithContext(ctx))
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	// The codes http.Client treats as redirects: it has parsed Location by
	// the time ErrUseLastResponse hands the response back.
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if loc := resp.Header.Get("Location"); loc != "" {
			return nil, loc, nil
		}
	}
	head := make([]byte, probeHeadLen)
	n, err := io.ReadFull(resp.Body, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, "", err
	}
	head = head[:n]
	// What was read stays: a limit below the head keeps the head.
	keep := max(limit(resp.Header, head), int64(n))
	body, err := io.ReadAll(io.LimitReader(io.MultiReader(bytes.NewReader(head), resp.Body), keep+1))
	if err != nil {
		return nil, "", err
	}
	res := &probeResult{Status: resp.StatusCode, Header: resp.Header, Body: body}
	if res.Truncated = int64(len(body)) > keep; res.Truncated {
		res.Body = body[:keep]
	}
	return res, "", nil
}

var errBadLocation = errors.New("redirect to an address that does not parse")

// fetchError classes a failed request and drops the address from the error:
// a *url.Error quotes it. A failed connection or handshake is "timeout", the
// site did not answer, like a deadline.
func fetchError(err error) (string, error) {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	// http.Client parses Location before CheckRedirect sees it, and quotes
	// it in the error when it does not parse.
	if strings.HasPrefix(err.Error(), "failed to parse Location header") {
		return probeRefused, errBadLocation
	}
	if errors.Is(err, errProbeAddress) {
		return probeLocal, err
	}
	return probeTimeout, err
}

// statusClass judges a response's status: "" for a 2xx.
func statusClass(status int, h http.Header) string {
	switch {
	case h.Get("Cf-Mitigated") == "challenge", status == http.StatusTooManyRequests, status == http.StatusServiceUnavailable:
		return probeProtected
	case status >= 200 && status < 300:
		return ""
	case status == http.StatusNotFound, status == http.StatusGone:
		return probeNone
	default: // 401, 403 and every other status
		return probeRefused
	}
}
