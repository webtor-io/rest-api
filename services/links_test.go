package services

import (
	"cmp"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	m2tp "github.com/webtor-io/magnet2torrent/proto"
	tsp "github.com/webtor-io/torrent-store/proto"
)

const torrentID = "08ada5a7a6183aae1e09d831df6748d566095a10"

// linkWeb is production's router (w.routes) over a torrent-store mock and m2t,
// links on for doors; as newPrivateWeb, whose resource map now resolves
// magnets through m2t too.
func linkWeb(t *testing.T, m2t Magnet2TorrentGetter, doors ...string) (http.Handler, *Web, *TorrentStoreClientMock) {
	t.Helper()
	h, w, ts, _ := newPrivateWeb(t)
	w.rm.m2t = m2t
	w.links = newLinks(m2t, doors)
	return h, w, ts
}

// siteToken is web-ui's X-Token: the site's domain claim, uid and remoteAddress when given.
func siteToken(t *testing.T, domain, uid, remote string) string {
	t.Helper()
	c := jwt.MapClaims{"domain": domain}
	if uid != "" {
		c["uid"] = uid
	}
	if remote != "" {
		c["remoteAddress"] = remote
	}
	return signed(t, c)
}

// sendCtx POSTs body to /resource/ with tok in X-Token on ctx.
func sendCtx(ctx context.Context, h http.Handler, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/resource/", strings.NewReader(body)).WithContext(ctx)
	if tok != "" {
		req.Header.Set("X-Token", tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// m2tProbing is a magnet2torrent whose Probe is f: unlike the testify mock it can watch its ctx.
type m2tProbing struct {
	m2tp.Magnet2TorrentClient
	f func(ctx context.Context, in *m2tp.ProbeRequest) (*m2tp.ProbeReply, error)
}

func (m m2tProbing) Probe(ctx context.Context, in *m2tp.ProbeRequest, _ ...grpc.CallOption) (*m2tp.ProbeReply, error) {
	return m.f(ctx, in)
}
func (m m2tProbing) Get() (m2tp.Magnet2TorrentClient, error) { return m, nil }

func refusalReply(class string) *m2tp.ProbeReply {
	return &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Refusal{Refusal: &m2tp.ProbeRefusal{Class: class}}}
}

// probing is a magnet2torrent mock whose Probe answers rep, err.
func probing(rep *m2tp.ProbeReply, err error) *Magnet2TorrentMock {
	m := NewMagnet2TorrentMock()
	m.m.On("Probe", mock.Anything, mock.Anything, mock.Anything).Return(rep, err)
	return m
}

func assertNoProbe(t *testing.T, m *Magnet2TorrentMock) {
	t.Helper()
	m.m.AssertNotCalled(t, "Probe", mock.Anything, mock.Anything, mock.Anything)
}

func linkInserts(outcome, door string) prometheus.Counter {
	return linkInsertTotal.WithLabelValues(linkKindTorrent, outcome, door, "")
}

// Without links a web address is what it was before them: a body that is not a torrent.
func TestLinksOffKeepsOldRefusal(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, w, _ := linkWeb(t, m, "webtor.io")
	w.links = nil
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "failed to parse torrent")
	assertNoProbe(t, m)
}

// linksFromEnv runs NewLinks with m2t and, of the link variables, only env
// set; it returns the Links and what was logged.
func linksFromEnv(t *testing.T, env map[string]string, m2t Magnet2TorrentGetter) (*Links, []*log.Entry) {
	t.Helper()
	for _, k := range []string{"MAGNET2TORRENT_SERVICE_HOST", "MAGNET2TORRENT_HOST", "LINK_DOORS", "LINK_MEDIA_DOORS", "LINK_OWN_HOSTS",
		"LINK_RESOLVER_SERVICE_HOST", "LINK_RESOLVER_SERVICE_PORT", "LINK_RESOLVER_PORT", "LINK_PLATFORMS_FILE"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	discardLog(t)
	hook := test.NewGlobal()
	var l *Links
	app := cli.NewApp()
	app.Flags = RegisterLinkFlags(RegisterLinkResolverFlags(RegisterMagnet2TorrentFlags(nil)))
	app.Action = func(ctx *cli.Context) error {
		l = NewLinks(ctx, m2t, NewLinkResolver(ctx))
		return nil
	}
	require.NoError(t, app.Run([]string{"rest-api"}))
	return l, hook.AllEntries()
}

func TestNewLinksStartupLines(t *testing.T) {
	for _, c := range []struct {
		name  string
		env   map[string]string
		line  string
		doors map[string]bool // nil: links off
	}{
		{"no host", map[string]string{"LINK_DOORS": "webtor.io"}, "links: off, MAGNET2TORRENT_SERVICE_HOST is not set", nil},
		{"no doors", map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_DOORS": ""}, "links: off, LINK_DOORS is empty", nil},
		{"blank doors", map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_DOORS": " , "}, "links: off, LINK_DOORS is empty", nil},
		{"on", map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_DOORS": "Webtor.io,rapidapi.com"},
			"links: on, LINK_DOORS=webtor.io,rapidapi.com", map[string]bool{"webtor.io": true, "rapidapi.com": true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m2t := NewMagnet2TorrentMock()
			l, entries := linksFromEnv(t, c.env, m2t)
			var lines []string
			for _, e := range entries {
				if strings.HasPrefix(e.Message, "links:") {
					assert.Equal(t, log.InfoLevel, e.Level)
					lines = append(lines, e.Message)
				}
			}
			assert.Equal(t, []string{c.line}, lines)
			if c.doors == nil {
				assert.Nil(t, l)
				return
			}
			require.NotNil(t, l)
			assert.Equal(t, c.doors, l.doors)
			assert.Same(t, m2t, l.m2t)
		})
	}
}

func TestLinkDoor(t *testing.T) {
	for _, c := range []struct {
		name string
		tok  string
		open bool
	}{
		{"webtor.io", siteToken(t, "webtor.io", "", ""), true},
		{"rapidapi.com", siteToken(t, "rapidapi.com", uidA, ""), true},
		{"claim case", siteToken(t, "WebTor.io", "", ""), true},
		{"other domain", siteToken(t, "other.example", "", ""), false},
		{"no token", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := probing(refusalReply("none"), nil)
			h, _, _ := linkWeb(t, m, "webtor.io", "rapidapi.com")
			rec := sendCtx(context.Background(), h, c.tok, "https://example.org/t/1")
			if c.open {
				assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
				m.m.AssertNumberOfCalls(t, "Probe", 1)
				return
			}
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.JSONEq(t, `{"error":"web links are off on this server","code":"link_door"}`, rec.Body.String())
			assertNoProbe(t, m)
		})
	}
}

// What each answer of Probe becomes, and what it counts.
func TestLinkOutcomes(t *testing.T) {
	torrentReply := &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Torrent{Torrent: loadSintel(t)}}
	magnetReply := &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Magnet{Magnet: sintelMagnet}}
	type row struct {
		name       string
		rep        *m2tp.ProbeReply
		err        error
		status     int
		body       string // JSONEq for a refusal; a substring for 200
		outcome    string
		retryAfter string
		kind       string // "": torrent
	}
	rows := []row{
		{name: "torrent", rep: torrentReply, status: 200, body: `"id":"` + torrentID + `"`, outcome: "ok"},
		{name: "magnet", rep: magnetReply, status: 200, body: `"id":"` + torrentID + `"`, outcome: "ok"},
		{name: "candidates", rep: &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Candidates{Candidates: &m2tp.ProbeCandidates{Items: []*m2tp.ProbeCandidate{
			{Name: "A", Size: 7, Infohash: strings.Repeat("a", 40)},
			{Name: "B", Size: 0, Infohash: strings.Repeat("b", 40)},
			{Name: "C", Size: 9, Infohash: strings.Repeat("c", 40)},
		}}}}, status: 422, outcome: "link_several",
			body: `{"error":"this page has several torrents: pick one with ?pick=<infohash>","code":"link_several","candidates":[` +
				`{"name":"A","size":7,"infohash":"` + strings.Repeat("a", 40) + `","pick":"` + strings.Repeat("a", 40) + `"},` +
				`{"name":"B","size":0,"infohash":"` + strings.Repeat("b", 40) + `","pick":"` + strings.Repeat("b", 40) + `"},` +
				`{"name":"C","size":9,"infohash":"` + strings.Repeat("c", 40) + `","pick":"` + strings.Repeat("c", 40) + `"}]}`},
		{name: "media", rep: &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Media{Media: &m2tp.ProbeMedia{Size: 1 << 30}}}, status: 422, outcome: "link_file",
			body: `{"error":"this links to a file, not to a torrent","code":"link_file"}`, kind: "media"},
		{name: "unknown class", rep: refusalReply("brand-new"), status: 422, outcome: "link_refused",
			body: `{"error":"the site refused: pages behind a sign-in are not opened, upload the .torrent file","code":"link_refused"}`},
		{name: "deadline", err: status.Error(codes.DeadlineExceeded, ""), status: 422, outcome: "link_timeout",
			body: `{"error":"the site did not answer in time","code":"link_timeout"}`},
		{name: "busy", err: infoErr(codes.ResourceExhausted, "magnet2torrent", "probe_busy"), status: 429, outcome: "link_busy", retryAfter: "30",
			body: `{"error":"busy: try again in a minute","code":"link_busy"}`},
		{name: "unavailable", err: status.Error(codes.Unavailable, ""), status: 503, outcome: "error",
			body: `{"error":"magnet2torrent unavailable"}`},
		{name: "exhausted, not busy", err: status.Error(codes.ResourceExhausted, ""), status: 503, outcome: "error",
			body: `{"error":"magnet2torrent unavailable"}`},
		{name: "no result", rep: &m2tp.ProbeReply{}, status: 503, outcome: "error",
			body: `{"error":"magnet2torrent unavailable"}`},
		{name: "torrent that does not parse", rep: &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Torrent{Torrent: []byte("d4:junke")}},
			status: 422, outcome: "link_none", body: `{"error":"no magnet or .torrent file on this page","code":"link_none"}`},
	}
	for _, c := range []struct{ class, msg string }{
		{"none", "no magnet or .torrent file on this page"},
		{"listing", "this page lists many torrents: open the page of one"},
		{"protected", "the site is behind a bot check: copy the magnet from it"},
		{"refused", "the site refused: pages behind a sign-in are not opened, upload the .torrent file"},
		{"timeout", "the site did not answer in time"},
		{"local", "the address leads into a local network"},
		{"cloud", "this is a cloud drive page"},
		{"platform", "links to video services are not opened"},
		{"file", "this links to a file, not to a torrent"},
		{"signed", "links carrying credentials or signatures are not accepted"},
		{"norange", "the server of this file gives no ranges, length or version, so it cannot be played from there"},
		{"type", "this file is neither video nor audio"},
	} {
		r := row{name: "class " + c.class, rep: refusalReply(c.class), status: 422, outcome: "link_" + c.class,
			body: `{"error":"` + c.msg + `","code":"link_` + c.class + `"}`}
		if c.class == "file" || c.class == "norange" || c.class == "type" {
			r.kind = "media"
		}
		rows = append(rows, r)
	}
	hook := test.NewGlobal()
	defer hook.Reset()
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			m := probing(c.rep, c.err)
			m.m.On("Magnet2Torrent", mock.Anything, mock.Anything, mock.Anything).Return(&m2tp.Magnet2TorrentReply{Torrent: loadSintel(t)}, nil).Maybe()
			h, _, ts := linkWeb(t, m, "webtor.io")
			ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.NotFound, "not found")).Maybe()
			ts.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushReply{}, nil).Maybe()
			inserts := linkInsertTotal.WithLabelValues(cmp.Or(c.kind, "torrent"), c.outcome, "webtor.io", "")
			before := counter(t, inserts)
			hook.Reset()
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
			// One line a refusal, none a success.
			var refused []*log.Entry
			for _, e := range hook.AllEntries() {
				if e.Message == "link insert refused" {
					refused = append(refused, e)
				}
			}
			if c.status == 200 {
				assert.Empty(t, refused, "%s: a refusal line, want none", c.name)
			} else if assert.Len(t, refused, 1, "%s: refusal lines, want 1", c.name) {
				assert.Equal(t, log.InfoLevel, refused[0].Level)
				assert.Equal(t, log.Fields{"outcome": c.outcome, "kind": cmp.Or(c.kind, "torrent"), "door": "webtor.io",
					"source": "example.org"}, refused[0].Data)
			}
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			if c.status == 200 {
				assert.Contains(t, rec.Body.String(), c.body)
			} else {
				assert.JSONEq(t, c.body, rec.Body.String())
			}
			assert.Equal(t, c.retryAfter, rec.Header().Get("Retry-After"))
			assert.EqualValues(t, 1, counter(t, inserts)-before)
			m.m.AssertNumberOfCalls(t, "Probe", 1)
		})
	}
}

// A refusal's log line names the site the address leads to, its registrable
// domain, and nothing else a user typed: no subdomain, port, path or query;
// an IP address is just ip.
func TestLinkSource(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{"https://U:P@Src.Example.org:8443/p/abc?k=v#f", "example.org"},
		{"  HTTPS://Example.org/t/1\n", "example.org"},
		{"https://a.b.Example.co.uk/x", "example.co.uk"}, // the public suffix is co.uk
		{"https://www.example.org./x", "example.org"},    // a fully qualified name
		// A hosting platform's suffix (the private section of the list) is
		// the site: the label before it is the user's bucket, tunnel or home.
		{"https://pub-0123456789abcdef.r2.dev/v.mp4", "r2.dev"},
		{"https://myhome.duckdns.org:8096/v.mp4", "duckdns.org"},
		{"https://alice.github.io/v.mp4", "github.io"},
		{"https://mybucket.s3.eu-west-1.amazonaws.com/v.mp4", "amazonaws.com"},
		{"https://myname.blogspot.co.uk/x", "blogspot.co.uk"}, // a private suffix under co.uk
		{"https://a.y.corp/x", "y.corp"},                      // an unlisted top-level domain
		{"https://city.kawasaki.jp/x", "city.kawasaki.jp"},    // an exception to *.kawasaki.jp
		{"http://[::1]:80/x", "ip"},
		{"https://10.0.0.5:8443/x", "ip"},
		{"http://[fe80::1%25en0]/x", "ip"},
		{"https://127.1/x", "ip"},  // IPv4 to a browser: the last label is a number
		{"https://10.0x1/x", "ip"}, // in hex too
		{"https://co.uk/x", ""},    // a public suffix has no registrable domain
		{"https://a..org/x", ""},   // nor a host with an empty label before it
		{"https://localhost:8080/x", ""},
		{"link:a71016d62482a5939f139a2e6119b74b34ee2998", ""},
		{"https://", ""},
		{"ftp://example.org/x", ""},
		{"%zz", ""},
	} {
		assert.Equal(t, c.want, linkSource(c.body), "%q", c.body)
	}
}

// The source's own timeout comes as a refusal in the answer: the spec's case.
func TestLinkSourceTimeout(t *testing.T) {
	h, _, _ := linkWeb(t, probing(refusalReply("timeout"), nil), "webtor.io")
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, `{"error":"the site did not answer in time","code":"link_timeout"}`, rec.Body.String())
}

func TestLinkUserinfoSigned(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "webtor.io")
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://u:p@example.org/a.torrent")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, `{"error":"links carrying credentials or signatures are not accepted","code":"link_signed"}`, rec.Body.String())
	assertNoProbe(t, m)
}

// An address without a host is the user's typo: 400, never a magnet2torrent
// error (InvalidArgument there would be a 503).
func TestLinkWithoutHost(t *testing.T) {
	for _, body := range []string{"https://", "http:///a.torrent", "http://:80/"} {
		t.Run(body, func(t *testing.T) {
			m := probing(refusalReply("none"), nil)
			h, _, _ := linkWeb(t, m, "webtor.io")
			rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.JSONEq(t, `{"error":"failed to parse link"}`, rec.Body.String())
			assertNoProbe(t, m)
		})
	}
}

// Pasted as copied: blanks and a line break around it, the scheme in capitals.
func TestLinkBodyAsPasted(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "webtor.io")
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "  HTTPS://Example.org/t/1\n")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
		return in.GetUrl() == "https://example.org/t/1" && in.GetPick() == ""
	}), mock.Anything)
}

// A body over maxLinkLen is not read as an address: parsed as a .torrent, as before links.
func TestLinkBodyTooLong(t *testing.T) {
	for _, c := range []struct {
		n      int
		status int
	}{{maxLinkLen, http.StatusUnprocessableEntity}, {maxLinkLen + 1, http.StatusBadRequest}} {
		m := probing(refusalReply("none"), nil)
		h, _, _ := linkWeb(t, m, "webtor.io")
		body := "https://example.org/"
		body += strings.Repeat("a", c.n-len(body))
		rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), body)
		assert.Equal(t, c.status, rec.Code, c.n)
		if c.status == http.StatusBadRequest {
			assert.Contains(t, rec.Body.String(), "failed to parse torrent")
			assertNoProbe(t, m)
		}
	}
}

// A panic in the probe loader is a panic: logged with its stack and counted
// for RestAPIPanics, not a 503 from magnet2torrent; and an error, whatever
// its text says.
func TestLinkProbePanic(t *testing.T) {
	m2t := m2tProbing{f: func(context.Context, *m2tp.ProbeRequest) (*m2tp.ProbeReply, error) { panic("not found") }}
	h, _, _ := linkWeb(t, m2t, "webtor.io")
	panics, errs := panicsTotal.WithLabelValues("/resource/"), linkInserts("error", "webtor.io")
	panicsBefore, errsBefore := counter(t, panics), counter(t, errs)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.EqualValues(t, 1, counter(t, panics)-panicsBefore)
	assert.EqualValues(t, 1, counter(t, errs)-errsBefore)
}

func TestLinkPick(t *testing.T) {
	const ih2 = "0123456789abcdef0123456789abcdef01234567"
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "webtor.io")
	tok := siteToken(t, "webtor.io", "", "")
	rec := send(t, h, "POST", "/resource/?pick="+strings.ToUpper(ih2), tok, []byte("https://example.org/t/1"))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	m.m.AssertCalled(t, "Probe", mock.Anything, mock.MatchedBy(func(in *m2tp.ProbeRequest) bool {
		return in.GetPick() == ih2
	}), mock.Anything)
	for _, pick := range []string{"xyz", "abcde", ih2 + "0", "7"} { // abcde passes sha1R, which allows 5 to 40; 7 is a clip off a rule host
		rec := send(t, h, "POST", "/resource/?pick="+pick, tok, []byte("https://example.org/t/1"))
		assert.Equal(t, http.StatusBadRequest, rec.Code, pick)
		assert.JSONEq(t, `{"error":"pick must be an infohash or the number of a clip"}`, rec.Body.String())
	}
	m.m.AssertNumberOfCalls(t, "Probe", 1)
}

// One address, a private .torrent, pasted by two users and a guest: one
// Probe, a record for each caller, the guest refused. The map shares
// magnet2torrent's answer, never what was stored from it.
func TestLinkPrivateTorrentPerCaller(t *testing.T) {
	priv := privateTorrent(t)
	m := probing(&m2tp.ProbeReply{Result: &m2tp.ProbeReply_Torrent{Torrent: priv}}, nil)
	h, _, ts := linkWeb(t, m, "webtor.io")
	inserted := &tsp.PushReply{RecordOutcome: "inserted"}
	ts.On("Push", mock.Anything, pushBy(uidA), mock.Anything).Return(inserted, nil).Once()
	ts.On("Push", mock.Anything, pushBy(uidB), mock.Anything).Return(inserted, nil).Once()
	ts.On("Push", mock.Anything, pushBy(""), mock.Anything).
		Return(nil, infoErr(codes.FailedPrecondition, "torrent-store", "private_needs_account")).Once()
	for _, uid := range []string{uidA, uidB} {
		rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", uid, ""), "https://example.org/t/1")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"private":true`)
		assert.NotContains(t, rec.Body.String(), "tracker.invalid")
	}
	refused := linkInserts("refused", "webtor.io")
	before := counter(t, refused)
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"private_needs_account"`)
	assert.EqualValues(t, 1, counter(t, refused)-before)
	m.m.AssertNumberOfCalls(t, "Probe", 1)
	ts.AssertExpectations(t)
}

// The address is the user's: never in an answer, in logrus or in the access
// log (which prints a request's errors), whatever comes back. Its registrable
// domain is logged once, as source of the refusal line, and nothing more of it.
func TestLinkNoAddressInAnswerOrLog(t *testing.T) {
	const addr = "https://src.example.org/secret-path?k=v"
	hook := test.NewGlobal()
	defer hook.Reset()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.DebugLevel)
	several := &m2tp.ProbeReply{Result: &m2tp.ProbeReply_Candidates{Candidates: &m2tp.ProbeCandidates{Items: []*m2tp.ProbeCandidate{
		{Name: "A", Infohash: strings.Repeat("a", 40)}, {Name: "B", Infohash: strings.Repeat("b", 40)},
	}}}}
	for _, c := range []struct {
		name string
		rep  *m2tp.ProbeReply
		err  error
		tok  string
		body string
	}{
		{"none", refusalReply("none"), nil, "webtor.io", addr},
		{"several", several, nil, "webtor.io", addr},
		{"unavailable", nil, status.Error(codes.Unavailable, addr), "webtor.io", addr},
		{"deadline", nil, status.Error(codes.DeadlineExceeded, addr), "webtor.io", addr},
		{"busy", nil, infoErr(codes.ResourceExhausted, "magnet2torrent", "probe_busy"), "webtor.io", addr},
		{"door", refusalReply("none"), nil, "other.example", addr},
		{"signed", refusalReply("none"), nil, "webtor.io", "https://u:p@src.example.org/secret-path?k=v"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, w, _ := linkWeb(t, probing(c.rep, c.err), "webtor.io")
			rec, texts := postLogged(t, w, hook, siteToken(t, c.tok, "", ""), c.body)
			require.GreaterOrEqual(t, rec.Code, 400)
			for _, s := range texts { // the refusal line too, source and all
				for _, needle := range []string{"secret-path", "k=v", "u:p", "src.example.org"} {
					assert.NotContains(t, s, needle)
				}
			}
			var refused []*log.Entry
			for _, e := range hook.AllEntries() {
				if e.Message == "link insert refused" {
					refused = append(refused, e)
				}
			}
			require.Len(t, refused, 1)
			assert.Equal(t, "example.org", refused[0].Data["source"])
			door := "webtor.io"
			if c.tok != door {
				door = "other"
			}
			assert.Equal(t, door, refused[0].Data["door"])
		})
	}
}

// A failed Probe is logged with its gRPC code: a reply magnet2torrent could
// not marshal (Internal) is told from a pod that is gone (Unavailable).
func TestLinkUpstreamCodeLogged(t *testing.T) {
	h, _, _ := linkWeb(t, probing(nil, status.Error(codes.Internal, "grpc: error while marshaling")), "webtor.io")
	hook := test.NewGlobal()
	defer hook.Reset()
	rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"error":"magnet2torrent unavailable"}`, rec.Body.String())
	var msgs []string
	for _, e := range hook.AllEntries() {
		msgs = append(msgs, e.Message)
	}
	assert.Contains(t, msgs, "Probe Internal: magnet2torrent unavailable")
}

// A magnet2torrent that predates Probe: links are off, not a 503 that wakes
// RestAPIServerErrors, and said once a process.
func TestLinkWithoutProbeIsDoor(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	m2tp.RegisterMagnet2TorrentServer(gs, &m2tp.UnimplementedMagnet2TorrentServer{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	m2t := &Magnet2Torrent{host: "127.0.0.1", port: lis.Addr().(*net.TCPAddr).Port}
	t.Cleanup(m2t.Close)
	h, _, _ := linkWeb(t, m2t, "webtor.io")
	hook := test.NewGlobal()
	defer hook.Reset()
	errs := upstreamRequestsTotal.WithLabelValues(upstreamMagnet2Torrent, "Probe", outcomeError)
	before := counter(t, errs)
	for range 2 {
		rec := sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.JSONEq(t, `{"error":"web links are off on this server","code":"link_door"}`, rec.Body.String())
	}
	n := 0
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "has no Probe") {
			n++
		}
	}
	assert.Equal(t, 1, n)
	assert.EqualValues(t, 2, counter(t, errs)-before)
}

// linkSeriesOf lists the series of restapi_link_insert_total of kind and
// door: the outcome, and "/" and the repeat when it has one.
func linkSeriesOf(t *testing.T, kind, door string) []string {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	var outcomes []string
	for _, mf := range mfs {
		if mf.GetName() != "restapi_link_insert_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			if l["door"] == door && l["kind"] == kind {
				assert.Zero(t, m.GetCounter().GetValue())
				s := l["outcome"]
				if l["repeat"] != "" {
					s += "/" + l["repeat"]
				}
				outcomes = append(outcomes, s)
			}
		}
	}
	return outcomes
}

func TestLinkInsertMetric(t *testing.T) {
	// A door no other test (and no earlier -count run) uses: its series exist from newLinks on, at 0.
	door := strconv.FormatInt(time.Now().UnixNano(), 36) + ".example.org"
	kinds := []string{"torrent", "media", "clip"}
	for _, kind := range kinds {
		assert.Empty(t, linkSeriesOf(t, kind, door))
	}
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "webtor.io", door)
	for _, kind := range kinds {
		assert.ElementsMatch(t, []string{"ok", "refused", "canceled", "error", "fp_mismatch",
			"created/first", "created/self", "created/other", "created/unknown",
			"existing/first", "existing/self", "existing/other", "existing/unknown",
			"existing_mismatch/first", "existing_mismatch/self", "existing_mismatch/other", "existing_mismatch/unknown",
			"link_none", "link_listing", "link_several", "link_protected", "link_refused", "link_timeout", "link_local",
			"link_file", "link_cloud", "link_platform", "link_signed", "link_door", "link_rate", "link_busy",
			"link_norange", "link_type", "link_changed", "link_blocked", "link_gone", "link_own",
			"link_clip_unavailable", "link_clip_noformat", "link_clip_broken", "link_clip_private", "link_clip_none"},
			linkSeriesOf(t, kind, door), kind)
	}

	none, closed := linkInserts("link_none", "webtor.io"), linkInserts("link_door", "other")
	noneBefore, closedBefore := counter(t, none), counter(t, closed)
	sendCtx(context.Background(), h, siteToken(t, "webtor.io", "", ""), "https://example.org/t/1")
	sendCtx(context.Background(), h, siteToken(t, "other.example", "", ""), "https://example.org/t/1")
	assert.EqualValues(t, 1, counter(t, none)-noneBefore)
	assert.EqualValues(t, 1, counter(t, closed)-closedBefore)
}

func TestLinkProbeOutlivesFirstCaller(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	m2t := m2tProbing{f: func(ctx context.Context, _ *m2tp.ProbeRequest) (*m2tp.ProbeReply, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return refusalReply("none"), nil
		case <-ctx.Done(): // a probe bound to the first request dies with it
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}}
	h, _, _ := linkWeb(t, m2t, "webtor.io")
	tok := siteToken(t, "webtor.io", "", "")
	canceled := linkInserts("canceled", "webtor.io")
	before := counter(t, canceled)
	ctx1, cancel1 := context.WithCancel(context.Background())
	first, second := make(chan int, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- sendCtx(ctx1, h, tok, "https://example.org/t/1").Code }()
	<-started
	go func() { second <- sendCtx(context.Background(), h, tok, "https://example.org/t/1") }()
	cancel1()
	select {
	case r := <-second:
		t.Fatalf("answered before the probe was released: %d %s", r.Code, r.Body.String())
	case <-time.After(300 * time.Millisecond): // a probe on ctx1 would have failed by now
	}
	close(release)
	r2 := <-second
	assert.Equal(t, http.StatusUnprocessableEntity, r2.Code, r2.Body.String())
	assert.Contains(t, r2.Body.String(), `"code":"link_none"`)
	assert.Equal(t, http.StatusRequestTimeout, <-first)
	assert.EqualValues(t, 1, calls.Load())
	assert.EqualValues(t, 1, counter(t, canceled)-before)
}

func TestLinkRateKey(t *testing.T) {
	for name, c := range map[string]struct {
		cl   callerClaims
		want string
	}{
		"uid":           {callerClaims{UID: uidA, raw: jwt.MapClaims{"remoteAddress": "203.0.113.7"}}, "uid:" + uidA},
		"ipv4":          {callerClaims{raw: jwt.MapClaims{"remoteAddress": "203.0.113.7"}}, "ip:203.0.113.7"},
		"ipv4 in ipv6":  {callerClaims{raw: jwt.MapClaims{"remoteAddress": "::ffff:203.0.113.7"}}, "ip:203.0.113.7"},
		"ipv6 /64":      {callerClaims{raw: jwt.MapClaims{"remoteAddress": "2001:db8:1:2:aaaa::1"}}, "ip:2001:db8:1:2::/64"},
		"ipv6 same /64": {callerClaims{raw: jwt.MapClaims{"remoteAddress": "2001:db8:1:2:bbbb::2"}}, "ip:2001:db8:1:2::/64"},
		"ipv6 next /64": {callerClaims{raw: jwt.MapClaims{"remoteAddress": "2001:db8:1:3::1"}}, "ip:2001:db8:1:3::/64"},
		"garbage":       {callerClaims{raw: jwt.MapClaims{"remoteAddress": "x"}}, "none"},
		"no token":      {callerClaims{}, "none"},
	} {
		if got := linkRateKey(c.cl); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// postN sends n copies of a link with tok and returns the status codes.
func postN(h http.Handler, tok string, n int) []int {
	var out []int
	for range n {
		out = append(out, sendCtx(context.Background(), h, tok, "https://example.org/t/1").Code)
	}
	return out
}

func repeat(code, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = code
	}
	return out
}

func TestLinkRateLimited(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	m.m.On("Magnet2Torrent", mock.Anything, mock.Anything, mock.Anything).Return(&m2tp.Magnet2TorrentReply{Torrent: loadSintel(t)}, nil).Maybe()
	h, _, ts := linkWeb(t, m, "webtor.io")
	ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.NotFound, "not found")).Maybe()
	ts.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PushReply{}, nil).Maybe()
	tok := siteToken(t, "webtor.io", "", "203.0.113.7")
	limited := linkInserts("link_rate", "webtor.io")
	before := counter(t, limited)
	assert.Equal(t, repeat(422, 10), postN(h, tok, 10))
	rec := sendCtx(context.Background(), h, tok, "https://example.org/t/1")
	assert.Equal(t, 429, rec.Code)
	assert.JSONEq(t, `{"error":"too many links in a row: wait a minute; magnets are not limited","code":"link_rate"}`, rec.Body.String())
	assert.Equal(t, "10", rec.Header().Get("Retry-After"))
	assert.Equal(t, 1.0, counter(t, limited)-before)
	// Only the address branch is limited.
	rec = sendCtx(context.Background(), h, tok, sintelMagnet)
	assert.NotEqual(t, 429, rec.Code, rec.Body.String())
}

func TestLinkRateRapidAPIPerKey(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "rapidapi.com")
	a := siteToken(t, "rapidapi.com", uidA, "203.0.113.7") // one NAT, two keys
	assert.Equal(t, repeat(422, 10), postN(h, a, 10))
	assert.Equal(t, []int{429}, postN(h, a, 1))
	assert.Equal(t, []int{422}, postN(h, siteToken(t, "rapidapi.com", uidB, "203.0.113.7"), 1))
}

func TestLinkRateCommonBucket(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "webtor.io")
	assert.Equal(t, repeat(422, 10), postN(h, siteToken(t, "webtor.io", "", ""), 10))
	assert.Equal(t, []int{429}, postN(h, signed(t, jwt.MapClaims{"domain": "webtor.io", "sessionID": "other"}), 1))
}

func TestLinkRateClosedDoorFree(t *testing.T) {
	m := probing(refusalReply("none"), nil)
	h, _, _ := linkWeb(t, m, "webtor.io")
	assert.Equal(t, repeat(403, 20), postN(h, siteToken(t, "other.example", "", "203.0.113.7"), 20))
	assert.Equal(t, []int{422}, postN(h, siteToken(t, "webtor.io", "", "203.0.113.7"), 1))
}

func TestLinkRateShared(t *testing.T) {
	cl := newTestRedis(t)
	m := probing(refusalReply("none"), nil)
	h1, w1, _ := linkWeb(t, m, "webtor.io")
	h2, w2, _ := linkWeb(t, m, "webtor.io")
	w1.links.WithRedis(cl)
	w2.links.WithRedis(cl)
	tok := siteToken(t, "webtor.io", "", "203.0.113.7")
	assert.Equal(t, repeat(422, 10), postN(h1, tok, 10))
	assert.Equal(t, []int{429}, postN(h2, tok, 1))
}
