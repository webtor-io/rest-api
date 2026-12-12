package services

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/lazymap"
	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// clipDescriptor is the descriptor of the clip link-resolver read, its ID,
// and links.Verify's verdict on the two.
func clipDescriptor(c *lrp.Clip) (*links.Descriptor, string, error) {
	item := int(c.GetItem())
	d := &links.Descriptor{V: 1, K: links.KindClip, SK: links.ClipKey(c.GetPlat(), c.GetKey(), item),
		Plat: c.GetPlat(), Key: c.GetKey(), Item: item, Page: c.GetPage(), Fmt: c.GetFmt(),
		Size: c.GetSize(), Type: c.GetType(), Name: c.GetName(), Desc: c.GetDesc(), ETag: c.GetEtag(), MTime: c.GetMtime(), FP: c.GetFp(),
		CC: cacheControl(c.GetNostore(), c.Maxage)}
	id := d.ID()
	return d, id, links.Verify(id, d)
}

// storeClip stores the clip link-resolver read for the caller and answers its
// resource, as storeLink a media file. Only the platform is logged: the key
// and the page name the post.
func (s *Web) storeClip(g *gin.Context, c *lrp.Clip, cl callerClaims, note *linkNote) (*ResourceResponse, error) {
	d, id, err := clipDescriptor(c)
	if err != nil { // the resolver runs links.Verify on its clip too: the two run different versions of links
		log.WithField("platform", c.GetPlat()).WithError(err).Warn("links: the resolver's clip does not pass links.Verify")
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkClipBroken)
	}
	// The page is not in the ID (one post under two hosts is one clip), and
	// the store cannot know the platform list: here, at the only writer, the
	// page must lie on a host of the enabled rule plat names. A name without
	// one gives the zero Rule, which covers no host.
	if r, _ := s.links.plats.Rule(d.Plat); !r.Covers(d.Host()) {
		log.WithField("platform", d.Plat).Warn("links: the resolver's clip page is not on a host of its platform")
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkClipBroken)
	}
	return s.storeDescriptor(g, d, id, cl, note)
}

// clipsAt reports whether the caller's door opens clips at norm: link-resolver
// and the platform list are there, the door takes media files, and an enabled
// rule covers norm's host and serves the door.
func (l *Links) clipsAt(norm string, cl callerClaims) bool {
	u, err := url.Parse(norm)
	if err != nil {
		return false
	}
	r, ok := l.plats.Match(u.Hostname()) // a nil list has no rule
	return ok && l.clipsBy(r, cl)
}

// clipsOf is clipsAt for the enabled rule named plat: link:<ID> of a clip.
func (l *Links) clipsOf(plat string, cl callerClaims) bool {
	r, ok := l.plats.Rule(plat)
	return ok && l.clipsBy(r, cl)
}

// clipsBy reports whether the caller's door opens clips under the enabled
// rule r: link-resolver is there, the door takes media files and r serves it.
func (l *Links) clipsBy(r platforms.Rule, cl callerClaims) bool {
	door := strings.ToLower(cl.Domain)
	return l.lr != nil && l.mediaDoors[door] &&
		(len(r.Doors) == 0 || slices.ContainsFunc(r.Doors, func(d string) bool { return strings.EqualFold(d, door) }))
}

// mediaPath reports whether norm's path ends in the extension of a video or
// audio file rest-api plays (ruling R9). That table holds every extension of
// links' type table, which links does not export; for its few others m2t
// answers no media file, and Resolve still follows.
func mediaPath(norm string) bool {
	u, err := url.Parse(norm)
	if err != nil {
		return false
	}
	f := getMediaFormatByExt(strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), ".")))
	return f == Video || f == Audio
}

// clipResolveKey is the resolve map's key of a normalized address and pick.
func clipResolveKey(norm, pick string) string {
	sum := sha1.Sum([]byte(norm))
	return "c/" + hex.EncodeToString(sum[:]) + "/" + pick
}

// resolve is link-resolver's answer to in, shared by the requests for key; it
// ends at the deadline of the insertion that starts it at the latest.
func (l *Links) resolve(key string, in *lrp.ResolveRequest, deadline time.Time) (*lrp.ResolveReply, error) {
	return l.resolves.Get(key, func() (*lrp.ResolveReply, error) {
		cl, err := l.lr.Get()
		if err != nil {
			return nil, err
		}
		// Not the request's context: whoever joined this resolve would lose it
		// when the request that started it goes away.
		ctx, cancel := context.WithTimeout(context.Background(), linkResolveTimeout)
		defer cancel()
		ctx, cancelBudget := context.WithDeadline(ctx, deadline)
		defer cancelBudget()
		return cl.Resolve(ctx, in)
	})
}

// resolveError is what a failed Resolve answers. Only the code is logged:
// nothing says the message leaves the address out.
func resolveError(err error) error {
	var pe *lazymap.PanicError
	if errors.As(err, &pe) { // errorHandler logs and counts it
		return err
	}
	switch status.Code(err) {
	case codes.ResourceExhausted:
		// Without one of the resolver's reasons it is not a busy resolver: a 503.
		if info, _ := errorInfoOf(err); info.GetReason() == reasonResolverBusy || info.GetReason() == reasonPlatformBreaker {
			e := linkError(http.StatusTooManyRequests, codeLinkBusy)
			e.RetryAfter = linkBusyRetryAfter
			if n, err := strconv.Atoi(info.GetMetadata()["retry_after"]); err == nil && n >= 1 {
				e.RetryAfter = min(n, clipBreakerRetryAfter)
			}
			return e
		}
	case codes.DeadlineExceeded: // ruling R3: as on Probe, and no Probe after it
		return linkError(http.StatusUnprocessableEntity, codeLinkTimeout)
	}
	return errors.WithMessagef(errLinkResolver, "Resolve %s", status.Code(err))
}

// clipRefusal is what link-resolver's refusal class answers. A class this
// version does not know is link_clip_broken: link_refused's text, about pages
// behind a sign-in, is wrong for a clip.
func clipRefusal(class string) *apiError {
	switch class {
	// refused, a 401/403 of the platform, opens no breaker by itself: the post
	// is closed to us, and a retry gets the same answer (ruling R18).
	case "unavailable", "login", "geo", "refused":
		return linkError(http.StatusUnprocessableEntity, codeLinkClipUnavailable)
	case "no_format":
		return linkError(http.StatusUnprocessableEntity, codeLinkClipNoFormat)
	case "norange":
		return linkError(http.StatusUnprocessableEntity, codeLinkNoRange)
	case "signed": // the post is behind the rule's secret pattern: links.Normalize let it through
		return linkError(http.StatusUnprocessableEntity, codeLinkClipPrivate)
	case "local":
		return linkError(http.StatusUnprocessableEntity, codeLinkLocal)
	case "network", "timeout":
		return linkError(http.StatusUnprocessableEntity, codeLinkTimeout)
	case "rate_limited": // the platform's: its breaker opens for the window
		e := linkError(http.StatusTooManyRequests, codeLinkBusy)
		e.RetryAfter = clipBreakerRetryAfter
		return e
	}
	return linkError(http.StatusUnprocessableEntity, codeLinkClipBroken)
}

// answerResolve is what Resolve's answer opens: a clip is stored for the caller.
func (s *Web) answerResolve(g *gin.Context, rep *lrp.ResolveReply, cl callerClaims, note *linkNote) (*ResourceResponse, error) {
	switch res := rep.GetResult().(type) {
	case *lrp.ResolveReply_Clip:
		return s.storeClip(g, res.Clip, cl, note)
	case *lrp.ResolveReply_Candidates:
		e := &apiError{Status: http.StatusUnprocessableEntity, Code: codeLinkSeveral, Msg: "this post has several clips: pick one with ?pick=<number>"}
		for i, c := range res.Candidates.GetItems() {
			e.Candidates = append(e.Candidates, LinkCandidate{Name: c.GetTitle(), Pick: strconv.Itoa(i), Duration: int(c.GetDuration())})
		}
		return nil, e
	case *lrp.ResolveReply_Refusal:
		return nil, clipRefusal(res.Refusal.GetClass())
	}
	return nil, errLinkResolver // no result: not a link-resolver this version speaks to
}

// openClip answers the post at norm through Resolve; handled is false when
// the post has no clip (unsupported) and the address goes to Probe, as one
// off the list: a post with a magnet opens its torrent, one with nothing is
// link_clip_none (openLink).
func (s *Web) openClip(g *gin.Context, norm, pick string, cl callerClaims, note *linkNote, deadline time.Time) (rr *ResourceResponse, handled bool, err error) {
	rep, err := s.links.resolve(clipResolveKey(norm, pick), &lrp.ResolveRequest{Url: norm, Pick: pick}, deadline)
	gone := g.Request.Context().Err() != nil
	unsupported := err == nil && rep.GetRefusal().GetClass() == "unsupported"
	if !gone && unsupported && pick == "" {
		return nil, false, nil
	}
	note.kind = linkKindClip
	switch {
	case gone:
		return nil, true, errLinkCanceled
	case err != nil:
		return nil, true, resolveError(err)
	case unsupported: // a picked clip of a set that is gone; Probe takes no position
		return nil, true, linkError(http.StatusUnprocessableEntity, codeLinkClipUnavailable)
	}
	rr, err = s.answerResolve(g, rep, cl, note)
	return rr, true, err
}

// openClipVersion answers link:<ID> of the clip d: its post is read again for
// the entry d names, past the map's answer to the post's address, and what it
// serves now is opened as a posted clip would be. The page goes to Resolve only.
func (s *Web) openClipVersion(g *gin.Context, id string, d *links.Descriptor, cl callerClaims, note *linkNote, deadline time.Time) (*ResourceResponse, error) {
	note.kind = linkKindClip
	if !s.links.clipsOf(d.Plat, cl) {
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkPlatform)
	}
	// Keyed by the ID, as Probe on link:<ID> of a file.
	rep, err := s.links.resolve("rc/"+id, &lrp.ResolveRequest{Url: d.Page, Key: d.Key, Item: int32(d.Item)}, deadline)
	if g.Request.Context().Err() != nil {
		return nil, errLinkCanceled
	}
	if err != nil {
		return nil, resolveError(err)
	}
	switch rep.GetRefusal().GetClass() {
	case "unavailable", "login", "geo", "unsupported":
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkGone)
	}
	if rep.GetCandidates() != nil { // with a key the resolver answers its entry: not the contract
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkClipBroken)
	}
	rr, err := s.answerResolve(g, rep, cl, note)
	return rr, versionError(err)
}
