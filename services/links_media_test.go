package services

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	m2tp "github.com/webtor-io/magnet2torrent/proto"
	"github.com/webtor-io/torrent-store/links"
	tsp "github.com/webtor-io/torrent-store/proto"
)

const linkSrc = "https://files.example.org/a/b.mp4"

const (
	linkFileJSON    = `{"error":"this links to a file, not to a torrent","code":"link_file"}`
	linkChangedJSON = `{"error":"the file at this address has changed: open its new version","code":"link_changed"}`
)

func mediaReply() *m2tp.ProbeReply {
	return &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Media{Media: &m2tp.ProbeMedia{
		Size: 734003200, Etag: `"5f3a"`, Mtime: "Tue, 03 Nov 2026 10:00:00 GMT", Type: "video/mp4", Name: "b.mp4", Fp: f64,
	}}}
}

// mediaDescriptor is the descriptor of mediaReply at src (normalized).
func mediaDescriptor(src string) *links.Descriptor {
	return &links.Descriptor{V: 1, K: "direct", SK: links.SourceKey(src), Src: src, Size: 734003200, Type: "video/mp4",
		Name: "b.mp4", ETag: `"5f3a"`, MTime: "Tue, 03 Nov 2026 10:00:00 GMT", FP: f64}
}

// mediaWeb is linkWeb with the media doors given.
func mediaWeb(t *testing.T, m2t Magnet2TorrentGetter, doors, media []string) (http.Handler, *Web, *TorrentStoreClientMock) {
	t.Helper()
	h, w, ts := linkWeb(t, m2t, doors...)
	for _, d := range media {
		w.links.mediaDoors[d] = true
	}
	return h, w, ts
}

// mediaID is the ID links gives m at src, from the links package alone.
func mediaID(t *testing.T, src string, m *m2tp.ProbeMedia) string {
	t.Helper()
	norm, err := links.Normalize(src)
	require.NoError(t, err)
	return links.ID(links.SourceKey(norm), links.VersionKey(m.GetSize(), links.Validator(m.GetEtag(), m.GetMtime()), m.GetType()))
}

// stored mocks PushLink → outcome and Files(id) → linkFiles("b.mp4", 734003200).
func stored(ts *TorrentStoreClientMock, id, outcome string) {
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Id: id, Outcome: outcome}, nil)
	ts.On("Files", mock.Anything, filesOf(id), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
}

func mediaInserts(outcome, door, repeat string) prometheus.Counter {
	return linkInsertTotal.WithLabelValues(linkKindMedia, outcome, door, repeat)
}

// pushedLinks are the PushLink requests ts got, in order.
func pushedLinks(ts *TorrentStoreClientMock) []*tsp.PushLinkRequest {
	var out []*tsp.PushLinkRequest
	for _, c := range ts.Calls {
		if c.Method == "PushLink" {
			out = append(out, c.Arguments.Get(1).(*tsp.PushLinkRequest))
		}
	}
	return out
}

func assertNoPushLink(t *testing.T, ts *TorrentStoreClientMock) {
	t.Helper()
	ts.AssertNotCalled(t, "PushLink", mock.Anything, mock.Anything, mock.Anything)
}

// postLogged POSTs body with tok through w's routes and returns the answer
// with the texts it left: the body, gin's access log (it prints a request's
// errors) and every logrus entry hook got, the refusal line without its
// source, which it checks is scheme://host and nothing more.
func postLogged(t *testing.T, w *Web, hook *logtest.Hook, tok, body string) (*httptest.ResponseRecorder, []string) {
	t.Helper()
	var access bytes.Buffer
	gin.DefaultWriter = &access // taken when the router is built; newPrivateWeb's cleanup restores it
	r := newRouter()
	r.Use(w.errorHandler)
	w.routes(r)
	hook.Reset()
	rec := sendCtx(context.Background(), r, tok, body)
	require.NotEmpty(t, access.String())
	texts := []string{rec.Body.String(), access.String()}
	for _, e := range hook.AllEntries() {
		if src, ok := e.Data["source"].(string); ok && e.Message == "link insert refused" {
			// The one place a host is logged, and only scheme://host: the
			// rest of the line goes through the callers' needles.
			u, err := url.Parse(src)
			require.NoError(t, err)
			assert.Equal(t, u.Scheme+"://"+u.Host, src, "the source of a refusal is scheme://host only")
			rest := *e
			rest.Data = maps.Clone(e.Data)
			delete(rest.Data, "source")
			e = &rest
		}
		s, err := e.String()
		require.NoError(t, err)
		texts = append(texts, s)
	}
	return rec, texts
}

func TestLinkMediaStartupLines(t *testing.T) {
	on := map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_DOORS": "webtor.io"}
	with := func(k, v string) map[string]string {
		env := map[string]string{k: v}
		for k, v := range on {
			env[k] = v
		}
		return env
	}
	for _, c := range []struct {
		name  string
		env   map[string]string
		lines []string // Info
		warns []string
		media map[string]bool
	}{
		{"empty", with("LINK_MEDIA_DOORS", ""), []string{"link media: off, LINK_MEDIA_DOORS is empty"}, nil, nil},
		{"on", with("LINK_MEDIA_DOORS", "Webtor.io"), []string{"link media: on, LINK_MEDIA_DOORS=webtor.io"}, nil, map[string]bool{"webtor.io": true}},
		// A media door that is not a link door can never be reached: the line
		// leaves it out and a warning says so.
		{"outside LINK_DOORS", with("LINK_MEDIA_DOORS", "webtor.io,rapidapi.com"), []string{"link media: on, LINK_MEDIA_DOORS=webtor.io"},
			[]string{"link media: rapidapi.com in LINK_MEDIA_DOORS is not in LINK_DOORS, so it can never be reached"}, map[string]bool{"webtor.io": true}},
		{"none in LINK_DOORS", with("LINK_MEDIA_DOORS", "rapidapi.com"), []string{"link media: off, no LINK_MEDIA_DOORS entry is in LINK_DOORS"},
			[]string{"link media: rapidapi.com in LINK_MEDIA_DOORS is not in LINK_DOORS, so it can never be reached"}, nil},
		{"links off", map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_MEDIA_DOORS": "webtor.io"}, nil, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, entries := linksFromEnv(t, c.env, NewMagnet2TorrentMock())
			var lines, warns []string
			for _, e := range entries {
				if !strings.HasPrefix(e.Message, "link media:") {
					continue
				}
				switch e.Level {
				case log.InfoLevel:
					lines = append(lines, e.Message)
				case log.WarnLevel:
					warns = append(warns, e.Message)
				default:
					t.Errorf("%s: %s", e.Level, e.Message)
				}
			}
			assert.Equal(t, c.lines, lines)
			assert.Equal(t, c.warns, warns)
			if c.lines == nil {
				assert.Nil(t, l)
				return
			}
			require.NotNil(t, l)
			if c.media == nil {
				assert.Empty(t, l.mediaDoors)
			} else {
				assert.Equal(t, c.media, l.mediaDoors)
			}
		})
	}
}

func TestLinkMediaCreated(t *testing.T) {
	m := probing(mediaReply(), nil)
	h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
	id := mediaID(t, linkSrc, mediaReply().GetMedia())
	stored(ts, id, "created")
	inserts := mediaInserts("created", "webtor.io", "unknown")
	before := counter(t, inserts)

	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", uidA, ""), linkSrc)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"id":"`+id+`"`)
	assertLinkBody(t, rec.Body.String())

	m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
		return in.GetMedia() && in.GetUrl() == linkSrc
	}), mock.Anything)
	pushed := pushedLinks(ts)
	require.Len(t, pushed, 1)
	assert.Equal(t, uidA, pushed[0].GetCaller().GetUid())
	assert.False(t, pushed[0].GetCaller().GetInternal())
	assert.Equal(t, "site", pushed[0].GetSource())
	d, err := links.Parse(pushed[0].GetDescriptor_())
	require.NoError(t, err)
	assert.Equal(t, mediaDescriptor(linkSrc), d) // Src, Name, Size, FP, ETag, Type; CC nil
	assert.NoError(t, links.Verify(id, d))
	assert.EqualValues(t, 1, counter(t, inserts)-before)
}

// max-age=0 is written as nostore: in the descriptor a max-age of 0 and none
// at all are one (omitempty).
func TestLinkMediaCacheControl(t *testing.T) {
	for _, c := range []struct {
		name    string
		nostore bool
		maxage  *int64
		want    *links.CacheControl
	}{
		{"no-store and max-age", true, proto.Int64(600), &links.CacheControl{NoStore: true, MaxAge: 600}},
		{"max-age=0", false, proto.Int64(0), &links.CacheControl{NoStore: true}},
		{"max-age", false, proto.Int64(600), &links.CacheControl{MaxAge: 600}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rep := mediaReply()
			rep.GetMedia().Nostore, rep.GetMedia().Maxage = c.nostore, c.maxage
			h, _, ts := mediaWeb(t, probing(rep, nil), []string{"webtor.io"}, []string{"webtor.io"})
			stored(ts, mediaID(t, linkSrc, rep.GetMedia()), "created")
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			pushed := pushedLinks(ts)
			require.Len(t, pushed, 1)
			b := pushed[0].GetDescriptor_()
			d, err := links.Parse(b)
			require.NoError(t, err)
			assert.Equal(t, c.want, d.CC)
			again, err := links.Encode(d)
			require.NoError(t, err)
			assert.Equal(t, string(b), string(again))
		})
	}
}

func TestLinkMediaExisting(t *testing.T) {
	h, _, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
	id := mediaID(t, linkSrc, mediaReply().GetMedia())
	stored(ts, id, "existing")
	inserts := mediaInserts("existing", "webtor.io", "unknown")
	before := counter(t, inserts)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"id":"`+id+`"`)
	assert.EqualValues(t, 1, counter(t, inserts)-before)
}

// Other bytes under the ID: the stored descriptor decides. The same content
// (fp and size) is the same file, whatever else differs; other content under
// one ID means the source changed it without a new validator.
func TestLinkMediaAlreadyExists(t *testing.T) {
	id := mediaID(t, linkSrc, mediaReply().GetMedia())
	for _, c := range []struct {
		name    string
		mod     func(d *links.Descriptor)
		files   string // the name Files answers
		status  int
		outcome string
		repeat  string
	}{
		{"same", func(*links.Descriptor) {}, "b.mp4", 200, "existing", "unknown"},
		{"other name", func(d *links.Descriptor) { d.Name = "other.mp4" }, "other.mp4", 200, "existing_mismatch", "unknown"},
		{"other fp", func(d *links.Descriptor) { d.FP = e64 }, "b.mp4", 422, "fp_mismatch", ""},
		{"other size", func(d *links.Descriptor) { d.Size++ }, "b.mp4", 422, "fp_mismatch", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
			d := mediaDescriptor(linkSrc)
			c.mod(d)
			b, err := links.Encode(d)
			require.NoError(t, err)
			ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, ""))
			ts.On("PullLink", mock.Anything, mock.MatchedBy(func(in *tsp.PullLinkRequest) bool {
				return in.GetId() == id && in.GetCaller().GetInternal()
			}), mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
			ts.On("Files", mock.Anything, filesOf(id), mock.Anything).Return(linkFiles(c.files, 734003200), nil).Maybe()
			inserts := mediaInserts(c.outcome, "webtor.io", c.repeat)
			before := counter(t, inserts)

			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			if c.status == http.StatusOK {
				assert.Contains(t, rec.Body.String(), `"id":"`+id+`"`)
				assert.Contains(t, rec.Body.String(), `"name":"`+c.files+`"`)
				if c.files != "b.mp4" {
					assert.NotContains(t, rec.Body.String(), "b.mp4")
				}
			} else {
				assert.JSONEq(t, linkChangedJSON, rec.Body.String())
				ts.AssertNotCalled(t, "Files", mock.Anything, mock.Anything, mock.Anything)
			}
			assert.EqualValues(t, 1, counter(t, inserts)-before)
			ts.AssertNumberOfCalls(t, "PullLink", 1)
		})
	}
}

func TestLinkMediaStoreRefusals(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		status int
		body   string // JSONEq; "" checks the status only
		lines  int    // of "torrent-store has no PushLink"
	}{
		{"unimplemented", status.Error(codes.Unimplemented, ""), 422, linkFileJSON, 1},
		{"permission denied", status.Error(codes.PermissionDenied, ""), 403, `{"error":"this link is blocked","code":"link_blocked"}`, 0},
		{"host_denied", infoErr(codes.PermissionDenied, "torrent-store", "host_denied"), 403, `{"error":"web links are off on this server","code":"link_door"}`, 0},
		{"unavailable", status.Error(codes.Unavailable, ""), 503, `{"error":"torrent store unavailable"}`, 0},
		{"invalid argument", status.Error(codes.InvalidArgument, ""), 500, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
			ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, c.err)
			hook := logtest.NewGlobal()
			defer hook.Reset()
			for range 2 {
				rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
				require.Equal(t, c.status, rec.Code, rec.Body.String())
				if c.body != "" {
					assert.JSONEq(t, c.body, rec.Body.String())
				}
			}
			n := 0
			for _, e := range hook.AllEntries() {
				if strings.Contains(e.Message, "torrent-store has no PushLink") {
					n++
				}
			}
			assert.Equal(t, c.lines, n)
			ts.AssertNotCalled(t, "PullLink", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

// A source's validator can make the descriptor longer than the store parses:
// refused as an address that does not parse, never sent, never a 5xx.
func TestLinkMediaDescriptorTooLong(t *testing.T) {
	rep := mediaReply()
	rep.GetMedia().Etag = `"` + strings.Repeat("a", links.MaxDescriptor) + `"`
	h, _, ts := mediaWeb(t, probing(rep, nil), []string{"webtor.io"}, []string{"webtor.io"})
	// What the store answers a descriptor over links.MaxDescriptor.
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.InvalidArgument, "")).Maybe()
	refused := mediaInserts("refused", "webtor.io", "")
	before := counter(t, refused)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"error":"failed to parse link"}`, rec.Body.String())
	assert.EqualValues(t, 1, counter(t, refused)-before)
	assertNoPushLink(t, ts)
}

// A descriptor stored and then not answered is counted as the error the
// caller got, not as created.
func TestLinkMediaAnswerFails(t *testing.T) {
	h, _, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Outcome: "created"}, nil)
	ts.On("Files", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.Unavailable, ""))
	created, errs := mediaInserts("created", "webtor.io", "unknown"), mediaInserts("error", "webtor.io", "")
	createdBefore, errsBefore := counter(t, created), counter(t, errs)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
	assert.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	assert.EqualValues(t, 0, counter(t, created)-createdBefore)
	assert.EqualValues(t, 1, counter(t, errs)-errsBefore)
}

// Bytes under the ID that links cannot parse are a version mismatch between
// the store and rest-api: a 500, not "torrent store unavailable".
func TestLinkMediaStoredDescriptorBroken(t *testing.T) {
	h, _, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, ""))
	ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: []byte(`{"v":2}`)}, nil)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "torrent store unavailable")
}

// What m2t sent and links.Verify refuses means the two tables differ: the
// file is refused as not media, nothing is stored.
func TestLinkMediaVerifyFails(t *testing.T) {
	rep := mediaReply()
	rep.GetMedia().Name = "b.txt"
	h, _, ts := mediaWeb(t, probing(rep, nil), []string{"webtor.io"}, []string{"webtor.io"})
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, `{"error":"this file is neither video nor audio","code":"link_type"}`, rec.Body.String())
	assertNoPushLink(t, ts)
}

// A door without media neither asks m2t for the file nor takes one it sends.
func TestLinkMediaDoorClosed(t *testing.T) {
	inserts := mediaInserts("link_file", "webtor.io", "")
	before := counter(t, inserts)
	for _, rep := range []*m2tp.ProbeReply{refusalReply("file"), mediaReply()} {
		m := probing(rep, nil)
		h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, nil)
		rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
		assert.JSONEq(t, linkFileJSON, rec.Body.String())
		m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
			return !in.GetMedia()
		}), mock.Anything)
		assertNoPushLink(t, ts)
	}
	assert.EqualValues(t, 2, counter(t, inserts)-before)
}

// A file at a site of ours is refused link_own and never stored; a page of
// ours with a magnet still opens as a torrent.
func TestLinkMediaOwnHost(t *testing.T) {
	const ownFile = "https://dl.example.org/abc/b.mp4"
	inserts := mediaInserts("link_own", "webtor.io", "")
	before := counter(t, inserts)
	h, w, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
	w.links.own["example.org"] = true
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), ownFile)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, `{"error":"this file is served by this service itself: open the torrent it came from","code":"link_own"}`, rec.Body.String())
	assertNoPushLink(t, ts)
	assert.EqualValues(t, 1, counter(t, inserts)-before)

	m := probing(&m2tp.ProbeReply{Result: &m2tp.ProbeReply_Magnet{Magnet: sintelMagnet}}, nil)
	m.m.On("Magnet2Torrent", mock.Anything, mock.Anything, mock.Anything).Return(&m2tp.Magnet2TorrentReply{Torrent: loadSintel(t)}, nil).Maybe()
	h, w, ts = mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
	w.links.own["example.org"] = true
	ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.NotFound, "not found")).Maybe()
	ts.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushReply{}, nil).Maybe()
	rec = sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"id":"`+torrentID+`"`)
}

// LINK_OWN_HOSTS is read as sites, and its absence is said at start.
func TestLinkOwnHostsFromEnv(t *testing.T) {
	on := map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_DOORS": "webtor.io", "LINK_OWN_HOSTS": "Example.org, dl.example.net"}
	l, entries := linksFromEnv(t, on, NewMagnet2TorrentMock())
	require.NotNil(t, l)
	assert.Equal(t, map[string]bool{"example.org": true, "example.net": true}, l.own)
	assert.True(t, slices.ContainsFunc(entries, func(e *log.Entry) bool { return e.Message == "link own hosts: example.org,dl.example.net" }))

	on["LINK_OWN_HOSTS"] = ""
	l, entries = linksFromEnv(t, on, NewMagnet2TorrentMock())
	require.NotNil(t, l)
	assert.Empty(t, l.own)
	assert.True(t, slices.ContainsFunc(entries, func(e *log.Entry) bool {
		return strings.HasPrefix(e.Message, "link own hosts: none, LINK_OWN_HOSTS is empty")
	}))
}

// The address is the user's: never in an answer or a log, and its host in a
// log only as the refusal line's source, whatever the store answers. The gRPC errors carry the address to
// prove only their code is logged.
func TestLinkMediaNoAddressInAnswerOrLog(t *testing.T) {
	const addr = "https://files.example.org/secret-dir/b.mp4?k=v"
	hook := logtest.NewGlobal()
	defer hook.Reset()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.DebugLevel)
	id := mediaID(t, addr, mediaReply().GetMedia())
	changed := mediaDescriptor(addr)
	changed.FP = e64
	changedBytes, err := links.Encode(changed)
	require.NoError(t, err)
	notMedia := mediaReply()
	notMedia.GetMedia().Name = "b.txt"
	for _, c := range []struct {
		name   string
		rep    *m2tp.ProbeReply
		setup  func(ts *TorrentStoreClientMock)
		status int
	}{
		{"created", mediaReply(), func(ts *TorrentStoreClientMock) { stored(ts, id, "created") }, 200},
		{"link_changed", mediaReply(), func(ts *TorrentStoreClientMock) {
			ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, addr))
			ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: changedBytes}, nil)
		}, 422},
		{"unavailable", mediaReply(), func(ts *TorrentStoreClientMock) {
			ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.Unavailable, addr))
		}, 503},
		{"link_blocked", mediaReply(), func(ts *TorrentStoreClientMock) {
			ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.PermissionDenied, addr))
		}, 403},
		{"link_type", notMedia, func(*TorrentStoreClientMock) {}, 422},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, w, ts := mediaWeb(t, probing(c.rep, nil), []string{"webtor.io"}, []string{"webtor.io"})
			c.setup(ts)
			rec, texts := postLogged(t, w, hook, siteToken(t, "webtor.io", "", ""), addr)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			for i, s := range texts {
				assert.NotContains(t, s, "secret-dir")
				assert.NotContains(t, s, "k=v")
				if i > 0 { // the body may name the host (link.host); a log may not
					assert.NotContains(t, s, "files.example.org")
				}
			}
		})
	}
}

// Review Focus 2: one file pasted in two spellings is one Probe, one ID and,
// the second time, existing.
func TestLinkMediaTwoSpellings(t *testing.T) {
	m := probing(mediaReply(), nil)
	h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
	id := mediaID(t, linkSrc, mediaReply().GetMedia())
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Id: id, Outcome: "created"}, nil).Once()
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Id: id, Outcome: "existing"}, nil)
	ts.On("Files", mock.Anything, filesOf(id), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
	existing := mediaInserts("existing", "webtor.io", "unknown")
	before := counter(t, existing)
	tok := siteToken(t, "webtor.io", "", "")
	var ids []string
	for _, body := range []string{"HTTPS://Files.Example.org:443/a/b.mp4#t=10", linkSrc} {
		rec := sendCtx(context.Background(), h, tok, body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rr ResourceResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rr))
		ids = append(ids, rr.ID)
	}
	assert.Equal(t, []string{id, id}, ids)
	m.m.AssertNumberOfCalls(t, "Probe", 1)
	m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
		return in.GetUrl() == linkSrc
	}), mock.Anything)
	pushed := pushedLinks(ts)
	require.Len(t, pushed, 2)
	assert.Equal(t, string(pushed[0].GetDescriptor_()), string(pushed[1].GetDescriptor_()))
	assert.EqualValues(t, 1, counter(t, existing)-before)
}

// Review Focus 3: a signed address, of a file or of a page, is refused before
// m2t, and neither the answer nor a log carries its host or its signature.
func TestLinkMediaSignedQuery(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	for _, body := range []string{
		linkSrc + "?X-Amz-Signature=abc&X-Amz-Expires=600",
		"https://pages.example.org/t/1?token=x&expires=1",
	} {
		m := probing(mediaReply(), nil)
		_, w, _ := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
		rec, texts := postLogged(t, w, hook, siteToken(t, "webtor.io", "", ""), body)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, body)
		assert.JSONEq(t, `{"error":"links carrying credentials or signatures are not accepted","code":"link_signed"}`, rec.Body.String())
		assertNoProbe(t, m)
		for _, s := range texts {
			for _, needle := range []string{"files.example.org", "pages.example.org", "X-Amz"} {
				assert.NotContains(t, s, needle)
			}
		}
	}
}

// Review Focus 4: the probe map keeps a media answer for media doors only: one
// address from a door with media and then from one without is two Probes.
func TestLinkMediaDoorPerCaller(t *testing.T) {
	var asked []bool // requests are sequential: no lock
	m2t := m2tProbing{f: func(_ context.Context, in *m2tp.ProbeRequest) (*m2tp.ProbeReply, error) {
		asked = append(asked, in.GetMedia())
		if in.GetMedia() {
			return mediaReply(), nil
		}
		return refusalReply("file"), nil
	}}
	h, _, ts := mediaWeb(t, m2t, []string{"webtor.io", "rapidapi.com"}, []string{"rapidapi.com"})
	stored(ts, mediaID(t, linkSrc, mediaReply().GetMedia()), "created")
	rec := sendCtx(context.Background(), h, siteToken(t, "rapidapi.com", uidA, ""), linkSrc)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), linkSrc)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, linkFileJSON, rec.Body.String())
	assert.Equal(t, []bool{true, false}, asked)
}

func repeatRedis(t *testing.T) (*miniredis.Miniredis, redis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	cl := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { cl.Close() })
	return mr, cl
}

func TestLinkRepeat(t *testing.T) {
	mr, cl := repeatRedis(t)
	l := newLinks(nil, []string{"webtor.io"}).WithRedis(cl)
	l.repeatKey = []byte("k")
	sk := strings.Repeat("1", 40)
	ctx := context.Background()
	a := callerClaims{UID: uidA}
	b := callerClaims{UID: uidB}
	guest := callerClaims{raw: jwt.MapClaims{"remoteAddress": "203.0.113.7"}}

	assert.Equal(t, repeatFirst, l.repeatOf(ctx, sk, a))
	assert.Equal(t, repeatSelf, l.repeatOf(ctx, sk, a))
	assert.Equal(t, repeatOther, l.repeatOf(ctx, sk, b))
	assert.Equal(t, repeatOther, l.repeatOf(ctx, sk, guest))
	// The key depends on sk: another file's first insertion is first again.
	assert.Equal(t, repeatFirst, l.repeatOf(ctx, strings.Repeat("2", 40), b))
	for _, k := range mr.Keys() {
		v, err := mr.Get(k)
		require.NoError(t, err)
		for _, s := range []string{uidA, uidB, "203.0.113.7"} {
			assert.NotContains(t, k, s)
			assert.NotContains(t, v, s)
		}
	}
	mr.FastForward(25 * time.Hour)
	assert.Equal(t, repeatFirst, l.repeatOf(ctx, sk, b))

	// An empty secret makes the value a plain hash: nothing is written.
	mr2, cl2 := repeatRedis(t)
	l2 := newLinks(nil, []string{"webtor.io"}).WithRedis(cl2)
	assert.Equal(t, repeatUnknown, l2.repeatOf(ctx, sk, a))
	assert.Empty(t, mr2.Keys())

	mr.Close()
	assert.Equal(t, repeatUnknown, l.repeatOf(ctx, sk, a))
	assert.Equal(t, repeatUnknown, newLinks(nil, []string{"webtor.io"}).repeatOf(ctx, sk, a))
}

func TestLinkMediaRepeatMetric(t *testing.T) {
	m := probing(mediaReply(), nil)
	h, w, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
	mr, cl := repeatRedis(t)
	w.links.WithRedis(cl)
	w.links.repeatKey = []byte("k")
	id := mediaID(t, linkSrc, mediaReply().GetMedia())
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Id: id, Outcome: "created"}, nil).Once()
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushLinkReply{Id: id, Outcome: "existing"}, nil)
	ts.On("Files", mock.Anything, filesOf(id), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
	first, other := mediaInserts("created", "webtor.io", "first"), mediaInserts("existing", "webtor.io", "other")
	firstBefore, otherBefore := counter(t, first), counter(t, other)

	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", uidA, ""), linkSrc)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = sendCtx(context.Background(), h, siteToken(t, "webtor.io", uidB, ""), linkSrc)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.EqualValues(t, 1, counter(t, first)-firstBefore)
	assert.EqualValues(t, 1, counter(t, other)-otherBefore)
	// postLink passes the descriptor's sk: the key is the source's.
	norm, err := links.Normalize(linkSrc)
	require.NoError(t, err)
	assert.True(t, mr.Exists(linkRepeatPrefix+links.SourceKey(norm)), "%v", mr.Keys())

	// A door's media series exist from newLinks on, at 0.
	door := strconv.FormatInt(time.Now().UnixNano(), 36) + ".example.net"
	newLinks(m, []string{"webtor.io", door})
	found := false
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			if mf.GetName() == "restapi_link_insert_total" && l["door"] == door && l["kind"] == "media" && l["outcome"] == "created" && l["repeat"] == "other" {
				found = true
				assert.Zero(t, m.GetCounter().GetValue())
			}
		}
	}
	assert.True(t, found)
}

func TestIsLinkBody(t *testing.T) {
	for body, want := range map[string]bool{
		"link:" + linkTestID:      true,
		"LINK:" + linkTestID:      true,
		" link:x ":                true,
		"https://example.org/t/1": true,
		"linkage":                 false,
		sintelMagnet:              false,
	} {
		assert.Equal(t, want, isLinkBody([]byte(body)), body)
	}
}

// pullsDescriptor mocks PullLink(id) with the descriptor linkDescriptor makes of m at src.
func pullsDescriptor(t *testing.T, ts *TorrentStoreClientMock, id, src string, m *m2tp.ProbeMedia) {
	t.Helper()
	d, did, err := linkDescriptor(src, m)
	require.NoError(t, err)
	require.Equal(t, id, did)
	b, err := links.Encode(d)
	require.NoError(t, err)
	ts.On("PullLink", mock.Anything, mock.MatchedBy(func(in *tsp.PullLinkRequest) bool {
		return in.GetId() == id
	}), mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
}

// newMediaReply is mediaReply after the source replaced the file: another ETag.
func newMediaReply() *m2tp.ProbeReply {
	rep := mediaReply()
	rep.GetMedia().Etag = `"6000"`
	return rep
}

// link:<ID> probes the source of the stored descriptor again and answers the
// version it serves now.
func TestLinkNewVersion(t *testing.T) {
	old := mediaID(t, linkSrc, mediaReply().GetMedia())
	newID := mediaID(t, linkSrc, newMediaReply().GetMedia())
	require.NotEqual(t, old, newID)
	tok := siteToken(t, "webtor.io", uidA, "")

	t.Run("twice", func(t *testing.T) {
		m := probing(newMediaReply(), nil)
		h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
		pullsDescriptor(t, ts, old, linkSrc, mediaReply().GetMedia())
		stored(ts, newID, "created")
		created := mediaInserts("created", "webtor.io", "unknown")
		before := counter(t, created)
		for range 2 {
			rec := sendCtx(context.Background(), h, tok, "LINK:"+strings.ToUpper(old))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), `"id":"`+newID+`"`)
			assertLinkBody(t, rec.Body.String())
		}
		// One Probe, keyed r/<old>: the second request is answered from the map.
		m.m.AssertNumberOfCalls(t, "Probe", 1)
		m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
			return in.GetUrl() == linkSrc && in.GetMedia() && in.GetPick() == ""
		}), mock.Anything)
		pushed := pushedLinks(ts)
		require.Len(t, pushed, 2)
		d, err := links.Parse(pushed[0].GetDescriptor_())
		require.NoError(t, err)
		assert.Equal(t, linkSrc, d.Src)
		assert.NoError(t, links.Verify(newID, d))
		assert.EqualValues(t, 2, counter(t, created)-before)
	})

	// The new version does not take the address insertion's answer from the
	// map: it would be the version the address was inserted as, the old ID.
	t.Run("address, then link:", func(t *testing.T) {
		m := NewMagnet2TorrentMock()
		m.m.On("Probe", mock.Anything, mock.Anything, mock.Anything).Return(mediaReply(), nil).Once()
		m.m.On("Probe", mock.Anything, mock.Anything, mock.Anything).Return(newMediaReply(), nil)
		h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
		pullsDescriptor(t, ts, old, linkSrc, mediaReply().GetMedia())
		stored(ts, newID, "created")
		ts.On("Files", mock.Anything, filesOf(old), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
		var ids []string
		for _, body := range []string{linkSrc, "link:" + old} {
			rec := sendCtx(context.Background(), h, tok, body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var rr ResourceResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rr))
			ids = append(ids, rr.ID)
		}
		assert.Equal(t, []string{old, newID}, ids)
		m.m.AssertNumberOfCalls(t, "Probe", 2)
	})
}

// The source serves the version stored: the old ID, existing.
func TestLinkNewVersionSame(t *testing.T) {
	m := probing(mediaReply(), nil)
	h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
	old := mediaID(t, linkSrc, mediaReply().GetMedia())
	pullsDescriptor(t, ts, old, linkSrc, mediaReply().GetMedia())
	stored(ts, old, "existing")
	existing := mediaInserts("existing", "webtor.io", "unknown")
	before := counter(t, existing)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "link:"+old)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"id":"`+old+`"`)
	assert.EqualValues(t, 1, counter(t, existing)-before)
}

// The source serves other bytes under the stored size and validator: the
// validator does not pin its content, and link_changed would send the caller
// to link:<ID> again, to the same answer.
func TestLinkNewVersionChangedUnderValidator(t *testing.T) {
	h, _, ts := mediaWeb(t, probing(mediaReply(), nil), []string{"webtor.io"}, []string{"webtor.io"})
	old := mediaID(t, linkSrc, mediaReply().GetMedia())
	d := mediaDescriptor(linkSrc)
	d.FP = e64
	b, err := links.Encode(d)
	require.NoError(t, err)
	ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
	ts.On("PushLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.AlreadyExists, ""))
	mismatch := mediaInserts("fp_mismatch", "webtor.io", "")
	before := counter(t, mismatch)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "link:"+old)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"error":"the server of this file gives no ranges, length or version, so it cannot be played from there","code":"link_norange"}`, rec.Body.String())
	assert.EqualValues(t, 1, counter(t, mismatch)-before)
	ts.AssertNotCalled(t, "Files", mock.Anything, mock.Anything, mock.Anything)
}

// Every refusal comes before Probe, counted as media.
func TestLinkNewVersionRefusals(t *testing.T) {
	old := mediaID(t, linkSrc, mediaReply().GetMedia())
	const (
		parseJSON = `{"error":"failed to parse link"}`
		doorJSON  = `{"error":"web links are off on this server","code":"link_door"}`
	)
	for _, c := range []struct {
		name    string
		body    string
		domain  string // the caller's claim; "": webtor.io, a door with media
		pull    error  // PullLink's error; nil: old's descriptor
		kind    string // the k of old's descriptor; "": direct
		status  int
		json    string
		outcome string // of restapi_link_insert_total{kind="media"}
		door    string // its door label; "": webtor.io
		pulled  bool   // PullLink is called
	}{
		{name: "torrent ID", body: "link:" + torrentID, status: 400, json: parseJSON, outcome: "refused"},
		{name: "not an ID", body: "link:xyz", status: 400, json: parseJSON, outcome: "refused"},
		{name: "other door", domain: "other.example", status: 403, json: doorJSON, outcome: "link_door", door: "other"},
		{name: "door without media", domain: "rapidapi.com", status: 422, json: linkFileJSON, outcome: "link_file", door: "rapidapi.com"},
		{name: "no record", pull: status.Error(codes.NotFound, ""), status: 422, pulled: true,
			json: `{"error":"the site no longer serves this file","code":"link_gone"}`, outcome: "link_gone"},
		{name: "blocked", pull: status.Error(codes.PermissionDenied, ""), status: 403, pulled: true,
			json: `{"error":"this link is blocked","code":"link_blocked"}`, outcome: "link_blocked"},
		{name: "host_denied", pull: infoErr(codes.PermissionDenied, "torrent-store", "host_denied"), status: 403, pulled: true,
			json: doorJSON, outcome: "link_door"},
		{name: "store without links", pull: status.Error(codes.Unimplemented, ""), status: 422, pulled: true,
			json: linkFileJSON, outcome: "link_file"},
		{name: "not a direct link", kind: "page", status: 422, pulled: true, json: linkFileJSON, outcome: "link_file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := probing(newMediaReply(), nil)
			h, _, ts := mediaWeb(t, m, []string{"webtor.io", "rapidapi.com"}, []string{"webtor.io"})
			if c.pull != nil {
				ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, c.pull)
			} else { // old's descriptor and, what the refusal must not reach, a stored new version
				d := mediaDescriptor(linkSrc)
				d.K = cmp.Or(c.kind, d.K)
				b, err := links.Encode(d)
				require.NoError(t, err)
				ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullLinkReply{Descriptor_: b}, nil)
				stored(ts, mediaID(t, linkSrc, newMediaReply().GetMedia()), "created")
			}
			inserts := mediaInserts(c.outcome, cmp.Or(c.door, "webtor.io"), "")
			before := counter(t, inserts)
			body := cmp.Or(c.body, "link:"+old)
			rec := sendCtx(context.Background(), h, siteToken(t, cmp.Or(c.domain, "webtor.io"), "", ""), body)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			assert.JSONEq(t, c.json, rec.Body.String())
			assert.EqualValues(t, 1, counter(t, inserts)-before)
			if !c.pulled {
				ts.AssertNotCalled(t, "PullLink", mock.Anything, mock.Anything, mock.Anything)
			}
			assertNoProbe(t, m)
			assertNoPushLink(t, ts)
		})
	}

	t.Run("rate", func(t *testing.T) {
		m := probing(refusalReply("none"), nil)
		h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
		pullsDescriptor(t, ts, old, linkSrc, mediaReply().GetMedia())
		tok := siteToken(t, "webtor.io", "", "203.0.113.7")
		assert.Equal(t, repeat(422, 10), postN(h, tok, 10))
		limited := mediaInserts("link_rate", "webtor.io", "")
		before := counter(t, limited)
		rec := sendCtx(context.Background(), h, tok, "link:"+old)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.JSONEq(t, `{"error":"too many links in a row: wait a minute; magnets are not limited","code":"link_rate"}`, rec.Body.String())
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		assert.EqualValues(t, 1, counter(t, limited)-before)
		ts.AssertNotCalled(t, "PullLink", mock.Anything, mock.Anything, mock.Anything)
	})
}

// Review Focus 5. The new version of a file the source has deleted is an
// honest refusal: nothing is stored, the old ID stays as it was, and the code
// says the file is gone, not that a page has no magnet.
func TestLinkNewVersionSourceGone(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, _, ts := mediaWeb(t, m, []string{"webtor.io"}, []string{"webtor.io"})
	old := mediaID(t, linkSrc, mediaReply().GetMedia())
	pullsDescriptor(t, ts, old, linkSrc, mediaReply().GetMedia())
	gone := mediaInserts("link_gone", "webtor.io", "")
	before := counter(t, gone)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", uidA, ""), "link:"+old)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"error":"the site no longer serves this file","code":"link_gone"}`, rec.Body.String())
	assert.EqualValues(t, 1, counter(t, gone)-before)
	ts.AssertNotCalled(t, "PushLink", mock.Anything, mock.Anything, mock.Anything)
}

// The descriptor's address goes to Probe only: never into an answer or a
// log, whatever the store and m2t answer. Their errors carry it to prove only
// their code is logged.
func TestLinkNewVersionNoAddress(t *testing.T) {
	const src = "https://files.example.org/secret-dir/b.mp4"
	hook := logtest.NewGlobal()
	defer hook.Reset()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.DebugLevel)
	old := mediaID(t, src, mediaReply().GetMedia())
	for _, c := range []struct {
		name   string
		rep    *m2tp.ProbeReply
		perr   error // Probe's
		pull   error // PullLink's; nil: old's descriptor
		status int
	}{
		{name: "new version", rep: newMediaReply(), status: 200},
		{name: "source gone", rep: refusalReply("none"), status: 422},
		{name: "no record", pull: status.Error(codes.NotFound, src), status: 422},
		{name: "store unavailable", pull: status.Error(codes.Unavailable, src), status: 503},
		{name: "m2t unavailable", perr: status.Error(codes.Unavailable, src), status: 503},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, w, ts := mediaWeb(t, probing(c.rep, c.perr), []string{"webtor.io"}, []string{"webtor.io"})
			if c.pull != nil {
				ts.On("PullLink", mock.Anything, mock.Anything, mock.Anything).Return(nil, c.pull)
			} else {
				pullsDescriptor(t, ts, old, src, mediaReply().GetMedia())
			}
			stored(ts, mediaID(t, src, newMediaReply().GetMedia()), "created")
			rec, texts := postLogged(t, w, hook, siteToken(t, "webtor.io", "", ""), "link:"+old)
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			for i, s := range texts {
				assert.NotContains(t, s, "secret-dir")
				if i > 0 { // the body may name the host (link.host); a log may not
					assert.NotContains(t, s, "files.example.org")
				}
			}
		})
	}
}
