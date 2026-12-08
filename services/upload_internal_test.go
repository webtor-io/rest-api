package services

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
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
				h, w, _, _ := newPrivateWeb(t)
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
			})
		}
		t.Run(route.method+"/internal", func(t *testing.T) {
			h, _, _, _ := newPrivateWeb(t)
			rec := send(t, h, route.method, route.path, internalToken(t), uploadTokenBody(nil))
			require.Equal(t, route.ok, rec.Code, rec.Body.String())
		})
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
