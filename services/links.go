package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/lazymap"
	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	m2tp "github.com/webtor-io/magnet2torrent/proto"
	"github.com/webtor-io/torrent-store/links"
	"golang.org/x/net/publicsuffix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	linkDoorsFlag      = "link-doors"
	linkMediaDoorsFlag = "link-media-doors"
	linkOwnHostsFlag   = "link-own-hosts"
	linkPlatformsFlag  = "link-platforms-file"

	// maxLinkLen bounds a body read as a web address; a longer one is parsed
	// as a .torrent, as every body was before links.
	maxLinkLen = 8192
	// linkProbeTimeout is magnet2torrent's 45 s for Probe and 5 s more: the
	// source's own timeout comes back in its answer, ahead of ours.
	linkProbeTimeout = 50 * time.Second
	// linkBusyRetryAfter is the Retry-After of link_busy, in seconds.
	linkBusyRetryAfter = 30
	// linkResolveTimeout bounds Resolve: link-resolver's own deadlines come
	// back in its answer, ahead of ours.
	linkResolveTimeout = 45 * time.Second
	// clipBreakerRetryAfter is link-resolver's breaker window, in seconds: the
	// Retry-After of a platform that limits us (rate_limited), and the most a
	// resolver's retry_after is taken for.
	clipBreakerRetryAfter = 900

	// 6 insertions a minute, a burst of 10. The prefix is not web-ui's rl:link:
	// both limiters live in one Dragonfly and must not spend each other's budget.
	linkRatePerSecond = 6.0 / 60
	linkRateBurst     = 10
	linkRatePrefix    = "rl:restapi:link"

	linkKindTorrent = "torrent"
	linkKindMedia   = "media" // a media file, and the refusals that are about one
	linkKindClip    = "clip"  // a clip of a platform's post, and the refusals that are about one
	linkDoorOther   = "other" // the door label of a domain claim no door matched

	// Outcomes of a media file or clip: the store's answer to PushLink, or what the
	// descriptor stored under the same ID says (AlreadyExists).
	outcomeCreated          = "created"
	outcomeExisting         = "existing"
	outcomeExistingMismatch = "existing_mismatch" // the same content stored under another name
	outcomeFPMismatch       = "fp_mismatch"       // other content under the ID: answered link_changed, on link:<ID> link_norange

	// repeat, the label of created, existing and existing_mismatch: whether
	// the file was inserted before, and by whom. unknown when it cannot be
	// told: no Redis, an empty EXPORT_API_SECRET, or a Redis error or timeout.
	// Every other outcome has "".
	repeatFirst   = "first"
	repeatSelf    = "self"
	repeatOther   = "other"
	repeatUnknown = "unknown"

	// linkRepeatPrefix/<sk> holds, for linkRepeatTTL from the first insertion,
	// who made it: an HMAC, never a uid or an address.
	linkRepeatPrefix = "restapi:link:first:"
	linkRepeatTTL    = 24 * time.Hour
	// linkRepeatTimeout bounds repeatOf: it is in the answer's path.
	linkRepeatTimeout = 300 * time.Millisecond

	// reasonProbeBusy is magnet2torrent's ErrorInfo reason when all its Probe slots are taken.
	reasonProbeBusy = "probe_busy"
	// link-resolver's ErrorInfo reasons of RESOURCE_EXHAUSTED: its slots are
	// taken, or the platform's breaker is open.
	reasonResolverBusy    = "resolver_busy"
	reasonPlatformBreaker = "platform_breaker"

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
	codeLinkNoRange   = "link_norange"
	codeLinkType      = "link_type"
	codeLinkChanged   = "link_changed"
	codeLinkBlocked   = "link_blocked"
	codeLinkGone      = "link_gone"
	codeLinkOwn       = "link_own"
	// link-resolver's refusals of a clip; not magnet2torrent classes.
	codeLinkClipUnavailable = "link_clip_unavailable"
	codeLinkClipNoFormat    = "link_clip_noformat"
	codeLinkClipBroken      = "link_clip_broken"
	codeLinkClipPrivate     = "link_clip_private"
	codeLinkClipNone        = "link_clip_none" // Probe's none on a post Resolve found no clip in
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
	codeLinkNoRange:   "the server of this file gives no ranges, length or version, so it cannot be played from there",
	codeLinkType:      "this file is neither video nor audio",
	codeLinkChanged:   "the file at this address has changed: open its new version",
	codeLinkBlocked:   "this link is blocked",
	codeLinkGone:      "the site no longer serves this file",
	codeLinkOwn:       "this file is served by this service itself: open the torrent it came from",

	codeLinkClipUnavailable: "this clip is not available without signing in to the site, or it was removed",
	codeLinkClipNoFormat:    "this clip has no single file that can be played from the site",
	codeLinkClipBroken:      "clips of this site cannot be opened right now: try again later",
	codeLinkClipPrivate:     "this post is in a private channel or group: only its members can see it",
	codeLinkClipNone: "no video in this post can be opened from the site: it has none, " +
		"the link leads to a channel or profile rather than a post, or the site shows its video only in its app",
}

// linkRefusals are the codes of magnet2torrent's refusal classes: class c is
// answered 422 link_<c>; a class this version does not know, link_refused.
var linkRefusals = map[string]bool{
	codeLinkNone: true, codeLinkListing: true, codeLinkProtected: true, codeLinkRefused: true, codeLinkTimeout: true,
	codeLinkLocal: true, codeLinkCloud: true, codeLinkPlatform: true, codeLinkFile: true, codeLinkSigned: true,
	codeLinkNoRange: true, codeLinkType: true,
}

var (
	// Not url.Parse's error: it quotes the address.
	errLinkParse    = &apiError{Status: http.StatusBadRequest, Msg: "failed to parse link"}
	errLinkPick     = &apiError{Status: http.StatusBadRequest, Msg: "pick must be an infohash or the number of a clip"}
	errLinkCanceled = &apiError{Status: http.StatusRequestTimeout, Msg: "request canceled"}
	// Not magnet2torrent's message: nothing says it leaves the address out.
	errLinkUpstream = &apiError{Status: http.StatusServiceUnavailable, Msg: "magnet2torrent unavailable"}
	errLinkResolver = &apiError{Status: http.StatusServiceUnavailable, Msg: "link-resolver unavailable"}

	// clipPickRe is a clip's position in a set: 0 to links.MaxClipItems-1.
	clipPickRe = regexp.MustCompile("^(0|1?[0-9])$")
)

// linkInsertBudget bounds what one insertion waits on Resolve and Probe
// together, the maps' queues included: one after the other they end within
// web-ui's 60 s wait (rulings R3, R22), with time left to store what they
// found. A var for tests.
var linkInsertBudget = 55 * time.Second

func linkError(status int, code string) *apiError {
	return &apiError{Status: status, Code: code, Msg: linkTexts[code]}
}

// Links opens a web address posted to POST /resource/: magnet2torrent's
// Probe fetches it, rest-api never does.
type Links struct {
	m2t   Magnet2TorrentGetter
	doors map[string]bool // domain claims let in, lower case
	// mediaDoors are the doors whose callers may open a media file, lower case.
	mediaDoors map[string]bool
	// own are the sites (links.Site) of our own hosts: link-seeder never reads
	// a file there, so a media file at one is refused link_own, not stored.
	own map[string]bool
	// probes shares one Probe between the requests for an address and pick,
	// and keeps its answer for a minute. Only the answer: what is stored
	// from it is stored per request, for that caller.
	probes *lazymap.LazyMap[*m2tp.ProbeReply]
	// resolves is probes for link-resolver's Resolve, keyed by clipResolveKey.
	resolves   *lazymap.LazyMap[*lrp.ResolveReply]
	noProbe    sync.Once // the warning about a magnet2torrent without Probe
	noPushLink sync.Once // the warning about a torrent-store without PushLink
	// limit is the bucket of insertions by address: this process's until
	// WithRedis puts it in Redis for every replica.
	limit *RateLimiter
	// rdb and repeatKey (EXPORT_API_SECRET) make the repeat label; see repeatOf.
	rdb       redis.UniversalClient
	repeatKey []byte
	// lr and plats are link-resolver and the clip platform list, both nil
	// with clips off.
	lr    LinkResolverGetter
	plats *platforms.File
}

func RegisterLinkFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   linkDoorsFlag,
		Usage:  "domain claims (X-Token) whose callers may post a web address to POST /resource/, comma-separated; empty turns links off",
		EnvVar: "LINK_DOORS",
	}, cli.StringFlag{
		Name:   linkMediaDoorsFlag,
		Usage:  "of the link doors, those whose callers may open a direct link to a video or audio file, comma-separated; empty turns media files off",
		EnvVar: "LINK_MEDIA_DOORS",
	}, cli.StringFlag{
		Name:   linkOwnHostsFlag,
		Usage:  "our own hosts, comma-separated, as link-seeder's: a media file at their sites is refused link_own",
		EnvVar: "LINK_OWN_HOSTS",
	}, cli.StringFlag{
		Name:   linkPlatformsFlag,
		Usage:  "the clip platform list, re-read every 30s; empty turns clips off",
		EnvVar: "LINK_PLATFORMS_FILE",
	})
}

// splitDoors is a comma-separated list of doors, in lower case, blanks dropped.
func splitDoors(s string) []string {
	var doors []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			doors = append(doors, d)
		}
	}
	return doors
}

// NewLinks is nil, links off, without magnet2torrent or without doors; it
// says which at start, and with links on whether media files and clips are.
// Clips need lr (nil without LINK_RESOLVER_SERVICE_HOST), the platform list
// and a media door.
func NewLinks(c *cli.Context, m2t Magnet2TorrentGetter, lr *LinkResolver) *Links {
	if c.String(magnet2torrentHostFlag) == "" {
		log.Info("links: off, MAGNET2TORRENT_SERVICE_HOST is not set")
		return nil
	}
	doors := splitDoors(c.String(linkDoorsFlag))
	if len(doors) == 0 {
		log.Info("links: off, LINK_DOORS is empty")
		return nil
	}
	log.Infof("links: on, LINK_DOORS=%s", strings.Join(doors, ","))
	listed := splitDoors(c.String(linkMediaDoorsFlag))
	var media []string // only a link door's callers reach the media check
	for _, d := range listed {
		if slices.Contains(doors, d) {
			media = append(media, d)
		} else {
			log.Warnf("link media: %s in LINK_MEDIA_DOORS is not in LINK_DOORS, so it can never be reached", d)
		}
	}
	switch {
	case len(listed) == 0:
		log.Info("link media: off, LINK_MEDIA_DOORS is empty")
	case len(media) == 0:
		log.Info("link media: off, no LINK_MEDIA_DOORS entry is in LINK_DOORS")
	default:
		log.Infof("link media: on, LINK_MEDIA_DOORS=%s", strings.Join(media, ","))
	}
	l := newLinks(m2t, doors)
	l.repeatKey = []byte(c.String(exportApiSecretFlag))
	for _, d := range media {
		l.mediaDoors[d] = true
	}
	if own := splitDoors(c.String(linkOwnHostsFlag)); len(own) > 0 {
		for _, h := range own {
			l.own[links.Site(h)] = true
		}
		log.Infof("link own hosts: %s", strings.Join(own, ","))
	} else {
		log.Info("link own hosts: none, LINK_OWN_HOSTS is empty: a file served by this service itself is stored, and link-seeder refuses to read it")
	}
	switch path := c.String(linkPlatformsFlag); {
	case lr == nil:
		log.Info("clips: off, LINK_RESOLVER_SERVICE_HOST is not set")
	case path == "":
		log.Info("clips: off, LINK_PLATFORMS_FILE is not set")
	case len(media) == 0: // clips open at media doors only
		log.Info("clips: off, link media is off")
	default:
		// Set only here: a nil *LinkResolver in l.lr would not be a nil interface.
		l.lr, l.plats = lr, platforms.NewFile(path, nil)
		log.Infof("clips: on, link-resolver %s:%d, platforms %s re-read every %s", lr.host, lr.port, path, platforms.Reload)
		l.plats.Enabled() // read the list now, so its line comes at start
	}
	return l
}

// newLinks takes doors in lower case; no media door is open.
func newLinks(m2t Magnet2TorrentGetter, doors []string) *Links {
	l := &Links{
		m2t:        m2t,
		doors:      map[string]bool{},
		mediaDoors: map[string]bool{},
		own:        map[string]bool{},
		probes: lazymap.New[*m2tp.ProbeReply](&lazymap.Config{
			Concurrency: 10,
			Expire:      60 * time.Second,
			Capacity:    64,
		}),
		// Concurrency 4 a replica: the slots of the resolver pod it is pinned to.
		resolves: lazymap.New[*lrp.ResolveReply](&lazymap.Config{
			Concurrency: 4,
			Expire:      60 * time.Second,
			Capacity:    64,
		}),
		limit: NewRateLimiterWith(linkRatePerSecond, linkRateBurst),
	}
	for _, d := range doors {
		l.doors[d] = true
	}
	// Every series at 0 from the start: increase() reads a series' first
	// sample as its baseline. Every kind takes every outcome: a torrent is
	// never created, and its series stay at 0.
	for _, door := range append([]string{linkDoorOther}, doors...) {
		for _, kind := range []string{linkKindTorrent, linkKindMedia, linkKindClip} {
			for _, outcome := range []string{outcomeOK, outcomeRefused, outcomeCanceled, outcomeError, outcomeFPMismatch} {
				linkInsertTotal.WithLabelValues(kind, outcome, door, "")
			}
			for code := range linkTexts {
				linkInsertTotal.WithLabelValues(kind, code, door, "")
			}
			for _, outcome := range []string{outcomeCreated, outcomeExisting, outcomeExistingMismatch} {
				for _, repeat := range []string{repeatFirst, repeatSelf, repeatOther, repeatUnknown} {
					linkInsertTotal.WithLabelValues(kind, outcome, door, repeat)
				}
			}
		}
	}
	return l
}

// WithRedis moves the insertion bucket into Redis, shared by the replicas.
func (l *Links) WithRedis(cl redis.UniversalClient) *Links {
	l.limit = l.limit.WithRedis(cl, linkRatePrefix)
	l.rdb = cl
	return l
}

// repeatOf says whether the caller is the first to insert the file at source
// key sk in a day, the same caller again, or another. The value kept is
// HMAC(EXPORT_API_SECRET, "link-repeat" 0x00 linkRateKey(cl)): without Redis
// or the secret (an empty key makes it a plain hash, which a guest's IPv4
// is recovered from by brute force), or when Redis fails or is slow, it is
// unknown and nothing is written.
func (l *Links) repeatOf(ctx context.Context, sk string, cl callerClaims) string {
	if l.rdb == nil || len(l.repeatKey) == 0 {
		return repeatUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, linkRepeatTimeout)
	defer cancel()
	h := hmac.New(sha256.New, l.repeatKey)
	h.Write([]byte("link-repeat\x00" + linkRateKey(cl)))
	v := hex.EncodeToString(h.Sum(nil))
	key := linkRepeatPrefix + sk
	ok, err := l.rdb.SetNX(ctx, key, v, linkRepeatTTL).Result()
	if err != nil {
		return repeatUnknown
	}
	if ok {
		return repeatFirst
	}
	got, err := l.rdb.Get(ctx, key).Result()
	switch {
	case err != nil:
		return repeatUnknown
	case got == v:
		return repeatSelf
	}
	return repeatOther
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

// linkIDPrefix starts a body that asks for the new version of a web link:
// link:<resource_id>.
const linkIDPrefix = "link:"

// isLinkBody: b, blanks around it dropped, starts with http://, https:// or
// link: in any case and is at most maxLinkLen long.
func isLinkBody(b []byte) bool {
	b = bytes.TrimSpace(b)
	head := bytes.ToLower(b[:min(len(b), len("https://"))])
	return len(b) <= maxLinkLen && (bytes.HasPrefix(head, []byte("http://")) || bytes.HasPrefix(head, []byte("https://")) ||
		bytes.HasPrefix(head, []byte(linkIDPrefix)))
}

// linkProbeKey is the probe map's key of a normalized address and pick. A
// media answer is kept apart: a door without media must not be given one.
func linkProbeKey(norm, pick string, media bool) string {
	sum := sha1.Sum([]byte(norm))
	key := hex.EncodeToString(sum[:]) + "/" + pick
	if media {
		key += "/media"
	}
	return key
}

// probe is magnet2torrent's answer to in, shared by the requests for key; it
// ends at the deadline of the insertion that starts it at the latest.
func (l *Links) probe(key string, in *m2tp.ProbeRequest, deadline time.Time) (*m2tp.ProbeReply, error) {
	return l.probes.Get(key, func() (*m2tp.ProbeReply, error) {
		cl, err := l.m2t.Get()
		if err != nil {
			return nil, err
		}
		// Not the request's context: whoever joined this probe would lose it
		// when the request that started it goes away.
		ctx, cancel := context.WithTimeout(context.Background(), linkProbeTimeout)
		defer cancel()
		ctx, cancelBudget := context.WithDeadline(ctx, deadline)
		defer cancelBudget()
		return cl.Probe(ctx, in)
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

// linkNote is what postLink counts beyond the answer: the kind, the outcome
// when the answer does not say it (outcome "": linkOutcome of the error) and
// the source key of a media file. link_changed is counted as fp_mismatch, so
// its own series stays at 0.
type linkNote struct{ kind, outcome, sk string }

// postLink answers a web address posted to /resource/ and counts it.
func (s *Web) postLink(g *gin.Context, body string, cl callerClaims) {
	door := strings.ToLower(cl.Domain)
	if !s.links.doors[door] {
		door = linkDoorOther
	}
	note := &linkNote{kind: linkKindTorrent}
	rr, err := s.openLink(g, body, cl, note)
	outcome, repeat := note.outcome, ""
	if outcome == "" {
		outcome = linkOutcome(err)
	}
	if outcome == outcomeCreated || outcome == outcomeExisting || outcome == outcomeExistingMismatch {
		repeat = s.links.repeatOf(g.Request.Context(), note.sk, cl)
	}
	linkInsertTotal.WithLabelValues(note.kind, outcome, door, repeat).Inc()
	if err != nil {
		f := log.Fields{"outcome": outcome, "kind": note.kind, "door": door}
		if src := linkSource(body); src != "" {
			f["source"] = src
		}
		log.WithFields(f).Info("link insert refused")
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, rr)
}

// admit lets cl's request through its door and the limiter, and says whether
// the door takes media files. fileOnly, a request that can only open a file
// (link:<ID>), is refused link_file at a door without media. A request
// refused here spends nothing; one admitted spends even when the map answers it.
func (l *Links) admit(cl callerClaims, fileOnly bool) (media bool, err error) {
	door := strings.ToLower(cl.Domain)
	if !l.doors[door] { // without X-Token the claim is empty: closed as well
		return false, linkError(http.StatusForbidden, codeLinkDoor)
	}
	media = l.mediaDoors[door]
	if fileOnly && !media {
		return false, linkError(http.StatusUnprocessableEntity, codeLinkFile)
	}
	if d, ok := l.limit.Take(linkRateKey(cl)); !ok {
		e := linkError(http.StatusTooManyRequests, codeLinkRate)
		e.RetryAfter = max(1, int(math.Ceil(d.Seconds())))
		return false, e
	}
	return media, nil
}

// openLink opens body, a web address or link:<ID>. Probe and Resolve get the
// address normalized: one file pasted in two spellings is one probe and one ID.
// A post of a platform the caller's door opens clips of goes to Resolve
// before Probe; an infohash pick there is a torrent of the post, picked from
// Probe's link_several after Resolve found no clip, and goes to Probe alone.
func (s *Web) openLink(g *gin.Context, body string, cl callerClaims, note *linkNote) (*ResourceResponse, error) {
	deadline := time.Now().Add(linkInsertBudget)
	if len(body) >= len(linkIDPrefix) && strings.EqualFold(body[:len(linkIDPrefix)], linkIDPrefix) {
		return s.openNewVersion(g, body[len(linkIDPrefix):], cl, note, deadline)
	}
	norm, err := links.Normalize(body)
	if errors.Is(err, links.ErrSigned) {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkSigned)
	} else if err != nil { // ErrAddress: no host, or a host no URL can carry
		return nil, errLinkParse
	}
	pick := strings.ToLower(g.Query("pick"))
	pickHash := len(pick) == 40 && sha1R.MatchString(pick)
	pickClip := clipPickRe.MatchString(pick)
	if pick != "" && !pickHash && !pickClip {
		return nil, errLinkPick
	}
	clip := s.links.clipsAt(norm, cl)
	if pickClip && !clip {
		return nil, errLinkPick
	}
	media, err := s.links.admit(cl, false)
	if err != nil {
		return nil, err
	}
	noClip := false // Resolve answered unsupported: the post has no clip
	if clip && !pickHash {
		// Ruling R9: a file's address on a platform host is opened as the file
		// it was before clips. Resolve only when Probe answers no media file;
		// the probe map keeps that answer for the Probe after unsupported.
		if pick == "" && mediaPath(norm) {
			rep, err := s.probeLink(g, norm, pick, media, deadline)
			if err != nil {
				return nil, err
			}
			// A source that did not answer in time is answered so, not passed
			// on to Resolve past the budget (ruling R22). m2t has no network
			// class: a failed connection is its timeout too.
			if rep.GetMedia() != nil || rep.GetRefusal().GetClass() == "timeout" {
				return s.answerProbe(g, norm, media, rep, cl, note)
			}
		}
		if rr, handled, err := s.openClip(g, norm, pick, cl, note, deadline); handled {
			return rr, err
		}
		noClip = true
	}
	rep, err := s.probeLink(g, norm, pick, media, deadline)
	if err != nil {
		return nil, err
	}
	// A post without a clip is read as a page (ruling R9): its none is about
	// a post, not a torrent page; every other answer is the page's.
	if noClip && rep.GetRefusal().GetClass() == "none" {
		note.kind = linkKindClip
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkClipNone)
	}
	return s.answerProbe(g, norm, media, rep, cl, note)
}

// probeLink is Probe's answer for norm and pick, or what its failure answers.
func (s *Web) probeLink(g *gin.Context, norm, pick string, media bool, deadline time.Time) (*m2tp.ProbeReply, error) {
	rep, err := s.links.probe(linkProbeKey(norm, pick, media), &m2tp.ProbeRequest{Url: norm, Pick: pick, Media: media}, deadline)
	if g.Request.Context().Err() != nil {
		return nil, errLinkCanceled
	}
	if err != nil {
		return nil, s.links.probeError(err)
	}
	return rep, nil
}

// openNewVersion answers link:<ID>, "open the new version": the source of
// the file stored under ID is probed again, past the map's answer to its
// address, and what it serves now is opened as a pasted address would be.
// No record, or a source that answers none (404, 410 or a page without a
// magnet), is link_gone: the file is no longer there. The address goes to
// Probe and into the new version's descriptor only.
func (s *Web) openNewVersion(g *gin.Context, id string, cl callerClaims, note *linkNote, deadline time.Time) (*ResourceResponse, error) {
	note.kind = linkKindMedia
	id = strings.ToLower(strings.TrimSpace(id))
	if !links.Is(id) {
		return nil, errLinkParse
	}
	if _, err := s.links.admit(cl, true); err != nil {
		return nil, err
	}
	d, err := s.rm.pullLink(g.Request.Context(), id)
	if status.Code(err) == codes.NotFound {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkGone)
	} else if err != nil {
		return nil, s.links.storeError(err)
	}
	if d.K == links.KindClip {
		return s.openClipVersion(g, id, d, cl, note, deadline)
	}
	if d.K != links.KindDirect {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkFile)
	}
	// Keyed by the ID, not the address: within the minute the map keeps an
	// insertion's answer, that answer is the version this request moves past.
	rep, err := s.links.probe("r/"+id, &m2tp.ProbeRequest{Url: d.Src, Media: true}, deadline)
	if g.Request.Context().Err() != nil {
		return nil, errLinkCanceled
	}
	if err != nil {
		return nil, s.links.probeError(err)
	}
	if r, ok := rep.GetResult().(*m2tp.ProbeReply_Refusal); ok && r.Refusal.GetClass() == "none" {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkGone)
	}
	rr, err := s.answerProbe(g, d.Src, true, rep, cl, note)
	return rr, versionError(err)
}

// versionError is err on link:<ID>, where link_changed is link_norange: other
// bytes under the stored size and validator, which do not pin the content,
// and link_changed would send the caller here again.
func versionError(err error) error {
	var ae *apiError
	if errors.As(err, &ae) && ae.Code == codeLinkChanged {
		return linkError(http.StatusUnprocessableEntity, codeLinkNoRange)
	}
	return err
}

// answerProbe is what Probe's answer for norm opens: a torrent is stored as a
// posted one, a media file as a descriptor when the caller's door takes media.
func (s *Web) answerProbe(g *gin.Context, norm string, media bool, rep *m2tp.ProbeReply, cl callerClaims, note *linkNote) (*ResourceResponse, error) {
	var b []byte
	switch res := rep.GetResult().(type) {
	case *m2tp.ProbeReply_Torrent:
		b = res.Torrent
	case *m2tp.ProbeReply_Magnet:
		b = []byte(res.Magnet)
	case *m2tp.ProbeReply_Candidates:
		e := linkError(http.StatusUnprocessableEntity, codeLinkSeveral)
		for _, c := range res.Candidates.GetItems() {
			e.Candidates = append(e.Candidates, LinkCandidate{Name: c.GetName(), Size: c.GetSize(), InfoHash: c.GetInfohash(), Pick: c.GetInfohash()})
		}
		return nil, e
	case *m2tp.ProbeReply_Media:
		note.kind = linkKindMedia
		if !media { // the caller's door takes no media: nothing is stored, whatever m2t sent
			return nil, linkError(http.StatusUnprocessableEntity, codeLinkFile)
		}
		// A file of ours (a torrent's file on THP): only now, so a page of ours
		// with a magnet still opens as a torrent.
		if u, err := url.Parse(norm); err == nil && s.links.own[links.Site(u.Hostname())] {
			return nil, linkError(http.StatusUnprocessableEntity, codeLinkOwn)
		}
		return s.storeLink(g, norm, res.Media, cl, note)
	case *m2tp.ProbeReply_Refusal:
		code := "link_" + res.Refusal.GetClass()
		if !linkRefusals[code] {
			code = codeLinkRefused
		}
		if code == codeLinkFile || code == codeLinkNoRange || code == codeLinkType {
			note.kind = linkKindMedia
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

// linkSource is the site body, an http(s) address, leads to for the log of a
// refusal: the registrable domain of its host (eTLD+1 by the ICANN section of
// the public suffix list, lower case), or "ip" for an IP address. A hosting
// platform's suffix is the site: alice.github.io logs github.io. Subdomain,
// port, userinfo, path, query and fragment are the user's and never logged;
// "" for link:<ID>, another scheme, an address that does not parse, has no
// host or no registrable domain (localhost, co.uk).
func linkSource(body string) string {
	u, err := url.Parse(strings.TrimSpace(body))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") { // Parse lowers the scheme
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	// A last label that starts with a digit makes the host IPv4 to a browser
	// (127.1, 10.0x1); no top-level domain does.
	last := host[strings.LastIndexByte(host, '.')+1:]
	if _, err := netip.ParseAddr(host); err == nil || last != "" && last[0] >= '0' && last[0] <= '9' {
		return "ip"
	}
	// A private suffix (r2.dev, duckdns.org, github.io) gives its tenant to
	// eTLD+1, and the tenant is the user's: climb to an ICANN suffix or a
	// single label, and keep the one label before it.
	ps, icann := publicsuffix.PublicSuffix(host)
	for !icann && strings.Contains(ps, ".") {
		ps, icann = publicsuffix.PublicSuffix(ps[strings.IndexByte(ps, '.')+1:])
	}
	rest, ok := strings.CutSuffix(host, "."+ps)
	if l := rest[strings.LastIndexByte(rest, '.')+1:]; ok && l != "" {
		return l + "." + ps
	}
	return ""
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
