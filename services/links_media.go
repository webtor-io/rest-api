package services

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	m2tp "github.com/webtor-io/magnet2torrent/proto"
	"github.com/webtor-io/torrent-store/links"
	tsp "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// cacheControl is a descriptor's cc of what the source said: nil without
// no-store and max-age. The descriptor cannot tell max-age=0 from no max-age
// (omitempty): max-age=0 is written as nostore.
func cacheControl(nostore bool, maxage *int64) *links.CacheControl {
	if !nostore && maxage == nil {
		return nil
	}
	var age int64
	if maxage != nil {
		age = *maxage
	}
	return &links.CacheControl{NoStore: nostore || age == 0, MaxAge: age}
}

// linkDescriptor is the descriptor of the media file m2t probed at norm, its
// ID, and links.Verify's verdict on the two.
func linkDescriptor(norm string, m *m2tp.ProbeMedia) (*links.Descriptor, string, error) {
	d := &links.Descriptor{V: 1, K: links.KindDirect, SK: links.SourceKey(norm), Src: norm, Size: m.GetSize(),
		Type: m.GetType(), Name: m.GetName(), ETag: m.GetEtag(), MTime: m.GetMtime(), FP: m.GetFp(),
		CC: cacheControl(m.GetNostore(), m.Maxage)}
	id := d.ID()
	return d, id, links.Verify(id, d)
}

// pushLink stores the descriptor b for u.
func (s *ResourceMap) pushLink(ctx context.Context, b []byte, u Uploader) (*tsp.PushLinkReply, error) {
	ts, err := s.ts.Get()
	if err != nil {
		return nil, errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, s.torrentStoreTimeout)
	defer cancel()
	return ts.PushLink(ctx, &tsp.PushLinkRequest{Descriptor_: b, Caller: u.caller(), Source: u.Source})
}

// pullLink is the descriptor stored under id.
func (s *ResourceMap) pullLink(ctx context.Context, id string) (*links.Descriptor, error) {
	ts, err := s.ts.Get()
	if err != nil {
		return nil, errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, s.torrentStoreTimeout)
	defer cancel()
	rep, err := ts.PullLink(ctx, &tsp.PullLinkRequest{Id: id, Caller: internalCaller()})
	if err != nil {
		return nil, err
	}
	d, err := links.Parse(rep.GetDescriptor_())
	if err != nil {
		return nil, errors.Wrap(err, "PullLink")
	}
	return d, nil
}

// storeLink stores the media file m2t probed at norm for the caller and
// answers its resource.
func (s *Web) storeLink(g *gin.Context, norm string, m *m2tp.ProbeMedia, cl callerClaims, note *linkNote) (*ResourceResponse, error) {
	d, id, err := linkDescriptor(norm, m)
	if err != nil { // m2t's media table and links' differ
		log.WithError(err).WithField("type", m.GetType()).Warn("links: the probe's media does not pass links.Verify")
		return nil, linkError(http.StatusUnprocessableEntity, codeLinkType)
	}
	return s.storeDescriptor(g, d, id, cl, note)
}

// storeDescriptor stores d, which links.Verify passed under id, for the
// caller and answers its resource. The first descriptor stored under an ID is
// the last: a later one with other bytes is answered by what the stored one
// says.
func (s *Web) storeDescriptor(g *gin.Context, d *links.Descriptor, id string, cl callerClaims, note *linkNote) (*ResourceResponse, error) {
	note.sk = d.SK
	b, err := links.Encode(d)
	if err != nil {
		return nil, err
	}
	if len(b) > links.MaxDescriptor { // a long ETag or address: the store's Parse refuses it
		return nil, errLinkParse
	}
	ctx := g.Request.Context()
	var outcome string
	rep, err := s.rm.pushLink(ctx, b, cl.uploader())
	switch {
	case err == nil:
		outcome = rep.GetOutcome()
	case status.Code(err) == codes.AlreadyExists:
		was, err := s.rm.pullLink(ctx, id)
		if err != nil {
			return nil, s.links.storeError(err)
		}
		if was.FP != d.FP || was.Size != d.Size {
			note.outcome = outcomeFPMismatch
			return nil, linkError(http.StatusUnprocessableEntity, codeLinkChanged)
		}
		outcome = outcomeExisting
		if was.Name != d.Name {
			outcome = outcomeExistingMismatch
		}
	default:
		return nil, s.links.storeError(err)
	}
	// The name is the stored one; the ID is ours: the store checks it with
	// the same package and PushLinkRequest carries none.
	rr, err := s.manifestResponse(g, id)
	if err != nil {
		return nil, err
	}
	note.outcome = outcome // only now: a failed answer counts as what it is
	return rr, nil
}

// storeError is what a failed PushLink or PullLink answers. Only the code is
// logged: the store's message may name the address.
func (l *Links) storeError(err error) error {
	if _, ok := status.FromError(err); !ok { // ours: errStoreUnavailable, a descriptor that does not parse
		return err
	}
	var ae *apiError
	if e := fromStore(err, false); errors.As(e, &ae) { // host_denied is link_door (LINK_DENY_HOSTS)
		return e
	}
	switch code := status.Code(err); code {
	case codes.Unimplemented:
		l.noPushLink.Do(func() {
			log.Warn("links: torrent-store has no PushLink: every file link is refused with link_file until it is upgraded or LINK_MEDIA_DOORS is emptied")
		})
		return linkError(http.StatusUnprocessableEntity, codeLinkFile)
	case codes.PermissionDenied:
		return linkError(http.StatusForbidden, codeLinkBlocked)
	case codes.InvalidArgument: // rest-api ran links.Verify itself: the two run different versions of links
		return errors.Errorf("torrent-store refused a link descriptor: %s", code)
	default:
		return errors.WithMessagef(errStoreUnavailable, "torrent-store %s", code)
	}
}
