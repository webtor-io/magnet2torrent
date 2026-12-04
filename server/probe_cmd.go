package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli"
)

// probeLine is one line of the report of `server probe`: what a page answers,
// for the E0 measurement. The address is not in it, only its host and number.
type probeLine struct {
	N            int    `json:"n"`
	Host         string `json:"host"`
	UA           string `json:"ua"`
	Ms           int64  `json:"ms"`
	Status       int    `json:"status"`
	Redirects    int    `json:"redirects"`
	Class        string `json:"class,omitempty"`
	Error        string `json:"error,omitempty"`
	CfMitigated  string `json:"cf_mitigated,omitempty"`
	ContentType  string `json:"content_type,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Magnets      int    `json:"magnets"`
	Hashes       int    `json:"hashes"`
	TorrentLinks int    `json:"torrent_links"`

	ContentRange  string `json:"content_range,omitempty"`
	AcceptRanges  string `json:"accept_ranges,omitempty"`
	ETag          string `json:"etag,omitempty"`
	LastModified  string `json:"last_modified,omitempty"`
	CacheControl  string `json:"cache_control,omitempty"`
	ContentLength string `json:"content_length,omitempty"`
}

func probeCommand(in io.Reader, out io.Writer, control func(string, string, syscall.RawConn) error) cli.Command {
	return cli.Command{
		Name:      "probe",
		Usage:     "prints what a page answers to the Probe client, a JSON line per address (addresses from the arguments or, one per line, from stdin)",
		ArgsUsage: "[URL...]",
		Flags: []cli.Flag{
			cli.StringFlag{Name: "ua", Value: "honest", Usage: "honest|browser"},
			cli.BoolFlag{Name: "range", Usage: "ask for bytes=0-0 and report the range headers, no body"},
		},
		Action: func(c *cli.Context) error {
			ua := probeUA
			switch c.String("ua") {
			case "honest":
			case "browser":
				ua = probeBrowserUA
			default:
				return errors.New("--ua is honest or browser")
			}
			addrs := c.Args()
			if len(addrs) == 0 {
				sc := bufio.NewScanner(in)
				sc.Buffer(nil, 1<<20)
				for sc.Scan() {
					if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
						addrs = append(addrs, l)
					}
				}
				if err := sc.Err(); err != nil {
					return fmt.Errorf("failed to read addresses: %w", err)
				}
			}
			enc := json.NewEncoder(out)
			cl := newProbeClient(control, ua)
			for i, a := range addrs {
				line := probeOne(cl, a, c.Bool("range"))
				line.N, line.UA = i+1, c.String("ua")
				if err := enc.Encode(line); err != nil {
					return fmt.Errorf("failed to write: %w", err)
				}
			}
			return nil
		},
	}
}

func probeOne(cl *probeClient, addr string, rng bool) (l probeLine) {
	u, err := url.Parse(addr)
	if err != nil {
		l.Error = "address does not parse"
		return
	}
	l.Host = u.Hostname()
	hdr, limit := http.Header{}, probeLimit
	if rng {
		hdr.Set("Range", "bytes=0-0")
		limit = func(http.Header, []byte) int64 { return 0 }
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultProbeTimeout)
	defer cancel()
	start := time.Now()
	res, class, err := cl.get(ctx, u, hdr, limit)
	l.Ms = time.Since(start).Milliseconds()
	l.Class = class
	if err != nil {
		l.Error = err.Error()
		return
	}
	l.Status, l.Redirects = res.Status, res.Redirects
	if res.Magnet != "" {
		return
	}
	h := res.Header
	l.CfMitigated, l.ContentType = h.Get("Cf-Mitigated"), h.Get("Content-Type")
	l.Class = statusClass(res.Status, h)
	if rng {
		l.ContentRange, l.AcceptRanges, l.ETag = h.Get("Content-Range"), h.Get("Accept-Ranges"), h.Get("Etag")
		l.LastModified, l.CacheControl, l.ContentLength = h.Get("Last-Modified"), h.Get("Cache-Control"), h.Get("Content-Length")
		return
	}
	switch {
	case isBencode(res.Body):
		l.Kind = "torrent"
	case isText(h, res.Body):
		l.Kind = "page"
		hashes, torrents := parsePage(res.Body, res.Final)
		l.Hashes, l.TorrentLinks = len(hashes), len(torrents)
		for _, ph := range hashes {
			if ph.Magnet != "" {
				l.Magnets++
			}
		}
	default:
		l.Kind = "file"
	}
	return
}
