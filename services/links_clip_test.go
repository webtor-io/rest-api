package services

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	m2tp "github.com/webtor-io/magnet2torrent/proto"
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
	storeWeb := func(t *testing.T) (*Web, *TorrentStoreClientMock) {
		_, w, ts := clipWeb(t, NewMagnet2TorrentMock(), nil, webtor, webtor, platformsJSON()) // "example" over example.org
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
		w, ts := storeWeb(t)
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
		w, ts := storeWeb(t)
		pulled(t, ts, func(c *lrp.Clip) { c.Name = "Other.mp4" })
		ts.On("Files", mock.Anything, filesOf(idClipA), mock.Anything).Return(clipFiles(), nil)
		note := &linkNote{}
		_, err := w.storeClip(clipCtx(), clipA(), cl, note)
		require.NoError(t, err)
		assert.Equal(t, "existing_mismatch", note.outcome)
	})
	t.Run("other content", func(t *testing.T) {
		w, ts := storeWeb(t)
		pulled(t, ts, func(c *lrp.Clip) { c.Fp = strings.Repeat("e", 64) })
		note := &linkNote{}
		_, err := w.storeClip(clipCtx(), clipA(), cl, note)
		assertAPIError(t, err, "link_changed")
		assert.Equal(t, "fp_mismatch", note.outcome)
	})
	t.Run("does not verify", func(t *testing.T) {
		w, ts := storeWeb(t)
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
			w, ts := storeWeb(t)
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

const clipPage = "https://video.example.org/p/abc123"

// resolving is a link-resolver whose Resolve is f; it keeps every request.
type resolving struct {
	lrp.LinkResolverClient
	mu   sync.Mutex
	reqs []*lrp.ResolveRequest
	f    func(ctx context.Context, in *lrp.ResolveRequest) (*lrp.ResolveReply, error)
}

func (r *resolving) Resolve(ctx context.Context, in *lrp.ResolveRequest, _ ...grpc.CallOption) (*lrp.ResolveReply, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, in)
	r.mu.Unlock()
	return r.f(ctx, in)
}

func (r *resolving) Get() (lrp.LinkResolverClient, error) { return r, nil }

func (r *resolving) calls() []*lrp.ResolveRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

// resolves is a link-resolver whose Resolve answers rep, err.
func resolves(rep *lrp.ResolveReply, err error) *resolving {
	return &resolving{f: func(context.Context, *lrp.ResolveRequest) (*lrp.ResolveReply, error) { return rep, err }}
}

func clipOut(c *lrp.Clip) *lrp.ResolveReply {
	return &lrp.ResolveReply{Result: &lrp.ResolveReply_Clip{Clip: c}}
}

func refusedClip(class string) *lrp.ResolveReply {
	return &lrp.ResolveReply{Result: &lrp.ResolveReply_Refusal{Refusal: &lrp.Refusal{Class: class}}}
}

// clipWeb is mediaWeb with clips on: lr (nil: no resolver) and a platform list
// file holding list ("": no file), read with time.Now.
func clipWeb(t *testing.T, m2t Magnet2TorrentGetter, lr *resolving, doors, media []string, list string) (http.Handler, *Web, *TorrentStoreClientMock) {
	t.Helper()
	h, w, ts := mediaWeb(t, m2t, doors, media)
	if lr != nil { // a nil *resolving in the interface would not be nil
		w.links.lr = lr
	}
	if list != "" {
		file := filepath.Join(t.TempDir(), "platforms.json")
		require.NoError(t, os.WriteFile(file, []byte(list), 0o644))
		w.links.plats = platforms.NewFile(file, nil)
	}
	return h, w, ts
}

func clipInserts(outcome, door, repeat string) prometheus.Counter {
	return linkInsertTotal.WithLabelValues(linkKindClip, outcome, door, repeat)
}

// What each answer of Resolve becomes on a post of a listed platform, and what it counts.
func TestClipOutcomes(t *testing.T) {
	type row struct {
		name       string
		rep        *lrp.ResolveReply
		err        error
		status     int
		body       string
		outcome    string
		retryAfter string
	}
	const (
		unavailableJSON = `{"error":"this clip is not available without signing in to the site, or it was removed","code":"link_clip_unavailable"}`
		brokenJSON      = `{"error":"clips of this site cannot be opened right now: try again later","code":"link_clip_broken"}`
		timeoutJSON     = `{"error":"the site did not answer in time","code":"link_timeout"}`
		busyJSON        = `{"error":"busy: try again in a minute","code":"link_busy"}`
		resolverJSON    = `{"error":"link-resolver unavailable"}`
	)
	busy := func(reason string, md map[string]string) error {
		return infoErrMeta(codes.ResourceExhausted, "link-resolver", reason, md)
	}
	var rows []row
	// Ruling R18: refused opens no breaker by itself, so it is no 429.
	for _, c := range []string{"unavailable", "login", "geo", "refused"} {
		rows = append(rows, row{name: c, rep: refusedClip(c), status: 422, body: unavailableJSON, outcome: "link_clip_unavailable"})
	}
	rows = append(rows, row{name: "no_format", rep: refusedClip("no_format"), status: 422, outcome: "link_clip_noformat",
		body: `{"error":"this clip has no single file that can be played from the site","code":"link_clip_noformat"}`})
	for _, c := range []string{"broken", "brand-new"} {
		rows = append(rows, row{name: c, rep: refusedClip(c), status: 422, body: brokenJSON, outcome: "link_clip_broken"})
	}
	for _, c := range []string{"norange", "local"} {
		code := "link_" + c
		rows = append(rows, row{name: c, rep: refusedClip(c), status: 422, outcome: code,
			body: `{"error":"` + linkTexts[code] + `","code":"` + code + `"}`})
	}
	// links.Normalize refused a signed address before Resolve: the resolver's
	// signed is the rule's secret pattern, a private channel or group.
	rows = append(rows, row{name: "signed", rep: refusedClip("signed"), status: 422, outcome: "link_clip_private",
		body: `{"error":"this post is in a private channel or group: only its members can see it","code":"link_clip_private"}`})
	for _, c := range []string{"network", "timeout"} {
		rows = append(rows, row{name: c, rep: refusedClip(c), status: 422, body: timeoutJSON, outcome: "link_timeout"})
	}
	rows = append(rows, row{name: "rate_limited", rep: refusedClip("rate_limited"), status: 429, body: busyJSON, outcome: "link_busy", retryAfter: "900"})
	for _, c := range []struct {
		name string
		err  error
		ra   string
	}{
		{"busy 12", busy("resolver_busy", map[string]string{"retry_after": "12"}), "12"},
		{"breaker 600", busy("platform_breaker", map[string]string{"retry_after": "600"}), "600"},
		// Plan RF 3: a retry_after that is missing, not a number or under 1 is
		// 30; one over the breaker's window is the window.
		{"busy without metadata", busy("resolver_busy", nil), "30"},
		{"busy soon", busy("resolver_busy", map[string]string{"retry_after": "soon"}), "30"},
		{"busy 0", busy("resolver_busy", map[string]string{"retry_after": "0"}), "30"},
		{"busy 99999", busy("resolver_busy", map[string]string{"retry_after": "99999"}), "900"},
	} {
		rows = append(rows, row{name: c.name, err: c.err, status: 429, body: busyJSON, outcome: "link_busy", retryAfter: c.ra})
	}
	rows = append(rows,
		// Ruling R3: our deadline on Resolve is link_timeout, as on Probe, and never a Probe after it.
		row{name: "deadline", err: status.Error(codes.DeadlineExceeded, ""), status: 422, body: timeoutJSON, outcome: "link_timeout"},
		row{name: "exhausted, not busy", err: status.Error(codes.ResourceExhausted, ""), status: 503, body: resolverJSON, outcome: "error"},
		row{name: "no result", rep: &lrp.ResolveReply{}, status: 503, body: resolverJSON, outcome: "error"},
	)
	for _, c := range []struct {
		name string
		code codes.Code
	}{{"unavailable upstream", codes.Unavailable}, {"internal", codes.Internal}, {"unimplemented", codes.Unimplemented}} {
		rows = append(rows, row{name: c.name, err: status.Error(c.code, ""), status: 503, body: resolverJSON, outcome: "error"})
	}
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			m := probing(refusalReply("none"), nil)
			lr := resolves(c.rep, c.err)
			webtor := []string{"webtor.io"}
			h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
			inserts := clipInserts(c.outcome, "webtor.io", "")
			before := counter(t, inserts)
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), clipPage)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			assert.JSONEq(t, c.body, rec.Body.String())
			assert.Equal(t, c.retryAfter, rec.Header().Get("Retry-After"))
			assert.EqualValues(t, 1, counter(t, inserts)-before)
			calls := lr.calls()
			require.Len(t, calls, 1)
			assert.Equal(t, clipPage, calls[0].GetUrl())
			assert.Empty(t, calls[0].GetPick())
			assertNoProbe(t, m)
		})
	}
}

func TestClipCreated(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	lr := resolves(clipOut(clipA()), nil)
	webtor := []string{"webtor.io"}
	h, _, ts := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
	storedClip(ts, idClipA, "created")
	inserts := clipInserts("created", "webtor.io", "unknown") // no Redis
	before := counter(t, inserts)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", uidA, ""), "HTTPS://Video.Example.org/p/abc123?s=20#t=3")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	assert.Contains(t, body, `"id":"`+idClipA+`"`)
	assert.Contains(t, body, `"kind":"clip"`)
	assert.Contains(t, body, `"host":"video.example.org"`)
	assert.NotContains(t, body, "magnet_uri")
	assert.NotContains(t, body, "/p/abc123")
	calls := lr.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "https://video.example.org/p/abc123?s=20", calls[0].GetUrl())
	assert.EqualValues(t, 1, counter(t, inserts)-before)
	assertNoProbe(t, m)
}

func TestClipCandidates(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	lr := resolves(&lrp.ResolveReply{Result: &lrp.ResolveReply_Candidates{Candidates: &lrp.ClipCandidates{Items: []*lrp.ClipCandidate{
		{Title: "First", Duration: 15}, {Title: "Second"},
	}}}}, nil)
	webtor := []string{"webtor.io"}
	h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
	inserts := clipInserts("link_several", "webtor.io", "")
	before := counter(t, inserts)
	tok := siteToken(t, "webtor.io", "", "")
	rec := sendCtx(context.Background(), h, tok, clipPage)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"error":"this post has several clips: pick one with ?pick=<number>","code":"link_several","candidates":[`+
		`{"name":"First","size":0,"infohash":"","pick":"0","duration":15},{"name":"Second","size":0,"infohash":"","pick":"1"}]}`, rec.Body.String())
	assert.EqualValues(t, 1, counter(t, inserts)-before)

	// The pick is in the map's key: the second request is a Resolve of its own.
	send(t, h, "POST", "/resource/?pick=1", tok, []byte(clipPage))
	calls := lr.calls()
	require.Len(t, calls, 2)
	assert.Equal(t, "1", calls[1].GetPick())
	assert.Equal(t, clipPage, calls[1].GetUrl())
	assertNoProbe(t, m)
}

// Plan RF 2: a post without a video but with a magnet opens its torrent.
func TestClipUnsupportedGoesToProbe(t *testing.T) {
	webtor := []string{"webtor.io"}
	m := probing(&m2tp.ProbeReply{Result: &m2tp.ProbeReply_Magnet{Magnet: sintelMagnet}}, nil)
	m.m.On("Magnet2Torrent", mock.Anything, mock.Anything, mock.Anything).Return(&m2tp.Magnet2TorrentReply{Torrent: loadSintel(t)}, nil).Maybe()
	lr := resolves(refusedClip("unsupported"), nil)
	h, _, ts := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
	ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.NotFound, "not found")).Maybe()
	ts.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushReply{}, nil).Maybe()
	torrents, clips := linkInserts("ok", "webtor.io"), clipInserts("ok", "webtor.io", "")
	torrentsBefore, clipsBefore := counter(t, torrents), counter(t, clips)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), clipPage)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"id":"`+torrentID+`"`)
	assert.Len(t, lr.calls(), 1)
	m.m.AssertNumberOfCalls(t, "Probe", 1)
	m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
		return in.GetUrl() == clipPage && in.GetMedia() && in.GetPick() == ""
	}), mock.Anything)
	assert.EqualValues(t, 1, counter(t, torrents)-torrentsBefore)
	assert.EqualValues(t, 0, counter(t, clips)-clipsBefore)

	// Plan decision 2: Probe takes no position, so a set's clip that is gone is
	// the clip's refusal.
	t.Run("a picked clip of a set that is gone", func(t *testing.T) {
		m := probing(refusalReply("none"), nil)
		lr := resolves(refusedClip("unsupported"), nil)
		h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
		inserts := clipInserts("link_clip_unavailable", "webtor.io", "")
		before := counter(t, inserts)
		rec := send(t, h, "POST", "/resource/?pick=3", siteToken(t, "webtor.io", "", ""), []byte(clipPage))
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.JSONEq(t, `{"error":"this clip is not available without signing in to the site, or it was removed","code":"link_clip_unavailable"}`, rec.Body.String())
		assert.EqualValues(t, 1, counter(t, inserts)-before)
		assertNoProbe(t, m)
	})
}

// What Probe answers on a post Resolve found no clip in: none is the post's
// own refusal, counted as a clip; every other answer is the page's, as before.
func TestClipUnsupportedProbeAnswers(t *testing.T) {
	const noneJSON = `{"error":"no magnet or .torrent file on this page","code":"link_none"}`
	for _, c := range []struct {
		name          string
		rep           *m2tp.ProbeReply
		clips         bool // the caller's door opens clips
		status        int
		body          string // JSONEq for a refusal; a substring for 200
		kind, outcome string
	}{
		{name: "none", rep: refusalReply("none"), clips: true, status: 422, kind: "clip", outcome: "link_clip_none",
			body: `{"error":"no video in this post can be opened from the site: it has none, the link leads to a channel or profile ` +
				`rather than a post, or the site shows its video only in its app","code":"link_clip_none"}`},
		{name: "torrent", rep: &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Torrent{Torrent: loadSintel(t)}}, clips: true,
			status: 200, body: `"id":"` + torrentID + `"`, kind: "torrent", outcome: "ok"},
		{name: "protected", rep: refusalReply("protected"), clips: true, status: 422, kind: "torrent", outcome: "link_protected",
			body: `{"error":"the site is behind a bot check: copy the magnet from it","code":"link_protected"}`},
		// Not Probe's none: a torrent it found, which does not parse.
		{name: "torrent that does not parse", rep: &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Torrent{Torrent: []byte("d4:junke")}},
			clips: true, status: 422, body: noneJSON, kind: "torrent", outcome: "link_none"},
		{name: "door without clips", rep: refusalReply("none"), status: 422, body: noneJSON, kind: "torrent", outcome: "link_none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			webtor := []string{"webtor.io"}
			var media []string
			if c.clips {
				media = webtor
			}
			m := probing(c.rep, nil)
			lr := resolves(refusedClip("unsupported"), nil)
			h, _, ts := clipWeb(t, m, lr, webtor, media, platformsJSON())
			ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.NotFound, "not found")).Maybe()
			ts.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushReply{}, nil).Maybe()
			inserts := linkInsertTotal.WithLabelValues(c.kind, c.outcome, "webtor.io", "")
			before := counter(t, inserts)
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), clipPage)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			if c.status == 200 {
				assert.Contains(t, rec.Body.String(), c.body)
			} else {
				assert.JSONEq(t, c.body, rec.Body.String())
			}
			assert.EqualValues(t, 1, counter(t, inserts)-before)
			if c.clips {
				assert.Len(t, lr.calls(), 1)
			} else {
				assert.Empty(t, lr.calls())
			}
			m.m.AssertNumberOfCalls(t, "Probe", 1)
		})
	}
}

// Plan RF 1: an infohash on a rule host is a torrent of the post, picked from
// Probe's link_several; a position is a clip.
func TestClipPick(t *testing.T) {
	webtor := []string{"webtor.io"}
	tok := siteToken(t, "webtor.io", "", "")
	const pickJSON = `{"error":"pick must be an infohash or the number of a clip"}`
	web := func(t *testing.T) (http.Handler, *Magnet2TorrentMock, *resolving) {
		m := probing(refusalReply("none"), nil)
		lr := resolves(refusedClip("broken"), nil)
		h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
		return h, m, lr
	}
	t.Run("out of range", func(t *testing.T) {
		h, m, lr := web(t)
		for _, pick := range []string{"20", "01", "-1"} {
			rec := send(t, h, "POST", "/resource/?pick="+pick, tok, []byte(clipPage))
			assert.Equal(t, http.StatusBadRequest, rec.Code, pick)
			assert.JSONEq(t, pickJSON, rec.Body.String(), pick)
		}
		assert.Empty(t, lr.calls())
		assertNoProbe(t, m)
	})
	t.Run("number off a rule", func(t *testing.T) {
		h, m, lr := web(t)
		rec := send(t, h, "POST", "/resource/?pick=7", tok, []byte("https://example.net/t/1"))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.JSONEq(t, pickJSON, rec.Body.String())
		assert.Empty(t, lr.calls())
		assertNoProbe(t, m)
	})
	t.Run("infohash on a rule host", func(t *testing.T) {
		h, m, lr := web(t)
		ih := strings.Repeat("a", 40)
		rec := send(t, h, "POST", "/resource/?pick="+ih, tok, []byte(clipPage))
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":"link_none"`) // no Resolve: not a post without a clip
		assert.Empty(t, lr.calls())
		m.m.AssertNumberOfCalls(t, "Probe", 1)
		m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool { return in.GetPick() == ih }), mock.Anything)
	})
	t.Run("number on a rule host", func(t *testing.T) {
		h, m, lr := web(t)
		send(t, h, "POST", "/resource/?pick=3", tok, []byte(clipPage))
		calls := lr.calls()
		require.Len(t, calls, 1)
		assert.Equal(t, "3", calls[0].GetPick())
		assertNoProbe(t, m)
	})
}

// Clips open only where all of their dependencies are: link-resolver, the
// platform list, a media door and a rule that serves the caller's door.
func TestClipDoors(t *testing.T) {
	both := []string{"webtor.io", "alt.example.org"}
	webtor := []string{"webtor.io"}
	disabled := strings.Replace(platformsJSON(), `"enabled":true`, `"enabled":false`, 1)
	require.NotEqual(t, platformsJSON(), disabled)
	for _, c := range []struct {
		name         string
		doors, media []string
		list         string
		noResolver   bool
		body         string
		callers      []string
		resolve      []int // the Resolve calls after each caller
		probe        []int // the Probe calls after each caller
		media0       bool  // whether the Probe asked for media
	}{
		{name: "open", doors: webtor, media: webtor, list: platformsJSON(), callers: webtor, resolve: []int{1}, probe: []int{0}},
		{name: "subdomain", doors: webtor, media: webtor, list: platformsJSON(), body: "https://www.example.org/p/1", callers: webtor,
			resolve: []int{1}, probe: []int{0}},
		{name: "rule doors", doors: both, media: both, list: platformsJSON("alt.example.org"), callers: both,
			resolve: []int{0, 1}, probe: []int{1, 1}, media0: true},
		{name: "door without media", doors: webtor, list: platformsJSON(), callers: webtor, resolve: []int{0}, probe: []int{1}},
		{name: "rule disabled", doors: webtor, media: webtor, list: disabled, callers: webtor, resolve: []int{0}, probe: []int{1}, media0: true},
		{name: "no file", doors: webtor, media: webtor, callers: webtor, resolve: []int{0}, probe: []int{1}, media0: true},
		{name: "no resolver", doors: webtor, media: webtor, list: platformsJSON(), noResolver: true, callers: webtor,
			resolve: []int{0}, probe: []int{1}, media0: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := probing(refusalReply("none"), nil)
			lr := resolves(refusedClip("broken"), nil)
			var given *resolving
			if !c.noResolver {
				given = lr
			}
			h, _, _ := clipWeb(t, m, given, c.doors, c.media, c.list)
			for i, door := range c.callers {
				sendCtx(context.Background(), h, siteToken(t, door, "", ""), cmp.Or(c.body, clipPage))
				assert.Len(t, lr.calls(), c.resolve[i], door)
				m.m.AssertNumberOfCalls(t, "Probe", c.probe[i])
			}
			if c.probe[0] > 0 {
				m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool { return in.GetMedia() == c.media0 }), mock.Anything)
			}
		})
	}
}

// Ruling R9: on a rule host an address whose path ends in a media extension
// is probed first, as a file (its direct-file ID); Resolve only when Probe
// answers no media file.
func TestClipMediaPathProbesFirst(t *testing.T) {
	const file = "https://cdn.video.example.org/v/a.MP4"
	webtor := []string{"webtor.io"}
	tok := siteToken(t, "webtor.io", "", "")
	t.Run("media file", func(t *testing.T) {
		m := probing(mediaReply(), nil)
		lr := resolves(refusedClip("broken"), nil)
		h, _, ts := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
		id := mediaID(t, file, mediaReply().GetMedia())
		stored(ts, id, "created")
		inserts := mediaInserts("created", "webtor.io", "unknown")
		before := counter(t, inserts)
		rec := sendCtx(context.Background(), h, tok, file)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"id":"`+id+`"`)
		assert.Empty(t, lr.calls())
		m.m.AssertNumberOfCalls(t, "Probe", 1)
		assert.EqualValues(t, 1, counter(t, inserts)-before)
	})
	t.Run("not a media file", func(t *testing.T) {
		m := probing(refusalReply("none"), nil)
		lr := resolves(refusedClip("broken"), nil)
		h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
		rec := sendCtx(context.Background(), h, tok, file)
		assert.Contains(t, rec.Body.String(), `"code":"link_clip_broken"`)
		assert.Len(t, lr.calls(), 1)
		m.m.AssertNumberOfCalls(t, "Probe", 1)
	})
	t.Run("not a media file, no clip", func(t *testing.T) { // Probe's answer is the last, not asked twice
		m := probing(refusalReply("none"), nil)
		lr := resolves(refusedClip("unsupported"), nil)
		h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
		rec := sendCtx(context.Background(), h, tok, file)
		assert.Contains(t, rec.Body.String(), `"code":"link_clip_none"`)
		assert.Len(t, lr.calls(), 1)
		m.m.AssertNumberOfCalls(t, "Probe", 1)
	})
	// Ruling R22: a source that did not answer in time, or a Probe that
	// failed, is the answer; Resolve after it would run past the budget.
	for _, c := range []struct {
		name   string
		rep    *m2tp.ProbeReply
		err    error
		status int
		json   string
	}{
		{"source timed out", refusalReply("timeout"), nil, 422, `{"error":"the site did not answer in time","code":"link_timeout"}`},
		{"Probe fails", nil, status.Error(codes.Unavailable, ""), 503, `{"error":"magnet2torrent unavailable"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := probing(c.rep, c.err)
			lr := resolves(refusedClip("broken"), nil)
			h, _, _ := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
			rec := sendCtx(context.Background(), h, tok, file)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			assert.JSONEq(t, c.json, rec.Body.String())
			assert.Empty(t, lr.calls())
			m.m.AssertNumberOfCalls(t, "Probe", 1)
		})
	}
}

// Ruling R22: the calls of one insertion, Resolve and Probe one after the
// other, end at its deadline, linkInsertBudget after it came in, whatever
// ran or waited before them.
func TestLinkInsertBudget(t *testing.T) {
	prev := linkInsertBudget
	linkInsertBudget = time.Second // under both calls' own timeouts: the deadline each gets is the budget's
	t.Cleanup(func() { linkInsertBudget = prev })
	webtor := []string{"webtor.io"}
	file := mediaID(t, linkSrc, mediaReply().GetMedia())
	for _, c := range []struct {
		name, body string
		resolve    *lrp.ResolveReply
		pull       func(t *testing.T, ts *TorrentStoreClientMock) // nil: no link:<ID>
		calls      int
	}{
		{name: "Probe after unsupported", body: clipPage, resolve: refusedClip("unsupported"), calls: 2},
		{name: "Resolve after a file's Probe", body: "https://cdn.video.example.org/v/a.mp4", resolve: refusedClip("unsupported"), calls: 2},
		{name: "link:<ID> of a clip", body: "link:" + idClipA, resolve: refusedClip("unavailable"), calls: 1,
			pull: func(t *testing.T, ts *TorrentStoreClientMock) { pullsClip(t, ts, idClipA, clipA()) }},
		{name: "link:<ID> of a file", body: "link:" + file, calls: 1,
			pull: func(t *testing.T, ts *TorrentStoreClientMock) {
				pullsDescriptor(t, ts, file, linkSrc, mediaReply().GetMedia())
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var deadlines []time.Time // both maps run their call on the request's goroutine
			keep := func(ctx context.Context) {
				dl, _ := ctx.Deadline()
				deadlines = append(deadlines, dl)
				time.Sleep(20 * time.Millisecond) // the second call starts later: its deadline must not
			}
			m2t := m2tProbing{f: func(ctx context.Context, _ *m2tp.ProbeRequest) (*m2tp.ProbeReply, error) {
				keep(ctx)
				return refusalReply("none"), nil
			}}
			lr := &resolving{f: func(ctx context.Context, _ *lrp.ResolveRequest) (*lrp.ResolveReply, error) {
				keep(ctx)
				return c.resolve, nil
			}}
			h, _, ts := clipWeb(t, m2t, lr, webtor, webtor, platformsJSON())
			if c.pull != nil {
				c.pull(t, ts)
			}
			start := time.Now()
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), c.body)
			end := time.Now()
			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			require.Len(t, deadlines, c.calls)
			for _, dl := range deadlines {
				assert.True(t, dl.Equal(deadlines[0]), "the second call got %v more", dl.Sub(deadlines[0]))
				assert.False(t, dl.Before(start.Add(linkInsertBudget)), "%v before the budget", start.Add(linkInsertBudget).Sub(dl))
				assert.False(t, dl.After(end.Add(linkInsertBudget)), "%v past the budget", dl.Sub(end.Add(linkInsertBudget)))
			}
		})
	}
}

// A caller gone while Resolve ran is answered 408 and counted canceled, as on Probe.
func TestClipCanceled(t *testing.T) {
	webtor := []string{"webtor.io"}
	m := probing(refusalReply("none"), nil)
	h, _, _ := clipWeb(t, m, resolves(refusedClip("broken"), nil), webtor, webtor, platformsJSON())
	inserts := clipInserts("canceled", "webtor.io", "")
	before := counter(t, inserts)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := sendCtx(ctx, h, siteToken(t, "webtor.io", "", ""), clipPage)
	assert.Equal(t, http.StatusRequestTimeout, rec.Code, rec.Body.String())
	assert.EqualValues(t, 1, counter(t, inserts)-before)
	assertNoProbe(t, m)
}

// pullsClip mocks PullLink(id) with the descriptor clipDescriptor makes of c.
func pullsClip(t *testing.T, ts *TorrentStoreClientMock, id string, c *lrp.Clip) {
	t.Helper()
	d, did, err := clipDescriptor(c)
	require.NoError(t, err)
	require.Equal(t, id, did)
	b, err := links.Encode(d)
	require.NoError(t, err)
	ts.On("PullLink", mock.Anything, mock.MatchedBy(func(in *tsp.PullLinkRequest) bool {
		return in.GetId() == id
	}), mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
}

// link:<ID> of a clip reads its post again, for the entry the descriptor
// names, and answers the version the post serves now.
func TestClipNewVersion(t *testing.T) {
	webtor := []string{"webtor.io"}
	tok := siteToken(t, "webtor.io", uidA, "")
	newClip := clipA()
	newClip.Etag = `"6000"`
	_, newID, err := clipDescriptor(newClip)
	require.NoError(t, err)
	require.NotEqual(t, idClipA, newID)

	m := probing(refusalReply("none"), nil)
	lr := resolves(clipOut(newClip), nil)
	h, _, ts := clipWeb(t, m, lr, webtor, webtor, platformsJSON())
	pullsClip(t, ts, idClipA, clipA())
	storedClip(ts, newID, "created")
	created := clipInserts("created", "webtor.io", "unknown")
	before := counter(t, created)
	for range 2 {
		rec := sendCtx(context.Background(), h, tok, "link:"+idClipA)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"id":"`+newID+`"`)
	}
	// One Resolve, keyed rc/<ID>: the second request is answered from the map.
	calls := lr.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, clipPage, calls[0].GetUrl())
	assert.Equal(t, "abc123", calls[0].GetKey())
	assert.Zero(t, calls[0].GetItem())
	assert.Empty(t, calls[0].GetPick())
	assert.EqualValues(t, 2, counter(t, created)-before)
	assertNoProbe(t, m)

	t.Run("an entry of a set", func(t *testing.T) {
		lr := resolves(refusedClip("broken"), nil)
		h, _, ts := clipWeb(t, probing(refusalReply("none"), nil), lr, webtor, webtor, platformsJSON())
		pullsClip(t, ts, idClipB, clipB())
		sendCtx(context.Background(), h, tok, "link:"+idClipB)
		calls := lr.calls()
		require.Len(t, calls, 1)
		assert.Equal(t, "https://example.net/c1/42", calls[0].GetUrl())
		assert.Equal(t, "c1/42", calls[0].GetKey())
		assert.EqualValues(t, 2, calls[0].GetItem())
		assert.Empty(t, calls[0].GetPick())
	})

	// The new version does not take the post insertion's answer from the
	// map: it would be the version the post was inserted as.
	t.Run("insert, then link:", func(t *testing.T) {
		lr := resolves(clipOut(clipA()), nil)
		h, _, ts := clipWeb(t, probing(refusalReply("none"), nil), lr, webtor, webtor, platformsJSON())
		pullsClip(t, ts, idClipA, clipA())
		storedClip(ts, idClipA, "existing")
		for _, body := range []string{clipPage, "link:" + idClipA} {
			rec := sendCtx(context.Background(), h, tok, body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), `"id":"`+idClipA+`"`)
		}
		assert.Len(t, lr.calls(), 2)
	})
}

// What link:<ID> of a clip refuses, counted as a clip; never a Probe.
func TestClipNewVersionRefusals(t *testing.T) {
	const (
		goneJSON     = `{"error":"the site no longer serves this file","code":"link_gone"}`
		brokenJSON   = `{"error":"clips of this site cannot be opened right now: try again later","code":"link_clip_broken"}`
		platformJSON = `{"error":"links to video services are not opened","code":"link_platform"}`
	)
	changed := clipA()
	changed.Fp = strings.Repeat("e", 64)
	type row struct {
		name       string
		rep        *lrp.ResolveReply
		list       string // the platform list; "": platformsJSON()
		noResolver bool
		was        *lrp.Clip // what PullLink answers for every ID, PushLink AlreadyExists; nil: clip A for idClipA
		status     int
		json       string
		outcome    string
		retryAfter string
		resolved   bool // Resolve is called
	}
	var rows []row
	for _, c := range []string{"unavailable", "login", "geo", "unsupported"} {
		rows = append(rows, row{name: c, rep: refusedClip(c), status: 422, json: goneJSON, outcome: "link_gone", resolved: true})
	}
	rows = append(rows,
		row{name: "rate_limited", rep: refusedClip("rate_limited"), status: 429, outcome: "link_busy", retryAfter: "900", resolved: true,
			json: `{"error":"busy: try again in a minute","code":"link_busy"}`},
		// Ruling R18: as on a post, refused is the clip's, not a busy platform.
		row{name: "refused", rep: refusedClip("refused"), status: 422, outcome: "link_clip_unavailable", resolved: true,
			json: `{"error":"this clip is not available without signing in to the site, or it was removed","code":"link_clip_unavailable"}`},
		row{name: "broken", rep: refusedClip("broken"), status: 422, json: brokenJSON, outcome: "link_clip_broken", resolved: true},
		// The stored post's page now matches a secret pattern: a private channel
		// or group, not a link carrying credentials (link_signed is Normalize's).
		row{name: "signed", rep: refusedClip("signed"), status: 422, outcome: "link_clip_private", resolved: true,
			json: `{"error":"this post is in a private channel or group: only its members can see it","code":"link_clip_private"}`},
		// With a key the resolver answers the entry: candidates break the contract.
		row{name: "candidates", rep: &lrp.ResolveReply{Result: &lrp.ResolveReply_Candidates{Candidates: &lrp.ClipCandidates{
			Items: []*lrp.ClipCandidate{{Title: "First"}, {Title: "Second"}}}}}, status: 422, json: brokenJSON, outcome: "link_clip_broken", resolved: true},
		row{name: "changed under its version", rep: clipOut(clipA()), was: changed, status: 422, outcome: "fp_mismatch", resolved: true,
			json: `{"error":"the server of this file gives no ranges, length or version, so it cannot be played from there","code":"link_norange"}`},
		row{name: "off for this door", rep: clipOut(clipA()), list: platformsJSON("alt.example.org"), status: 422, json: platformJSON, outcome: "link_platform"},
		// The narrowest kill switch: the stored plat names no enabled rule.
		row{name: "rule disabled", rep: clipOut(clipA()), list: strings.Replace(platformsJSON(), `"enabled":true`, `"enabled":false`, 1),
			status: 422, json: platformJSON, outcome: "link_platform"},
		row{name: "rule removed", rep: clipOut(clipA()), list: strings.Replace(platformsJSON(), `"name":"example"`, `"name":"other"`, 1),
			status: 422, json: platformJSON, outcome: "link_platform"},
		row{name: "no resolver", rep: clipOut(clipA()), noResolver: true, status: 422, json: platformJSON, outcome: "link_platform"},
	)
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			m := probing(refusalReply("none"), nil)
			lr := resolves(c.rep, nil)
			var given *resolving
			if !c.noResolver {
				given = lr
			}
			webtor := []string{"webtor.io"}
			h, _, ts := clipWeb(t, m, given, webtor, webtor, cmp.Or(c.list, platformsJSON()))
			if c.was != nil { // the first pull is link:<ID>'s, the second storeDescriptor's after AlreadyExists
				d, _, err := clipDescriptor(c.was)
				require.NoError(t, err)
				b, err := links.Encode(d)
				require.NoError(t, err)
				ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, ""))
				ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
			} else {
				pullsClip(t, ts, idClipA, clipA())
				storedClip(ts, idClipA, "existing") // what a refusal must not reach
			}
			inserts := clipInserts(c.outcome, "webtor.io", "")
			before := counter(t, inserts)
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "link:"+idClipA)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			assert.JSONEq(t, c.json, rec.Body.String())
			assert.Equal(t, c.retryAfter, rec.Header().Get("Retry-After"))
			assert.EqualValues(t, 1, counter(t, inserts)-before)
			if c.resolved {
				assert.Len(t, lr.calls(), 1)
			} else {
				assert.Empty(t, lr.calls())
			}
			if c.was == nil {
				assertNoPushLink(t, ts)
			}
			assertNoProbe(t, m)
		})
	}

	t.Run("canceled", func(t *testing.T) {
		webtor := []string{"webtor.io"}
		h, _, ts := clipWeb(t, probing(refusalReply("none"), nil), resolves(clipOut(clipA()), nil), webtor, webtor, platformsJSON())
		pullsClip(t, ts, idClipA, clipA())
		inserts := clipInserts("canceled", "webtor.io", "")
		before := counter(t, inserts)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := sendCtx(ctx, h, siteToken(t, "webtor.io", "", ""), "link:"+idClipA)
		assert.Equal(t, http.StatusRequestTimeout, rec.Code, rec.Body.String())
		assert.EqualValues(t, 1, counter(t, inserts)-before)
		assertNoPushLink(t, ts)
	})
}

// The post's address is the user's: never in an answer, and its host in a log
// only as the refusal line's source.
func TestClipNoAddressInAnswerOrLog(t *testing.T) {
	const addr = "https://video.example.org/p/secret-key?s=secret-query"
	hook := logtest.NewGlobal()
	defer hook.Reset()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.DebugLevel)
	secret := clipA()
	secret.Page, secret.Key = "https://video.example.org/p/secret-key", "secret-key"
	d, id, err := clipDescriptor(secret)
	require.NoError(t, err)
	was, err := links.Encode(d)
	require.NoError(t, err)
	d.FP = strings.Repeat("e", 64)
	changed, err := links.Encode(d)
	require.NoError(t, err)
	// pulled mocks PullLink → secret's descriptor, for link:<ID>.
	pulled := func(ts *TorrentStoreClientMock) {
		ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: was}, nil)
	}
	for _, c := range []struct {
		name   string
		rep    *lrp.ResolveReply
		err    error
		setup  func(ts *TorrentStoreClientMock)
		status int
		body   string // "": addr
	}{
		{"created", clipOut(secret), nil, func(ts *TorrentStoreClientMock) { storedClip(ts, id, "created") }, 200, ""},
		{"broken", refusedClip("broken"), nil, func(*TorrentStoreClientMock) {}, 422, ""},
		{"busy 12", nil, infoErrMeta(codes.ResourceExhausted, "link-resolver", "resolver_busy", map[string]string{"retry_after": "12"}),
			func(*TorrentStoreClientMock) {}, 429, ""},
		{"unavailable", nil, status.Error(codes.Unavailable, addr), func(*TorrentStoreClientMock) {}, 503, ""},
		{"link_changed", clipOut(secret), nil, func(ts *TorrentStoreClientMock) {
			ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, addr))
			ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: changed}, nil)
		}, 422, ""},
		// link:<ID>: the page comes from the stored descriptor.
		{"link: created", clipOut(secret), nil, func(ts *TorrentStoreClientMock) { pulled(ts); storedClip(ts, id, "existing") }, 200, "link:" + id},
		{"link: gone", refusedClip("unavailable"), nil, pulled, 422, "link:" + id},
	} {
		t.Run(c.name, func(t *testing.T) {
			webtor := []string{"webtor.io"}
			_, w, ts := clipWeb(t, probing(refusalReply("none"), nil), resolves(c.rep, c.err), webtor, webtor, platformsJSON())
			c.setup(ts)
			rec, texts := postLogged(t, w, hook, siteToken(t, "webtor.io", "", ""), cmp.Or(c.body, addr))
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			for i, s := range texts {
				assert.NotContains(t, s, "secret-key")
				assert.NotContains(t, s, "secret-query")
				if i > 0 { // the body may name the host (link.host); a log may not
					assert.NotContains(t, s, "video.example.org")
				}
			}
		})
	}
}
