package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webtor-io/rest-api/services/uploads"
)

const uidV = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// fixtureA and fixtureB are web-ui's Grant on the wire (contract §1.2): id
// uploadKind0, exp 1798761600. fixtureC is a viewer of a uid alone:
// sessionID, domain, agent and remoteAddress are written empty, role and
// rate are left out.
const (
	fixtureA = `{"exp":1798761600,"sessionID":"session","domain":"example.org","agent":"agent/1.0","remoteAddress":"192.0.2.10","hash":"9c5db5752b7c0123456789abcdef0123456789ab","uid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","up":"new","lim":10737418240}`
	fixtureB = `{"exp":1798761600,"rate":"10M","role":"free","sessionID":"session","domain":"example.org","agent":"agent/1.0","remoteAddress":"192.0.2.10","hash":"9c5db5752b7c0123456789abcdef0123456789ab","uid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","up":"add","lim":1}`
	fixtureC = `{"exp":1798761600,"sessionID":"","domain":"","agent":"","remoteAddress":"","hash":"9c5db5752b7c0123456789abcdef0123456789ab","uid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","up":"new","lim":1}`
)

func viewerA() uploadViewer {
	return uploadViewer{UID: uidV, SessionID: "session", Domain: "example.org", Agent: "agent/1.0", RemoteAddress: "192.0.2.10"}
}

// internalToken is web-ui's X-Token on the wire (InternalClaims).
func internalToken(t *testing.T) string {
	t.Helper()
	return signed(t, jwt.MapClaims{"exp": time.Now().Add(time.Hour).Unix(), "sessionID": "", "domain": "",
		"agent": "", "remoteAddress": "", "internal": true})
}

// uploadTokenBody is a valid POST /internal/uploads/token body for a new
// upload, changed by mut before it is marshalled.
func uploadTokenBody(mut func(m map[string]any)) []byte {
	m := map[string]any{"up": "new", "lim": int64(10737418240), "exp": time.Now().Add(15 * time.Minute).Unix(),
		"viewer": map[string]any{"uid": uidV, "sessionID": "session", "domain": "example.org", "role": "", "rate": "",
			"agent": "agent/1.0", "remoteAddress": "192.0.2.10"}}
	if mut != nil {
		mut(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

func viewerOf(m map[string]any) map[string]any { return m["viewer"].(map[string]any) }

// uploadRoutes are the /internal/uploads routes and what each answers web-ui's X-Token.
var uploadRoutes = []struct {
	method, path string
	ok           int
}{
	{"POST", "/internal/uploads/token", 200},
	{"PUT", "/internal/uploads/" + uploadKind0, 204},
	{"DELETE", "/internal/uploads/" + uploadKind0, 204},
}

// uploadCallMethods are the methods of /internal/uploads/:id and their
// method label in the upstream metrics.
var uploadCallMethods = []struct{ method, metric string }{
	{"PUT", uploadSealMethod},
	{"DELETE", uploadDeleteMethod},
}

// seederAnswer stands in for torrent-http-proxy and the seeder behind it on
// the service calls of uploadKind0 under prefix (moved from web-ui's
// services/uploads/delete_test.go): status, but first 403 to a token that is
// not {hash: uploadKind0, internal: true, up: "add", lim > 0, exp}.
func seederAnswer(t *testing.T, prefix string, status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if want := prefix + uploadKind0 + "/"; r.URL.Path != want {
			t.Errorf("path %q, want %q", r.URL.Path, want)
		}
		q := r.URL.Query()
		if q.Get("api-key") != uploadAPIKey {
			t.Errorf("api-key %q, want %q", q.Get("api-key"), uploadAPIKey)
		}
		if r.Method == http.MethodPut && (r.ContentLength != 0 || q.Has("offset") || q.Has("size")) {
			t.Errorf("seal: length %d, query %v; want no body, no offset or size", r.ContentLength, q)
		}
		c, err := parseToken(q.Get("token"), tokenTestSecret)
		if err != nil {
			t.Errorf("token: %v", err)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		keys := make([]string, 0, len(c))
		for k := range c {
			keys = append(keys, k)
		}
		assert.ElementsMatch(t, []string{"hash", "internal", "up", "lim", "exp"}, keys, "a service token is no viewer's")
		_, exp := c["exp"]
		lim, _ := c["lim"].(float64)
		if !exp || c["internal"] != true || c["up"] != "add" || c["hash"] != uploadKind0 || lim <= 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if lim != 1 {
			t.Errorf("lim %v, want 1", lim)
		}
		w.WriteHeader(status)
	}
}

// uploadCallWeb is newPrivateWeb whose uploads go to a fake THP serving h.
func uploadCallWeb(t *testing.T, h http.HandlerFunc) (http.Handler, *Web, *fakeTHP) {
	t.Helper()
	f := newFakeTHP(t, h)
	hh, w, _, _ := newPrivateWeb(t)
	w.rm.uploads = f.manifest("/")
	return hh, w, f
}

func TestUploadTokenWire(t *testing.T) {
	b := viewerA()
	b.Role, b.Rate = "free", "10M"
	for _, tc := range []struct {
		name, want string
		r          uploadTokenRequest
	}{
		{"A", fixtureA, uploadTokenRequest{Up: "new", Lim: 10737418240, Exp: 1798761600, Viewer: viewerA()}},
		{"B", fixtureB, uploadTokenRequest{ID: uploadKind0, Up: "add", Lim: 1, Exp: 1798761600, Viewer: b}},
		{"C", fixtureC, uploadTokenRequest{Up: "new", Lim: 1, Exp: 1798761600, Viewer: uploadViewer{UID: uidV}}},
	} {
		tok, err := signUploadToken(tokenTestSecret, uploadKind0, &tc.r)
		require.NoError(t, err, tc.name)
		parts := strings.Split(tok, ".")
		require.Len(t, parts, 3, tc.name)
		head, err := base64.RawURLEncoding.DecodeString(parts[0])
		require.NoError(t, err, tc.name)
		assert.JSONEq(t, `{"alg":"HS256","typ":"JWT"}`, string(head), tc.name)
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err, tc.name)
		assert.JSONEq(t, tc.want, string(payload), tc.name)
	}
}

// What THP reads off a write token (THP/services/web.go:676-689).
func TestUploadTokenParsesAsTHP(t *testing.T) {
	r := uploadTokenRequest{Up: "new", Lim: 10737418240, Exp: time.Now().Add(15 * time.Minute).Unix(), Viewer: viewerA()}
	tok, err := signUploadToken(tokenTestSecret, uploadKind0, &r)
	require.NoError(t, err)
	parsed, err := jwt.Parse(tok, func(*jwt.Token) (any, error) { return []byte(tokenTestSecret), nil })
	require.NoError(t, err)
	claims, ok := parsed.Claims.(jwt.MapClaims)
	require.True(t, ok)
	lim, ok := claims["lim"].(float64)
	require.True(t, ok, "lim is a JSON number")
	assert.Equal(t, math.Trunc(lim), lim)
	assert.Equal(t, 10737418240.0, lim)
	assert.True(t, claims.VerifyExpiresAt(time.Now().Unix(), true))
	assert.Equal(t, uploadKind0, claims["hash"])
	_, ok = claims["up"].(string)
	assert.True(t, ok, "up is a string")
	uid, _ := claims["uid"].(string)
	assert.True(t, uidRe.MatchString(uid))
	assert.NotContains(t, claims, "internal")
}

func TestUploadTokenIssues(t *testing.T) {
	h, _, _, _ := newPrivateWeb(t)
	var exp int64
	body := uploadTokenBody(func(m map[string]any) { exp = m["exp"].(int64) })
	issue := func(body []byte) uploadTokenResponse {
		t.Helper()
		rec := send(t, h, "POST", "/internal/uploads/token", internalToken(t), body)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var res uploadTokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		return res
	}

	res := issue(body)
	assert.True(t, uploads.Owned(res.ID), res.ID)
	got, err := parseToken(res.Token, tokenTestSecret)
	require.NoError(t, err)
	assert.Equal(t, res.ID, got["hash"])
	assert.Equal(t, "new", got["up"])
	assert.Equal(t, 10737418240.0, got["lim"])
	assert.Equal(t, uidV, got["uid"])
	assert.EqualValues(t, exp, got["exp"])
	assert.NotContains(t, got, "internal")
	assert.NotEqual(t, res.ID, issue(body).ID, "every new upload gets its own ID")

	res = issue(uploadTokenBody(func(m map[string]any) { m["up"], m["id"] = "add", uploadKind0 }))
	assert.Equal(t, uploadKind0, res.ID)
	got, err = parseToken(res.Token, tokenTestSecret)
	require.NoError(t, err)
	assert.Equal(t, uploadKind0, got["hash"])
	assert.Equal(t, "add", got["up"])
}

func TestUploadTokenRefusals(t *testing.T) {
	now := time.Now().Unix()
	mut := uploadTokenBody
	for _, tc := range []struct {
		name  string
		body  []byte
		field string
	}{
		{"up x", mut(func(m map[string]any) { m["up"] = "x" }), "up"},
		{"up missing", mut(func(m map[string]any) { delete(m, "up") }), "up"},
		{"null body", []byte("null"), "up"},
		{"new with id", mut(func(m map[string]any) { m["id"] = uploadKind0 }), "id"},
		{"add without id", mut(func(m map[string]any) { m["up"] = "add" }), "id"},
		{"add kind 1", mut(func(m map[string]any) { m["up"], m["id"] = "add", uploadKind1 }), "id"},
		{"add upper case", mut(func(m map[string]any) { m["up"], m["id"] = "add", strings.ToUpper(uploadKind0) }), "id"},
		{"lim zero", mut(func(m map[string]any) { m["lim"] = 0 }), "lim"},
		{"lim negative", mut(func(m map[string]any) { m["lim"] = -1 }), "lim"},
		{"exp past", mut(func(m map[string]any) { m["exp"] = now - 1 }), "exp"},
		{"exp 17 min", mut(func(m map[string]any) { m["exp"] = now + 17*60 }), "exp"},
		{"no viewer", mut(func(m map[string]any) { delete(m, "viewer") }), "viewer.uid"},
		{"uid upper case", mut(func(m map[string]any) { viewerOf(m)["uid"] = strings.ToUpper(uidV) }), "viewer.uid"},
		{"add, uid short", mut(func(m map[string]any) {
			m["up"], m["id"] = "add", uploadKind0
			viewerOf(m)["uid"] = uidV[:39]
		}), "viewer.uid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, _ := newPrivateWeb(t)
			rec := send(t, h, "POST", "/internal/uploads/token", internalToken(t), tc.body)
			require.Equal(t, 400, rec.Code, rec.Body.String())
			assert.Equal(t, ErrorResponse{Error: "upload token: " + tc.field}, errorBody(t, rec))
		})
	}
}

// Review Focus 2: a minute over web-ui's 15 is the pods' clock skew.
func TestUploadTokenExpBounds(t *testing.T) {
	now := time.Unix(1798761600, 0)
	for _, tc := range []struct {
		exp int64
		ok  bool
	}{
		{now.Unix() + 1, true},
		{now.Unix() + 960, true},
		{now.Unix(), false},
		{now.Unix() + 961, false},
	} {
		r := uploadTokenRequest{ID: uploadKind0, Up: "add", Lim: 1, Exp: tc.exp, Viewer: viewerA()}
		err := r.check(now)
		if tc.ok {
			assert.NoError(t, err, "exp now+%d", tc.exp-now.Unix())
		} else {
			assert.EqualError(t, err, "upload token: exp", "exp now+%d", tc.exp-now.Unix())
		}
	}
}

// uploadTokenBodyOf is the valid body padded in viewer.agent to n bytes.
func uploadTokenBodyOf(t *testing.T, n int) []byte {
	t.Helper()
	exp := time.Now().Add(15 * time.Minute).Unix()
	pad := func(agent string) []byte {
		return uploadTokenBody(func(m map[string]any) {
			m["exp"] = exp
			viewerOf(m)["agent"] = agent
		})
	}
	b := pad("agent/1.0" + strings.Repeat("a", n-len(pad("agent/1.0"))))
	require.Len(t, b, n)
	return b
}

func TestUploadTokenBodyErrors(t *testing.T) {
	mut := uploadTokenBody
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"viewer.x", mut(func(m map[string]any) { viewerOf(m)["x"] = 1 })},
		{"x", mut(func(m map[string]any) { m["x"] = 1 })},
		{"lim 1.5", []byte(`{"lim":1.5}`)},
		{"lim string", mut(func(m map[string]any) { m["lim"] = "1" })},
		{"not json", []byte("not json")},
		{"empty", nil},
		{"array", []byte("[]")},
		{"over 64 KiB", uploadTokenBodyOf(t, 64<<10+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, _ := newPrivateWeb(t)
			rec := send(t, h, "POST", "/internal/uploads/token", internalToken(t), tc.body)
			require.Equal(t, 400, rec.Code, rec.Body.String())
			assert.JSONEq(t, `{"error":"upload token: body"}`, rec.Body.String())
		})
	}
	t.Run("64 KiB", func(t *testing.T) {
		h, _, _, _ := newPrivateWeb(t)
		rec := send(t, h, "POST", "/internal/uploads/token", internalToken(t), uploadTokenBodyOf(t, 64<<10))
		require.Equal(t, 200, rec.Code, rec.Body.String())
	})
}

// Review Focus 3: the gate looks at a key's presence, not its value, and
// without a secret no X-Token counts.
func TestUploadEndpointsNeedInternal(t *testing.T) {
	internal := jwt.MapClaims{"internal": true}
	with := func(k string, v any) string { return signed(t, jwt.MapClaims{"internal": true, k: v}) }
	for _, route := range uploadRoutes {
		for _, tc := range []struct {
			name     string
			token    string // X-Token
			query    string // ?token=
			noSecret bool
		}{
			{"no token", "", "", false},
			{"user", signed(t, jwt.MapClaims{"uid": uidA}), "", false},
			{"internal false", signed(t, jwt.MapClaims{"internal": false}), "", false},
			{"internal in query", "", signed(t, internal), false},
			{"foreign secret", signedWith(t, internal, "other"), "", false},
			{"with hash", with("hash", uploadKind0), "", false},
			{"with up", with("up", "add"), "", false},
			{"with lim", with("lim", 1), "", false},
			{"hash empty", with("hash", ""), "", false},
			{"lim zero", with("lim", 0), "", false},
			// jwt v4 verifies HMAC with an empty key
			{"no secret", signedWith(t, internal, ""), "", true},
		} {
			t.Run(route.method+"/"+tc.name, func(t *testing.T) {
				h, w, f := uploadCallWeb(t, seederAnswer(t, "/", 204))
				if tc.noSecret {
					w.secret = ""
				}
				target := route.path
				if tc.query != "" {
					target += "?token=" + tc.query
				}
				rec := send(t, h, route.method, target, tc.token, uploadTokenBody(nil))
				require.Equal(t, 403, rec.Code, rec.Body.String())
				assert.Equal(t, ErrorResponse{Error: "internal only"}, errorBody(t, rec))
				assert.Equal(t, int32(0), f.hits.Load(), "nothing reaches THP")
			})
		}
		t.Run(route.method+"/internal", func(t *testing.T) {
			h, _, _ := uploadCallWeb(t, seederAnswer(t, "/", 204))
			rec := send(t, h, route.method, route.path, internalToken(t), uploadTokenBody(nil))
			require.Equal(t, route.ok, rec.Code, rec.Body.String())
		})
	}
	// The gate comes before :id: no X-Token is a 403 whatever the ID.
	for _, m := range uploadCallMethods {
		t.Run(m.method+"/bad id, no token", func(t *testing.T) {
			h, _, f := uploadCallWeb(t, seederAnswer(t, "/", 204))
			rec := send(t, h, m.method, "/internal/uploads/"+uploadKind1, "", nil)
			require.Equal(t, 403, rec.Code, rec.Body.String())
			assert.Equal(t, ErrorResponse{Error: "internal only"}, errorBody(t, rec))
			assert.Equal(t, int32(0), f.hits.Load())
		})
	}
}

func TestUploadCallRequest(t *testing.T) {
	for _, prefix := range []string{"/", "/torrent-http-proxy/"} {
		for _, m := range uploadCallMethods {
			t.Run(m.method+prefix, func(t *testing.T) {
				f := newFakeTHP(t, func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, m.method, r.Method)
					seederAnswer(t, prefix, 204)(w, r)
				})
				before := time.Now().Unix()
				code, err := f.manifest(prefix).Call(context.Background(), m.method, uploadKind0)
				after := time.Now().Unix()
				require.NoError(t, err)
				assert.Equal(t, 204, code)
				assert.Equal(t, int32(1), f.hits.Load())
				_, q := f.last()
				c, err := parseToken(q.Get("token"), tokenTestSecret)
				require.NoError(t, err)
				exp, _ := c["exp"].(float64)
				assert.True(t, before+60 <= int64(exp) && int64(exp) <= after+60, "exp %v, now %v..%v", exp, before, after)
			})
		}
	}
	for _, m := range uploadCallMethods {
		t.Run(m.method+"/no api key", func(t *testing.T) {
			f := newFakeTHP(t, thpAnswer(204, ""))
			mf := f.manifest("/")
			mf.apiKey = ""
			code, err := mf.Call(context.Background(), m.method, uploadKind0)
			require.NoError(t, err)
			assert.Equal(t, 204, code)
			_, q := f.last()
			assert.NotContains(t, q, "api-key")
		})
	}
}

// Only 204 and 410 pass through. Any other answer is a 502 by type (Review
// Focus 1: never a 404, which web-ui reads as "rest-api has no route"), a
// call that fails or runs out of time is a 503.
func TestUploadCallAnswers(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(200 * time.Millisecond):
			thpAnswer(200, "")(w, r)
		case <-r.Context().Done():
		}
	}
	outcomes := []string{outcomeOK, outcomeNotFound, outcomeForbidden, outcomeTimeout, outcomeCanceled, outcomeError}
	for _, c := range []struct {
		name   string
		seeder int              // seederAnswer's status, when h is nil
		h      http.HandlerFunc // THP
		prep   func(w *Web, f *fakeTHP)
		code   int
		body   string // the error; "" = no body
		// outcome is the call's label in the upstream metrics; "" = no call
		outcome string
	}{
		{"204", 204, nil, nil, 204, "", outcomeOK},
		{"410", 410, nil, nil, 410, "", outcomeNotFound},
		{"403", 403, nil, nil, 502, "seeder status 403", outcomeForbidden},
		{"404", 0, thpAnswer(404, "not found"), nil, 502, "seeder status 404", outcomeNotFound},
		{"405", 0, thpAnswer(405, ""), nil, 502, "seeder status 405", outcomeError},
		{"500", 0, thpAnswer(500, ""), nil, 502, "seeder status 500", outcomeError},
		{"507", 0, thpAnswer(507, ""), nil, 502, "seeder status 507", outcomeError},
		{"slow", 0, slow, func(w *Web, _ *fakeTHP) { w.rm.uploads.callTimeout = 50 * time.Millisecond }, 503, "upload proxy unavailable", outcomeTimeout},
		{"closed", 204, nil, func(_ *Web, f *fakeTHP) { f.Close() }, 503, "upload proxy unavailable", outcomeError},
		{"no target", 204, nil, func(w *Web, _ *fakeTHP) { w.rm.uploads = nil }, 503, "uploads are off: no proxy target", ""},
	} {
		for _, m := range uploadCallMethods {
			t.Run(c.name+"/"+m.method, func(t *testing.T) {
				th := c.h
				if th == nil {
					th = seederAnswer(t, "/", c.seeder)
				}
				h, w, f := uploadCallWeb(t, th)
				if c.prep != nil {
					c.prep(w, f)
				}
				counts := func() map[string]float64 {
					out := map[string]float64{}
					for _, o := range outcomes {
						out[o] = counter(t, upstreamRequestsTotal.WithLabelValues(upstreamTorrentHTTPProxy, m.metric, o))
					}
					return out
				}
				want := counts()
				if c.outcome != "" {
					want[c.outcome]++
				}

				rec := send(t, h, m.method, "/internal/uploads/"+uploadKind0, internalToken(t), nil)
				require.Equal(t, c.code, rec.Code, rec.Body.String())
				if c.body == "" {
					assert.Equal(t, 0, rec.Body.Len(), rec.Body.String())
				} else {
					assert.Equal(t, ErrorResponse{Error: c.body}, errorBody(t, rec))
				}
				assert.Equal(t, want, counts())
				if c.outcome == "" {
					assert.Equal(t, int32(0), f.hits.Load())
				}
			})
		}
	}
}

// Review Focus 4: only a kind-0 upload ID goes to THP.
func TestUploadCallBadID(t *testing.T) {
	for _, id := range []string{uploadKind1, strings.ToUpper(uploadKind0), uploadKind0[:39], uploadKind0 + "0",
		"token", "..%2F" + uploadKind0} {
		for _, m := range uploadCallMethods {
			t.Run(m.method+"/"+id, func(t *testing.T) {
				h, _, f := uploadCallWeb(t, thpAnswer(204, ""))
				rec := send(t, h, m.method, "/internal/uploads/"+id, internalToken(t), nil)
				require.Equal(t, 400, rec.Code, rec.Body.String())
				assert.Equal(t, ErrorResponse{Error: "upload: bad id"}, errorBody(t, rec))
				assert.Equal(t, int32(0), f.hits.Load())
			})
		}
	}
}

// The call's URL carries the service token, which seals and deletes the whole
// upload, and the API key; neither reaches the response or the log, a
// cancellation's 499 line included.
func TestUploadCallErrorsHideToken(t *testing.T) {
	for _, c := range []struct {
		name string
		prep func(f *fakeTHP)
		gone bool // the request's context is canceled before it is served
		code int
	}{
		{"403 of the seeder", func(*fakeTHP) {}, false, 502},
		{"closed", func(f *fakeTHP) { f.Close() }, false, 503},
		{"client gone", func(*fakeTHP) {}, true, statusClientClosedRequest},
	} {
		for _, m := range uploadCallMethods {
			t.Run(c.name+"/"+m.method, func(t *testing.T) {
				hook := test.NewGlobal()
				defer hook.Reset()
				h, _, f := uploadCallWeb(t, seederAnswer(t, "/", 403))
				c.prep(f)
				req := httptest.NewRequest(m.method, "/internal/uploads/"+uploadKind0, nil)
				req.Header.Set("X-Token", internalToken(t))
				if c.gone {
					ctx, cancel := context.WithCancel(req.Context())
					cancel()
					req = req.WithContext(ctx)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				require.Equal(t, c.code, rec.Code, rec.Body.String())

				require.NotEmpty(t, hook.AllEntries(), "the failure is logged")
				texts := []string{rec.Body.String()}
				for _, e := range hook.AllEntries() {
					texts = append(texts, e.Message)
					for k, v := range e.Data {
						texts = append(texts, k+"="+fmt.Sprint(v))
					}
				}
				for _, s := range texts {
					assert.NotContains(t, s, "token=")
					assert.NotContains(t, s, uploadAPIKey)
				}
				if c.gone {
					for _, e := range hook.AllEntries() {
						assert.GreaterOrEqual(t, e.Level, logrus.InfoLevel, "a client that left is not a warning or an error: %s", e.Message)
					}
					assert.Equal(t, "client closed request", hook.LastEntry().Message)
				}
			})
		}
	}
}

// Review Focus 5: no viewer value reaches a log line or an error body, and a
// token issued is not logged at all.
func TestUploadTokenLogsNoViewer(t *testing.T) {
	h, _, _, _ := newPrivateWeb(t)
	hook := test.NewGlobal()
	defer hook.Reset()
	secrets := []string{uidV, strings.ToUpper(uidV), "session", "192.0.2.10", "agent/1.0", "example.org"}

	for _, body := range [][]byte{
		uploadTokenBody(nil),
		uploadTokenBody(func(m map[string]any) { m["up"], m["id"] = "add", uploadKind0 }),
	} {
		rec := send(t, h, "POST", "/internal/uploads/token", internalToken(t), body)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var res uploadTokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		secrets = append(secrets, res.Token)
	}
	assert.Empty(t, hook.AllEntries(), "a token issued is not logged")

	var bodies []string
	for _, body := range [][]byte{
		uploadTokenBody(func(m map[string]any) { viewerOf(m)["uid"] = strings.ToUpper(uidV) }),
		[]byte(`{"up":"new","viewer":{"uid":"` + uidV + `","x":"session"}}`),
	} {
		rec := send(t, h, "POST", "/internal/uploads/token", internalToken(t), body)
		require.Equal(t, 400, rec.Code, rec.Body.String())
		bodies = append(bodies, rec.Body.String())
	}
	require.NotEmpty(t, hook.AllEntries())
	for _, e := range hook.AllEntries() {
		lines := []string{e.Message}
		for k, v := range e.Data {
			lines = append(lines, fmt.Sprintf("%s=%v", k, v))
		}
		bodies = append(bodies, lines...)
	}
	for _, s := range bodies {
		for _, v := range secrets {
			assert.NotContains(t, s, v)
		}
	}
}
