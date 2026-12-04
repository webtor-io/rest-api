package services

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/lazymap"
	m2tp "github.com/webtor-io/magnet2torrent/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	linkDoorsFlag = "link-doors"

	// maxLinkLen bounds a body read as a web address; a longer one is parsed
	// as a .torrent, as every body was before links.
	maxLinkLen = 8192
	// linkProbeTimeout is magnet2torrent's 45 s for Probe and 5 s more: the
	// source's own timeout comes back in its answer, ahead of ours.
	linkProbeTimeout = 50 * time.Second
	// linkBusyRetryAfter is the Retry-After of link_busy, in seconds.
	linkBusyRetryAfter = 30

	// 6 insertions a minute, a burst of 10. The prefix is not web-ui's rl:link:
	// both limiters live in one Dragonfly and must not spend each other's budget.
	linkRatePerSecond = 6.0 / 60
	linkRateBurst     = 10
	linkRatePrefix    = "rl:restapi:link"

	linkKindTorrent = "torrent"
	linkDoorOther   = "other" // the door label of a domain claim no door matched

	// reasonProbeBusy is magnet2torrent's ErrorInfo reason when all its Probe slots are taken.
	reasonProbeBusy = "probe_busy"

	codeLinkNone      = "link_none"
	codeLinkListing   = "link_listing"
	codeLinkSeveral   = "link_several"
	codeLinkProtected = "link_protected"
	codeLinkRefused   = "link_refused"
	codeLinkTimeout   = "link_timeout"
	codeLinkLocal     = "link_local"
	codeLinkFile      = "link_file"
	codeLinkCloud     = "link_cloud"
	codeLinkPlatform  = "link_platform"
	codeLinkSigned    = "link_signed"
	codeLinkDoor      = "link_door"
	codeLinkRate      = "link_rate"
	codeLinkBusy      = "link_busy"
)

// linkTexts are the ErrorResponse.Error of the link codes: English, never the address.
var linkTexts = map[string]string{
	codeLinkNone:      "no magnet or .torrent file on this page",
	codeLinkListing:   "this page lists many torrents: open the page of one",
	codeLinkSeveral:   "this page has several torrents: pick one with ?pick=<infohash>",
	codeLinkProtected: "the site is behind a bot check: copy the magnet from it",
	codeLinkRefused:   "the site refused: pages behind a sign-in are not opened, upload the .torrent file",
	codeLinkTimeout:   "the site did not answer in time",
	codeLinkLocal:     "the address leads into a local network",
	codeLinkFile:      "this links to a file, not to a torrent",
	codeLinkCloud:     "this is a cloud drive page",
	codeLinkPlatform:  "links to video services are not opened",
	codeLinkSigned:    "links carrying credentials or signatures are not accepted",
	codeLinkDoor:      "web links are off on this server",
	codeLinkRate:      "too many links in a row: wait a minute; magnets are not limited",
	codeLinkBusy:      "busy: try again in a minute",
}

// linkRefusals are the codes of magnet2torrent's refusal classes: class c is
// answered 422 link_<c>; a class this version does not know, link_refused.
var linkRefusals = map[string]bool{
	codeLinkNone: true, codeLinkListing: true, codeLinkProtected: true, codeLinkRefused: true, codeLinkTimeout: true,
	codeLinkLocal: true, codeLinkCloud: true, codeLinkPlatform: true, codeLinkFile: true, codeLinkSigned: true,
}

var (
	// Not url.Parse's error: it quotes the address.
	errLinkParse    = &apiError{Status: http.StatusBadRequest, Msg: "failed to parse link"}
	errLinkPick     = &apiError{Status: http.StatusBadRequest, Msg: "pick must be an infohash"}
	errLinkCanceled = &apiError{Status: http.StatusRequestTimeout, Msg: "request canceled"}
	// Not magnet2torrent's message: nothing says it leaves the address out.
	errLinkUpstream = &apiError{Status: http.StatusServiceUnavailable, Msg: "magnet2torrent unavailable"}
)

func linkError(status int, code string) *apiError {
	return &apiError{Status: status, Code: code, Msg: linkTexts[code]}
}

// Links opens a web address posted to POST /resource/: magnet2torrent's
// Probe fetches it, rest-api never does.
type Links struct {
	m2t   Magnet2TorrentGetter
	doors map[string]bool // domain claims let in, lower case
	// probes shares one Probe between the requests for an address and pick,
	// and keeps its answer for a minute. Only the answer: what is stored
	// from it is stored per request, for that caller.
	probes  *lazymap.LazyMap[*m2tp.ProbeReply]
	noProbe sync.Once // the warning about a magnet2torrent without Probe
	// limit is the bucket of insertions by address: this process's until
	// WithRedis puts it in Redis for every replica.
	limit *RateLimiter
}

func RegisterLinkFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   linkDoorsFlag,
		Usage:  "domain claims (X-Token) whose callers may post a web address to POST /resource/, comma-separated; empty turns links off",
		EnvVar: "LINK_DOORS",
	})
}

// NewLinks is nil, links off, without magnet2torrent or without doors; it
// says which at start.
func NewLinks(c *cli.Context, m2t Magnet2TorrentGetter) *Links {
	if c.String(magnet2torrentHostFlag) == "" {
		log.Info("links: off, MAGNET2TORRENT_SERVICE_HOST is not set")
		return nil
	}
	var doors []string
	for _, d := range strings.Split(c.String(linkDoorsFlag), ",") {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			doors = append(doors, d)
		}
	}
	if len(doors) == 0 {
		log.Info("links: off, LINK_DOORS is empty")
		return nil
	}
	log.Infof("links: on, LINK_DOORS=%s", strings.Join(doors, ","))
	return newLinks(m2t, doors)
}

// newLinks takes doors in lower case.
func newLinks(m2t Magnet2TorrentGetter, doors []string) *Links {
	l := &Links{
		m2t:   m2t,
		doors: map[string]bool{},
		probes: lazymap.New[*m2tp.ProbeReply](&lazymap.Config{
			Concurrency: 10,
			Expire:      60 * time.Second,
			Capacity:    64,
		}),
		limit: NewRateLimiterWith(linkRatePerSecond, linkRateBurst),
	}
	for _, d := range doors {
		l.doors[d] = true
	}
	// Every series at 0 from the start: increase() reads a series' first
	// sample as its baseline.
	for _, door := range append([]string{linkDoorOther}, doors...) {
		for _, outcome := range []string{outcomeOK, outcomeRefused, outcomeCanceled, outcomeError} {
			linkInsertTotal.WithLabelValues(linkKindTorrent, outcome, door)
		}
		for code := range linkTexts {
			linkInsertTotal.WithLabelValues(linkKindTorrent, code, door)
		}
	}
	return l
}

// WithRedis moves the insertion bucket into Redis, shared by the replicas.
func (l *Links) WithRedis(cl redis.UniversalClient) *Links {
	l.limit = l.limit.WithRedis(cl, linkRatePrefix)
	return l
}

// linkRateKey is whose bucket an insertion spends: the user's, else the
// guest's address (IPv6 by its /64), else one bucket for everyone without either.
func linkRateKey(cl callerClaims) string {
	if cl.UID != "" {
		return "uid:" + cl.UID
	}
	ra, _ := cl.raw["remoteAddress"].(string)
	a, err := netip.ParseAddr(ra)
	if err != nil {
		return "none"
	}
	if a = a.Unmap(); a.Is6() {
		return "ip:" + netip.PrefixFrom(a, 64).Masked().String()
	}
	return "ip:" + a.String()
}

// isLinkBody: b, blanks around it dropped, starts with http:// or https://
// in any case and is at most maxLinkLen long.
func isLinkBody(b []byte) bool {
	b = bytes.TrimSpace(b)
	head := bytes.ToLower(b[:min(len(b), len("https://"))])
	return len(b) <= maxLinkLen && (bytes.HasPrefix(head, []byte("http://")) || bytes.HasPrefix(head, []byte("https://")))
}

// probe is magnet2torrent's answer for rawURL and pick, shared by the
// requests for them.
func (l *Links) probe(rawURL, pick string) (*m2tp.ProbeReply, error) {
	sum := sha1.Sum([]byte(rawURL))
	return l.probes.Get(hex.EncodeToString(sum[:])+"/"+pick, func() (*m2tp.ProbeReply, error) {
		cl, err := l.m2t.Get()
		if err != nil {
			return nil, err
		}
		// Not the request's context: whoever joined this probe would lose it
		// when the request that started it goes away.
		ctx, cancel := context.WithTimeout(context.Background(), linkProbeTimeout)
		defer cancel()
		return cl.Probe(ctx, &m2tp.ProbeRequest{Url: rawURL, Pick: pick})
	})
}

// probeError is what a failed Probe answers.
func (l *Links) probeError(err error) error {
	var pe *lazymap.PanicError
	if errors.As(err, &pe) { // errorHandler logs and counts it
		return err
	}
	switch status.Code(err) {
	case codes.Unimplemented:
		l.noProbe.Do(func() {
			log.Warn("links: magnet2torrent has no Probe: every link is refused with link_door until it is upgraded or LINK_DOORS is emptied")
		})
		return linkError(http.StatusForbidden, codeLinkDoor)
	case codes.ResourceExhausted:
		if reason, _ := errorInfoReason(err); reason == reasonProbeBusy {
			e := linkError(http.StatusTooManyRequests, codeLinkBusy)
			e.RetryAfter = linkBusyRetryAfter
			return e
		}
	case codes.DeadlineExceeded:
		return linkError(http.StatusUnprocessableEntity, codeLinkTimeout)
	}
	// The code for the log, not the message: nothing says it leaves the
	// address out. The client still gets errLinkUpstream's text.
	return errors.WithMessagef(errLinkUpstream, "Probe %s", status.Code(err))
}

// postLink answers a web address posted to /resource/ and counts it.
func (s *Web) postLink(g *gin.Context, body string, cl callerClaims) {
	door := strings.ToLower(cl.Domain)
	open := s.links.doors[door]
	if !open {
		door = linkDoorOther
	}
	rr, err := s.openLink(g, body, cl, open)
	linkInsertTotal.WithLabelValues(linkKindTorrent, linkOutcome(err), door).Inc()
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, rr)
}

func (s *Web) openLink(g *gin.Context, body string, cl callerClaims, open bool) (*ResourceResponse, error) {
	u, err := url.Parse(body)
	if err != nil || u.Hostname() == "" {
		return nil, errLinkParse
	}
	if u.User != nil {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkSigned)
	}
	if !open { // without X-Token the claim is empty: closed as well
		return nil, linkError(http.StatusForbidden, codeLinkDoor)
	}
	pick := strings.ToLower(g.Query("pick"))
	if pick != "" && (len(pick) != 40 || !sha1R.MatchString(pick)) {
		return nil, errLinkPick
	}
	// After the door, before the map: a closed door spends nothing, a repeat
	// of an address answered from the map does.
	if d, ok := s.links.limit.Take(linkRateKey(cl)); !ok {
		e := linkError(http.StatusTooManyRequests, codeLinkRate)
		e.RetryAfter = max(1, int(math.Ceil(d.Seconds())))
		return nil, e
	}
	// url.Parse has put the scheme in lower case.
	rep, err := s.links.probe(u.String(), pick)
	if g.Request.Context().Err() != nil {
		return nil, errLinkCanceled
	}
	if err != nil {
		return nil, s.links.probeError(err)
	}
	var b []byte
	switch res := rep.GetResult().(type) {
	case *m2tp.ProbeReply_Torrent:
		b = res.Torrent
	case *m2tp.ProbeReply_Magnet:
		b = []byte(res.Magnet)
	case *m2tp.ProbeReply_Candidates:
		e := linkError(http.StatusUnprocessableEntity, codeLinkSeveral)
		for _, c := range res.Candidates.GetItems() {
			e.Candidates = append(e.Candidates, LinkCandidate{Name: c.GetName(), Size: c.GetSize(), InfoHash: c.GetInfohash()})
		}
		return nil, e
	case *m2tp.ProbeReply_Media: // no media door in E1
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkFile)
	case *m2tp.ProbeReply_Refusal:
		code := "link_" + res.Refusal.GetClass()
		if !linkRefusals[code] {
			code = codeLinkRefused
		}
		return nil, linkError(http.StatusUnprocessableEntity, code)
	default: // no result: not a magnet2torrent this version speaks to
		return nil, errLinkUpstream
	}
	r, err := s.rm.parse(b)
	if err != nil {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkNone)
	}
	return s.storeParsed(g, r, b, cl)
}

// linkOutcome is the outcome label of restapi_link_insert_total for what postLink answers.
func linkOutcome(err error) string {
	if err == nil {
		return outcomeOK
	}
	var ae *apiError
	if errors.As(err, &ae) && strings.HasPrefix(ae.Code, "link_") {
		return ae.Code
	}
	switch st := errorStatus(err); {
	case st == http.StatusRequestTimeout:
		return outcomeCanceled
	case st >= http.StatusInternalServerError:
		return outcomeError
	}
	return outcomeRefused
}
