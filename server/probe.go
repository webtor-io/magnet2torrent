package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	log "github.com/sirupsen/logrus"
	pb "github.com/webtor-io/magnet2torrent/proto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultProbeSlots = 32

// What the source gave, the kind of m2t_probe_total: a page, a torrent, a
// file (probeFile) or nothing with a 2xx body (probeNone). The outcomes of a
// reply other than a refusal class: a torrent, a magnet, candidates, media.
const (
	probePage       = "page"
	probeTorrent    = "torrent"
	probeMagnet     = "magnet"
	probeCandidates = "candidates"
	probeMedia      = "media"
)

// errProbeBusy refuses a call past the pod's slots at once, without waiting
// for one. The caller tells it by the ErrorInfo reason, the metrics by identity.
var errProbeBusy = func() error {
	st, err := status.New(codes.ResourceExhausted, "all Probe slots of the pod are taken").
		WithDetails(&errdetails.ErrorInfo{Domain: "magnet2torrent", Reason: "probe_busy"})
	if err != nil {
		panic(err)
	}
	return st.Err()
}()

var pickRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// probeRun is what a call leaves behind: its labels and its log line.
type probeRun struct {
	kind, outcome     string
	status, redirects int
}

// Probe reads an address a user pasted. What the source said is in the
// reply, a deadline included; an error is the caller's (an unusable address
// or pick, gone) or the pod's (busy). The address is neither logged nor
// returned: it can carry a key.
func (s *server) Probe(ctx context.Context, in *pb.ProbeRequest) (*pb.ProbeReply, error) {
	finish := startProbe()
	start := time.Now()
	run := probeRun{kind: probeNone, outcome: outcomeError}
	defer func() {
		finish(run.kind, run.outcome)
		log.WithFields(log.Fields{
			"kind": run.kind, "outcome": run.outcome, "status": run.status, "redirects": run.redirects,
			"ms": time.Since(start).Milliseconds(),
		}).Info("probe finished")
	}()

	pick := strings.ToLower(in.Pick)
	if pick != "" && !pickRe.MatchString(pick) {
		return nil, status.Error(codes.InvalidArgument, "pick is not an info hash of 40 hex")
	}
	// Not the parse error: it quotes the address.
	u, err := url.Parse(in.Url)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		return nil, status.Error(codes.InvalidArgument, "url is not an http or https address")
	}
	select {
	case s.probeSlots <- struct{}{}:
		defer func() { <-s.probeSlots }()
	default:
		run.outcome = probeBusy
		return nil, errProbeBusy
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.probeTimeout)
	defer cancel()
	reply := s.readSource(probeCtx, u, pick, in.GetMedia(), &run)
	if err := ctx.Err(); err != nil {
		run.outcome = outcomeCanceled
		return nil, status.FromContextError(err).Err()
	}
	run.outcome = replyOutcome(reply)
	return reply, nil
}

// readSource fetches u and answers with what came: a refusal of the address
// or of the status, a torrent, what a page names, or a file: refusal file,
// or, when the caller takes media, the media file.
func (s *server) readSource(ctx context.Context, u *url.URL, pick string, media bool, run *probeRun) *pb.ProbeReply {
	res, class, _ := s.probe.get(ctx, u, nil, probeLimit)
	if class != "" {
		return probeRefusal(class, 0)
	}
	run.status, run.redirects = res.Status, res.Redirects
	if res.Magnet != "" {
		if m, err := metainfo.ParseMagnetUri(res.Magnet); err == nil && !m.InfoHash.IsZero() {
			return &pb.ProbeReply{Result: &pb.ProbeReply_Magnet{Magnet: res.Magnet}}
		}
		return probeRefusal(probeNone, 0)
	}
	if class := statusClass(res.Status, res.Header); class != "" {
		return probeRefusal(class, res.Status)
	}
	switch {
	case isBencode(res.Body):
		run.kind = probeTorrent
		if _, _, ok := torrentInfo(res); ok {
			return &pb.ProbeReply{Result: &pb.ProbeReply_Torrent{Torrent: res.Body}}
		}
		return probeRefusal(probeNone, res.Status)
	case isText(res.Header, res.Body):
		run.kind = probePage
		return s.readPage(ctx, res, pick)
	}
	run.kind = probeFile
	if !media {
		return probeRefusal(probeFile, res.Status)
	}
	return s.readMedia(ctx, u, res)
}

// readPage answers with the distributions a page names: its hashes, or else
// its .torrent links, fetched.
func (s *server) readPage(ctx context.Context, page *probeResult, pick string) *pb.ProbeReply {
	hashes, links := parsePage(page.Body, page.Final)
	if len(hashes) > 0 {
		// The .torrent links are not fetched: on a distribution's page they
		// duplicate its magnet.
		items := make([]*pb.ProbeCandidate, len(hashes))
		for i, h := range hashes {
			items[i] = &pb.ProbeCandidate{Name: h.Name, Size: h.Size, Infohash: h.InfoHash}
		}
		return choose(items, pick, page.Status, func(i int) *pb.ProbeReply {
			m := hashes[i].Magnet
			if m == "" {
				m = "magnet:?xt=urn:btih:" + hashes[i].InfoHash
			}
			return &pb.ProbeReply{Result: &pb.ProbeReply_Magnet{Magnet: m}}
		})
	}
	if len(links) > maxCandidates {
		return probeRefusal(probeListing, page.Status)
	}
	// The bodies of a call share one budget, the page's included, so that 32
	// slots hold no more than 32 x 8 MiB.
	budget := int64(probeTorrentLimit - len(page.Body))
	var (
		items  []*pb.ProbeCandidate
		bodies [][]byte
	)
	for _, l := range links {
		if budget <= 0 || ctx.Err() != nil {
			break
		}
		res, class, _ := s.probe.get(ctx, l, nil, func(_ http.Header, head []byte) int64 {
			if isBencode(head) {
				return budget
			}
			return 0
		})
		if class != "" {
			continue
		}
		budget -= int64(len(res.Body))
		if statusClass(res.Status, res.Header) != "" || !isBencode(res.Body) {
			continue
		}
		ih, info, ok := torrentInfo(res)
		if !ok || slices.ContainsFunc(items, func(c *pb.ProbeCandidate) bool { return c.Infohash == ih }) {
			continue
		}
		items = append(items, &pb.ProbeCandidate{Name: truncRunes(info.BestName(), maxCandidateName), Size: info.TotalLength(), Infohash: ih})
		bodies = append(bodies, res.Body)
	}
	reply := choose(items, pick, page.Status, func(i int) *pb.ProbeReply {
		return &pb.ProbeReply{Result: &pb.ProbeReply_Torrent{Torrent: bodies[i]}}
	})
	// Nothing found, but not everything was read: the site was too slow.
	if ctx.Err() != nil && reply.GetRefusal().GetClass() == probeNone {
		return probeRefusal(probeTimeout, page.Status)
	}
	return reply
}

// choose answers with the picked distribution, the only one, or a choice of
// them; one makes the answer of the i-th.
func choose(items []*pb.ProbeCandidate, pick string, httpStatus int, one func(i int) *pb.ProbeReply) *pb.ProbeReply {
	if pick != "" {
		if i := slices.IndexFunc(items, func(c *pb.ProbeCandidate) bool { return c.Infohash == pick }); i >= 0 {
			return one(i)
		}
		return probeRefusal(probeNone, httpStatus)
	}
	switch {
	case len(items) == 0:
		return probeRefusal(probeNone, httpStatus)
	case len(items) == 1:
		return one(0)
	case len(items) > maxCandidates:
		return probeRefusal(probeListing, httpStatus)
	}
	return &pb.ProbeReply{Result: &pb.ProbeReply_Candidates{Candidates: &pb.ProbeCandidates{Items: items}}}
}

// torrentInfo reads a whole .torrent: ok is false when it was cut or does not
// load.
func torrentInfo(res *probeResult) (ih string, info metainfo.Info, ok bool) {
	if res.Truncated {
		return
	}
	mi, err := metainfo.Load(bytes.NewReader(res.Body))
	if err != nil {
		return
	}
	if info, err = mi.UnmarshalInfo(); err != nil {
		return
	}
	return mi.HashInfoBytes().HexString(), info, true
}

func probeRefusal(class string, httpStatus int) *pb.ProbeReply {
	return &pb.ProbeReply{Result: &pb.ProbeReply_Refusal{Refusal: &pb.ProbeRefusal{Class: class, Status: int32(httpStatus)}}}
}

func replyOutcome(r *pb.ProbeReply) string {
	switch r := r.Result.(type) {
	case *pb.ProbeReply_Torrent:
		return probeTorrent
	case *pb.ProbeReply_Magnet:
		return probeMagnet
	case *pb.ProbeReply_Candidates:
		return probeCandidates
	case *pb.ProbeReply_Media:
		return probeMedia
	case *pb.ProbeReply_Refusal:
		return r.Refusal.Class
	}
	return outcomeError
}

// probeHosts gives a host its refusal class, cloud or platform: an address
// there is a file drive's or a video service's, not a torrent's. The list is
// private (PROBE_HOSTS_FILE), not in the code.
type probeHosts map[string]string

// parseProbeHosts reads "cloud <host>" and "platform <host>" lines; # starts
// a comment. A line is not quoted in the error: the list is private.
func parseProbeHosts(r io.Reader) (probeHosts, error) {
	h := probeHosts{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 || f[0] != probeCloud && f[0] != probePlatform {
			return nil, fmt.Errorf(`line %d: want "cloud <host>" or "platform <host>"`, n)
		}
		h[hostKey(f[1])] = f[0]
	}
	return h, sc.Err()
}

func hostKey(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

// class is the class of host or of its nearest listed parent domain: a
// subdomain is one more label, not any longer string.
func (h probeHosts) class(host string) string {
	for host = hostKey(host); host != ""; _, host, _ = strings.Cut(host, ".") {
		if c, ok := h[host]; ok {
			return c
		}
	}
	return ""
}
