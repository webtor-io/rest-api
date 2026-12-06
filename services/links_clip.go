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

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/lazymap"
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
	door := strings.ToLower(cl.Domain)
	if l.lr == nil || l.plats == nil || !l.mediaDoors[door] {
		return false
	}
	u, err := url.Parse(norm)
	if err != nil {
		return false
	}
	r, ok := l.plats.Match(u.Hostname())
	return ok && (len(r.Doors) == 0 || slices.ContainsFunc(r.Doors, func(d string) bool { return strings.EqualFold(d, door) }))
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

// resolve is link-resolver's answer to in, shared by the requests for key.
func (l *Links) resolve(key string, in *lrp.ResolveRequest) (*lrp.ResolveReply, error) {
	return l.resolves.Get(key, func() (*lrp.ResolveReply, error) {
		cl, err := l.lr.Get()
		if err != nil {
			return nil, err
		}
		// Not the request's context: whoever joined this resolve would lose it
		// when the request that started it goes away.
		ctx, cancel := context.WithTimeout(context.Background(), linkResolveTimeout)
		defer cancel()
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
	case "unavailable", "login", "geo":
		return linkError(http.StatusUnprocessableEntity, codeLinkClipUnavailable)
	case "no_format":
		return linkError(http.StatusUnprocessableEntity, codeLinkClipNoFormat)
	case "norange":
		return linkError(http.StatusUnprocessableEntity, codeLinkNoRange)
	case "signed":
		return linkError(http.StatusUnprocessableEntity, codeLinkSigned)
	case "local":
		return linkError(http.StatusUnprocessableEntity, codeLinkLocal)
	case "network", "timeout":
		return linkError(http.StatusUnprocessableEntity, codeLinkTimeout)
	case "rate_limited", "refused": // the platform's: its breaker opens for the window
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
// off the list: a post with a magnet opens its torrent.
func (s *Web) openClip(g *gin.Context, norm, pick string, cl callerClaims, note *linkNote) (rr *ResourceResponse, handled bool, err error) {
	rep, err := s.links.resolve(clipResolveKey(norm, pick), &lrp.ResolveRequest{Url: norm, Pick: pick})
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
