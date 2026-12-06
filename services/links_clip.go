package services

import (
	"net/http"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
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
