package services

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
	tsp "github.com/webtor-io/torrent-store/proto"
)

const (
	fpABC      = "53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"
	idClipA    = "a71016d62482a5939f139a2e6119b74b34ee2998"
	idClipB    = "a71016d6248214a26415ee5f83954927482b2d92"
	canonClipA = `{"v":1,"k":"clip","sk":"8807970d6046f5f17e315c31eb29343685980bb2","plat":"example","key":"abc123","page":"https://video.example.org/p/abc123","fmt":"http-720p","size":12582912,"type":"video/mp4","name":"Launch.mp4","etag":"\"5f3a\"","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`
	canonClipB = `{"v":1,"k":"clip","sk":"d1ae0d4a65da7773fd800cb220678c55093d333d","plat":"example","key":"c1/42","item":2,"page":"https://example.net/c1/42","fmt":"hd","size":734003,"type":"video/mp4","name":"c1 42.mp4","desc":"a post","mtime":"Tue, 03 Nov 2026 10:00:00 GMT","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`
)

// clipA and clipB are what link-resolver answers for the contract's vectors A and B.
func clipA() *lrp.Clip {
	return &lrp.Clip{Plat: "example", Key: "abc123", Page: "https://video.example.org/p/abc123", Fmt: "http-720p",
		Size: 12582912, Type: "video/mp4", Name: "Launch.mp4", Etag: `"5f3a"`, Fp: fpABC}
}

func clipB() *lrp.Clip {
	return &lrp.Clip{Plat: "example", Key: "c1/42", Item: 2, Page: "https://example.net/c1/42", Fmt: "hd",
		Size: 734003, Type: "video/mp4", Name: "c1 42.mp4", Desc: "a post", Mtime: "Tue, 03 Nov 2026 10:00:00 GMT", Fp: fpABC}
}

// clipFiles is torrent-store's Files answer for clip A.
func clipFiles() *tsp.FilesReply {
	public := false
	return &tsp.FilesReply{Name: "Launch.mp4", Private: &public, Files: []*tsp.FileInfo{{Path: []string{"Launch.mp4"}, Length: 12582912}},
		Link: &tsp.LinkInfo{Kind: "clip", Host: "video.example.org", Fp: fpABC,
			Fph: "2ad5da85401e566703921916238c70cdb596565bb1bdd246a018ea1a6265fd7c", Secure: true, Strong: true}}
}

// storedClip mocks PushLink → outcome and Files(id) → clipFiles().
func storedClip(ts *TorrentStoreClientMock, id, outcome string) {
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Id: id, Outcome: outcome}, nil)
	ts.On("Files", mock.Anything, filesOf(id), mock.Anything).Return(clipFiles(), nil)
}

// clipCtx is the gin context of a POST /resource/.
func clipCtx() *gin.Context {
	g, _ := gin.CreateTestContext(httptest.NewRecorder())
	g.Request = httptest.NewRequest("POST", "/resource/", nil)
	return g
}

func TestClipDescriptorVector(t *testing.T) {
	for _, c := range []struct {
		name      string
		clip      *lrp.Clip
		id, canon string
	}{{"A", clipA(), idClipA, canonClipA}, {"B", clipB(), idClipB, canonClipB}} {
		t.Run(c.name, func(t *testing.T) {
			d, id, err := clipDescriptor(c.clip)
			require.NoError(t, err)
			assert.Equal(t, c.id, id)
			b, err := links.Encode(d)
			require.NoError(t, err)
			assert.Equal(t, c.canon, string(b))
		})
	}
	t.Run("CC", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			nostore bool
			maxage  *int64
			want    *links.CacheControl
		}{
			{"no-store and max-age", true, proto.Int64(600), &links.CacheControl{NoStore: true, MaxAge: 600}},
			{"max-age=0", false, proto.Int64(0), &links.CacheControl{NoStore: true}},
			{"neither", false, nil, nil},
		} {
			clip := clipA()
			clip.Nostore, clip.Maxage = c.nostore, c.maxage
			d, _, err := clipDescriptor(clip)
			require.NoError(t, err, c.name)
			assert.Equal(t, c.want, d.CC, c.name)
		}
	})
	t.Run("merged format", func(t *testing.T) {
		clip := clipA()
		clip.Fmt = "137+140"
		_, _, err := clipDescriptor(clip)
		assert.True(t, errors.Is(err, links.ErrInvalid), "%v", err)
	})
}

func TestStoreClip(t *testing.T) {
	webtor := []string{"webtor.io"}
	cl := callerClaims{UID: uidA, Domain: "webtor.io"}
	file := filepath.Join(t.TempDir(), "platforms.json")
	require.NoError(t, os.WriteFile(file, []byte(platformsJSON()), 0o644))
	clipWeb := func(t *testing.T) (*Web, *TorrentStoreClientMock) {
		_, w, ts := mediaWeb(t, NewMagnet2TorrentMock(), webtor, webtor)
		w.links.plats = platforms.NewFile(file, nil) // "example" over example.org
		return w, ts
	}
	// pulled mocks PushLink → AlreadyExists and PullLink(idClipA) → clip A changed by mod.
	pulled := func(t *testing.T, ts *TorrentStoreClientMock, mod func(c *lrp.Clip)) {
		c := clipA()
		mod(c)
		d, _, err := clipDescriptor(c)
		require.NoError(t, err)
		b, err := links.Encode(d)
		require.NoError(t, err)
		ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, ""))
		ts.On("PullLink", mock.Anything, mock.MatchedBy(func(in *tsp.PullLinkRequest) bool { return in.GetId() == idClipA }),
			mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
	}
	assertAPIError := func(t *testing.T, err error, code string) {
		t.Helper()
		var ae *apiError
		require.True(t, errors.As(err, &ae), "%v", err)
		assert.Equal(t, http.StatusUnprocessableEntity, ae.Status)
		assert.Equal(t, code, ae.Code)
	}
	// assertClipWarned: one warning, naming the platform, and no log names the post.
	assertClipWarned := func(t *testing.T, hook *logtest.Hook, plat string) {
		t.Helper()
		warns := 0
		for _, e := range hook.AllEntries() {
			s, err := e.String()
			require.NoError(t, err)
			for _, post := range []string{"abc123", "example.org", "example.net"} {
				assert.NotContains(t, s, post)
			}
			if e.Level == log.WarnLevel {
				warns++
				assert.Equal(t, plat, e.Data["platform"])
			}
		}
		assert.Equal(t, 1, warns)
	}

	t.Run("created", func(t *testing.T) {
		w, ts := clipWeb(t)
		storedClip(ts, idClipA, "created")
		note := &linkNote{}
		rr, err := w.storeClip(clipCtx(), clipA(), cl, note)
		require.NoError(t, err)
		assert.Equal(t, idClipA, rr.ID)
		require.NotNil(t, rr.Link)
		assert.Equal(t, "clip", rr.Link.Kind)
		assert.Equal(t, "video.example.org", rr.Link.Host)
		assert.Empty(t, rr.MagnetURI)
		assert.Equal(t, "created", note.outcome)
		assert.Equal(t, "8807970d6046f5f17e315c31eb29343685980bb2", note.sk)
		pushed := pushedLinks(ts)
		require.Len(t, pushed, 1)
		assert.Equal(t, canonClipA, string(pushed[0].GetDescriptor_()))
		assert.Equal(t, uidA, pushed[0].GetCaller().GetUid())
		assert.Equal(t, "site", pushed[0].GetSource())
	})
	t.Run("same content, other name", func(t *testing.T) {
		w, ts := clipWeb(t)
		pulled(t, ts, func(c *lrp.Clip) { c.Name = "Other.mp4" })
		ts.On("Files", mock.Anything, filesOf(idClipA), mock.Anything).Return(clipFiles(), nil)
		note := &linkNote{}
		_, err := w.storeClip(clipCtx(), clipA(), cl, note)
		require.NoError(t, err)
		assert.Equal(t, "existing_mismatch", note.outcome)
	})
	t.Run("other content", func(t *testing.T) {
		w, ts := clipWeb(t)
		pulled(t, ts, func(c *lrp.Clip) { c.Fp = strings.Repeat("e", 64) })
		note := &linkNote{}
		_, err := w.storeClip(clipCtx(), clipA(), cl, note)
		assertAPIError(t, err, "link_changed")
		assert.Equal(t, "fp_mismatch", note.outcome)
	})
	t.Run("does not verify", func(t *testing.T) {
		w, ts := clipWeb(t)
		hook := logtest.NewGlobal()
		defer hook.Reset()
		c := clipA()
		c.Name = "Launch.mkv"
		_, err := w.storeClip(clipCtx(), c, cl, &linkNote{})
		assertAPIError(t, err, "link_clip_broken")
		assertNoPushLink(t, ts)
		assertClipWarned(t, hook, "example")
	})
	// page is not in the ID: the resolver's page must lie on a host of the
	// rule its plat names, an enabled one.
	for _, c := range []struct {
		name string
		mod  func(c *lrp.Clip)
	}{
		{"page outside its platform", func(c *lrp.Clip) { c.Page = "https://example.net/p/abc123" }},
		{"platform not in the list", func(c *lrp.Clip) { c.Plat = "other" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, ts := clipWeb(t)
			hook := logtest.NewGlobal()
			defer hook.Reset()
			clip := clipA()
			c.mod(clip)
			_, _, err := clipDescriptor(clip)
			require.NoError(t, err) // links.Verify takes it: only the platform list refuses
			_, err = w.storeClip(clipCtx(), clip, cl, &linkNote{})
			assertAPIError(t, err, "link_clip_broken")
			assertNoPushLink(t, ts)
			assertClipWarned(t, hook, clip.Plat)
		})
	}
}
