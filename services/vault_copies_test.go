package services

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

const (
	vaultLineOn     = "vault copies: on, ~v for links with a stored copy; torrents off, VAULT_TORRENTS is not set"
	vaultLineOnTor  = "vault copies: on, ~v for links and torrents with a stored copy"
	vaultLineOff    = "vault copies: off, VAULT_URL is not set"
	vaultCheckFails = "vault copies: copy check failed, the export goes without ~v"
	vaultTildeSkips = "vault copies: the file path has ~, the export goes without ~v"
)

// vaultCopiesFromEnv runs NewVaultCopies (http.DefaultClient) with, of the
// Vault variables, only env set: VAULT_URL, VAULT_TORRENTS, VAULT_SERVICE_HOST,
// VAULT_SERVICE_PORT and VAULT_PORT are unset first (a developer shell may
// carry VAULT_URL or VAULT_TORRENTS). lines are the logged messages starting
// "vault copies:".
func vaultCopiesFromEnv(t *testing.T, env map[string]string) (vc *VaultCopies, lines []string, err error) {
	t.Helper()
	for _, k := range []string{"VAULT_URL", "VAULT_TORRENTS", "VAULT_SERVICE_HOST", "VAULT_SERVICE_PORT", "VAULT_PORT"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	discardLog(t)
	hook := test.NewGlobal()
	app := cli.NewApp()
	app.Flags = RegisterVaultCopiesFlags(nil)
	app.Action = func(ctx *cli.Context) error {
		vc, err = NewVaultCopies(ctx, http.DefaultClient)
		return nil
	}
	require.NoError(t, app.Run([]string{"rest-api"}))
	for _, e := range hook.AllEntries() {
		if strings.HasPrefix(e.Message, "vault copies:") {
			lines = append(lines, e.Message)
		}
	}
	return vc, lines, err
}

// vaultStub answers every request with code (301: Location "/", and "/"
// answers 200) and records method and path of each.
func vaultStub(t *testing.T, code int) (srv *httptest.Server, calls func() []string) {
	var mu sync.Mutex
	var got []string
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case code == http.StatusMovedPermanently && r.URL.Path == "/":
			w.WriteHeader(http.StatusOK)
		case code == http.StatusMovedPermanently:
			w.Header().Set("Location", "/")
			w.WriteHeader(code)
		default:
			w.WriteHeader(code)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// vaultCheckWarns counts the copy-check warnings hook got and fails t if any
// entry's message, fields or error carries the request path.
func vaultCheckWarns(t *testing.T, hook *test.Hook) int {
	t.Helper()
	n := 0
	for _, e := range hook.AllEntries() {
		assert.NotContains(t, e.Message+" "+fmt.Sprint(e.Data), "/webseed")
		if e.Level == log.WarnLevel && e.Message == vaultCheckFails {
			n++
		}
	}
	return n
}

func TestVaultCopiesStartup(t *testing.T) {
	for _, c := range []struct {
		name     string
		env      map[string]string
		base     string // "": vc is nil
		torrents bool
	}{
		{"unset", nil, "", false},
		{"service links only", map[string]string{"VAULT_SERVICE_HOST": "10.0.0.5", "VAULT_SERVICE_PORT": "80", "VAULT_PORT": "tcp://10.0.0.5:80"}, "", false},
		{"torrents without url", map[string]string{"VAULT_TORRENTS": "true"}, "", false}, // RF 2
		{"on", map[string]string{"VAULT_URL": "http://vault"}, "http://vault", false},
		{"torrents on", map[string]string{"VAULT_URL": "http://vault", "VAULT_TORRENTS": "true"}, "http://vault", true},
		{"torrents false", map[string]string{"VAULT_URL": "http://vault", "VAULT_TORRENTS": "false"}, "http://vault", false},
		{"trailing slash", map[string]string{"VAULT_URL": "http://vault/"}, "http://vault", false},
		{"https with port", map[string]string{"VAULT_URL": "https://vault.example.lan:8443"}, "https://vault.example.lan:8443", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			vc, lines, err := vaultCopiesFromEnv(t, c.env)
			require.NoError(t, err)
			if c.base == "" {
				assert.Nil(t, vc)
				assert.Equal(t, []string{vaultLineOff}, lines)
				return
			}
			require.NotNil(t, vc)
			assert.Equal(t, c.base, vc.base)
			assert.Equal(t, c.torrents, vc.torrents)
			want := vaultLineOn
			if c.torrents {
				want = vaultLineOnTor
			}
			assert.Equal(t, []string{want}, lines)
		})
	}
	for _, c := range []struct{ name, value string }{
		{"bad no scheme", "vault"},
		{"bad tcp", "tcp://10.0.0.5:80"},
		{"bad ftp", "ftp://vault"},
		{"bad no host", "http://"},
		{"bad port only", "http://:80"},
		{"bad path", "http://vault/api"},
		{"bad query", "http://vault?x=1"},
		{"bad empty query", "http://vault?"},
		{"bad fragment", "http://vault#f"},
		{"bad empty fragment", "http://vault#"},
		{"bad slash empty fragment", "http://vault/#"},
		{"bad userinfo", "http://u:p@vault"},
	} {
		t.Run(c.name, func(t *testing.T) {
			vc, lines, err := vaultCopiesFromEnv(t, map[string]string{"VAULT_URL": c.value})
			assert.Nil(t, vc)
			assert.Empty(t, lines)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "VAULT_URL")
			assert.NotContains(t, err.Error(), "u:p")
		})
	}
}

// A root without X-Vault-Partial is the whole answer: "not stored" (the 404 of
// almost every torrent) asks Vault once, never for the file.
func TestVaultCopiesStored(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		want    bool
		outcome string
		warn    bool
	}{
		{"stored", http.StatusOK, true, outcomeOK, false},
		{"not stored", http.StatusNotFound, false, outcomeNotFound, false},
		{"vault fails", http.StatusInternalServerError, false, outcomeError, true},
		{"redirect", http.StatusMovedPermanently, false, outcomeError, true}, // RF 4
	} {
		t.Run(c.name, func(t *testing.T) {
			discardLog(t)
			hook := test.NewGlobal()
			srv, calls := vaultStub(t, c.code)
			counter := upstreamRequestsTotal.WithLabelValues(upstreamVault, copyCheckMethod, c.outcome)
			before := testutil.ToFloat64(counter)
			vc := newVaultCopies(srv.URL, srv.Client())
			assert.Equal(t, c.want, vc.Stored(linkTestID, "/b.mp4"))
			assert.Equal(t, c.want, vc.Stored(linkTestID, "/b.mp4"))
			assert.Equal(t, []string{"HEAD /webseed/" + linkTestID + "/"}, calls())
			assert.EqualValues(t, 1, testutil.ToFloat64(counter)-before)
			warns := 0
			if c.warn {
				warns = 1
			}
			assert.Equal(t, warns, vaultCheckWarns(t, hook))
		})
	}
}

// RF 3: a trailing slash in VAULT_URL does not make the path //webseed.
func TestVaultCopiesTrailingSlash(t *testing.T) {
	srv, calls := vaultStub(t, http.StatusOK)
	vc, _, err := vaultCopiesFromEnv(t, map[string]string{"VAULT_URL": srv.URL + "/"})
	require.NoError(t, err)
	require.NotNil(t, vc)
	assert.True(t, vc.Stored(linkTestID, "/b.mp4"))
	assert.Equal(t, []string{"HEAD /webseed/" + linkTestID + "/"}, calls())
}

// A Vault that does not answer costs the export at most the check's 1 s.
func TestVaultCopiesSilentVault(t *testing.T) {
	discardLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	counter := upstreamRequestsTotal.WithLabelValues(upstreamVault, copyCheckMethod, outcomeTimeout)
	before := testutil.ToFloat64(counter)
	vc := newVaultCopies(srv.URL, srv.Client())
	start := time.Now()
	assert.False(t, vc.Stored(linkTestID, "/b.mp4"))
	assert.Less(t, time.Since(start), 1100*time.Millisecond)
	assert.EqualValues(t, 1, testutil.ToFloat64(counter)-before)
}

// A failed check is remembered for 5 s, not 30: Vault is asked again after it.
func TestVaultCopiesErrorExpires(t *testing.T) {
	discardLog(t)
	srv, calls := vaultStub(t, http.StatusInternalServerError)
	vc := newVaultCopies(srv.URL, srv.Client())
	assert.False(t, vc.Stored(linkTestID, "/b.mp4"))
	assert.False(t, vc.Stored(linkTestID, "/b.mp4"))
	assert.Len(t, calls(), 1)
	time.Sleep(vaultCopiesErrorTTL + 200*time.Millisecond)
	assert.False(t, vc.Stored(linkTestID, "/b.mp4"))
	assert.Len(t, calls(), 2)
}

// vaultTorrentTestID is a made-up infohash.
const vaultTorrentTestID = "0123456789abcdef0123456789abcdef01234567"

// Owner 18.12 (P3 K1): only a torrent's "not held" is kept for the negative
// term; whole, partial (and its file) and a link's "not held" for the term,
// a failure for the error term. Terms shortened: err 50 ms, ttl 400 ms, neg
// 1.6 s. calls are Vault's requests seen by each checkpoint, where Stored
// runs again: 0, 200 ms (err over), 600 ms (ttl over), 1.8 s (neg over). A
// hot id asked at every checkpoint still expires at neg: Stored must not
// re-arm absent's timer.
func TestVaultCopiesTerms(t *testing.T) {
	discardLog(t)
	checkpoints := []time.Duration{0, 200 * time.Millisecond, 600 * time.Millisecond, 1800 * time.Millisecond}
	for _, c := range []struct {
		name    string
		id      string
		code    int
		partial bool // the root says X-Vault-Partial: 1, the file 200
		want    bool
		calls   []int
	}{
		{"torrent not held", vaultTorrentTestID, http.StatusNotFound, false, false, []int{1, 1, 1, 2}},
		{"link not held", linkTestID, http.StatusNotFound, false, false, []int{1, 1, 2, 3}},
		{"torrent whole", vaultTorrentTestID, http.StatusOK, false, true, []int{1, 1, 2, 3}},
		{"torrent partial", vaultTorrentTestID, http.StatusNotFound, true, true, []int{2, 2, 4, 6}},
		{"torrent check fails", vaultTorrentTestID, http.StatusInternalServerError, false, false, []int{1, 2, 3, 4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var srv *httptest.Server
			var calls func() []string
			if c.partial {
				srv, calls = vaultPartialStub(t, c.code, map[string]int{"/webseed/" + c.id + "/b.mkv": http.StatusOK})
			} else {
				srv, calls = vaultStub(t, c.code)
			}
			vc := newVaultCopiesTTL(srv.URL, srv.Client(), 400*time.Millisecond, 1600*time.Millisecond, 50*time.Millisecond)
			start := time.Now()
			for i, at := range checkpoints {
				time.Sleep(time.Until(start.Add(at)))
				assert.Equal(t, c.want, vc.Stored(c.id, "/b.mkv"), "at %s", at)
				assert.Equal(t, c.want, vc.Stored(c.id, "/b.mkv"), "at %s", at)
				assert.Len(t, calls(), c.calls[i], "at %s", at)
			}
		})
	}
}

func TestVaultCopiesDeadVault(t *testing.T) {
	discardLog(t)
	hook := test.NewGlobal()
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	counter := upstreamRequestsTotal.WithLabelValues(upstreamVault, copyCheckMethod, outcomeError)
	before := testutil.ToFloat64(counter)
	assert.False(t, newVaultCopies(base, http.DefaultClient).Stored(linkTestID, "/b.mp4"))
	assert.EqualValues(t, 1, testutil.ToFloat64(counter)-before)
	assert.Equal(t, 1, vaultCheckWarns(t, hook))
}

// vaultPartialStub is Vault holding a resource in part: a root /webseed/<id>/
// answers root with X-Vault-Partial: 1, a file files[its decoded path] (absent:
// 404). calls are "METHOD path", the path decoded, plus "?query" when a query
// reached Vault.
func vaultPartialStub(t *testing.T, root int, files map[string]int) (srv *httptest.Server, calls func() []string) {
	var mu sync.Mutex
	var got []string
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.Path
		if r.URL.RawQuery != "" {
			call += "?" + r.URL.RawQuery
		}
		mu.Lock()
		got = append(got, call)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/") {
			w.Header().Set("X-Vault-Partial", "1")
			w.WriteHeader(root)
			return
		}
		code, ok := files[r.URL.Path]
		if !ok {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// fileCopyChecks sums the file step's upstream counter over its outcomes.
func fileCopyChecks() float64 {
	n := 0.0
	for _, o := range []string{outcomeOK, outcomeNotFound, outcomeError, outcomeTimeout} {
		n += testutil.ToFloat64(upstreamRequestsTotal.WithLabelValues(upstreamVault, fileCopyCheckMethod, o))
	}
	return n
}

// Owner's decision 09.12: the whole resource first, then the file. Only a
// root 404 with X-Vault-Partial asks for the file; each answer is kept, so a
// second Stored asks nothing.
func TestVaultCopiesPartial(t *testing.T) {
	root := "HEAD /webseed/" + linkTestID + "/"
	file := "/webseed/" + linkTestID + "/dir/b.mkv"
	for _, c := range []struct {
		name    string
		root    int
		files   map[string]int
		want    bool
		calls   []string
		outcome string // the file step's; "": not asked
		warns   int
	}{
		{"file stored", http.StatusNotFound, map[string]int{file: http.StatusOK}, true, []string{root, "HEAD " + file}, outcomeOK, 0},
		{"file not stored", http.StatusNotFound, map[string]int{"/webseed/" + linkTestID + "/dir/c.mkv": http.StatusOK}, false, []string{root, "HEAD " + file}, outcomeNotFound, 0},
		{"file check fails", http.StatusNotFound, map[string]int{file: http.StatusInternalServerError}, false, []string{root, "HEAD " + file}, outcomeError, 1},
		{"whole", http.StatusOK, map[string]int{file: http.StatusNotFound}, true, []string{root}, "", 0},
		{"root fails, header ignored", http.StatusInternalServerError, map[string]int{file: http.StatusOK}, false, []string{root}, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			discardLog(t)
			hook := test.NewGlobal()
			srv, calls := vaultPartialStub(t, c.root, c.files)
			before := fileCopyChecks()
			var counter float64
			if c.outcome != "" {
				counter = testutil.ToFloat64(upstreamRequestsTotal.WithLabelValues(upstreamVault, fileCopyCheckMethod, c.outcome))
			}
			vc := newVaultCopies(srv.URL, srv.Client())
			assert.Equal(t, c.want, vc.Stored(linkTestID, "/dir/b.mkv"))
			assert.Equal(t, c.want, vc.Stored(linkTestID, "/dir/b.mkv"))
			assert.Equal(t, c.calls, calls())
			if c.outcome != "" {
				assert.EqualValues(t, 1, fileCopyChecks()-before)
				assert.EqualValues(t, 1, testutil.ToFloat64(upstreamRequestsTotal.WithLabelValues(upstreamVault, fileCopyCheckMethod, c.outcome))-counter)
			} else {
				assert.EqualValues(t, 0, fileCopyChecks()-before)
			}
			assert.Equal(t, c.warns, vaultCheckWarns(t, hook))
		})
	}
}

// The file's answer is kept per (id, path), the root's per id: two files of a
// resource Vault holds in part cost one root and one HEAD each.
func TestVaultCopiesPartialPerFile(t *testing.T) {
	discardLog(t)
	w := "/webseed/" + linkTestID
	srv, calls := vaultPartialStub(t, http.StatusNotFound, map[string]int{w + "/e1.mkv": http.StatusOK})
	vc := newVaultCopies(srv.URL, srv.Client())
	for range 2 {
		assert.True(t, vc.Stored(linkTestID, "/e1.mkv"))
		assert.False(t, vc.Stored(linkTestID, "/e2.mkv"))
	}
	assert.Equal(t, []string{"HEAD " + w + "/", "HEAD " + w + "/e1.mkv", "HEAD " + w + "/e2.mkv"}, calls())
}

// The file is asked by its exact path: a space, "#", "?" and "%" are escaped,
// so Vault reads the name rest-api listed (resource_file.path) and no query.
func TestVaultCopiesFilePathEscaping(t *testing.T) {
	discardLog(t)
	for _, p := range []string{
		"/a b.mkv",
		"/#1.mkv",
		"/what?.mkv",
		"/100%.mkv",
		"/50%25.mkv",
		"/S01 #2?/e 1 #1?%.mkv",
		"/a+b,c;d=e@f:g&h$i.mkv",
	} {
		t.Run(p, func(t *testing.T) {
			w := "/webseed/" + linkTestID + p
			srv, calls := vaultPartialStub(t, http.StatusNotFound, map[string]int{w: http.StatusOK})
			vc := newVaultCopies(srv.URL, srv.Client())
			assert.True(t, vc.Stored(linkTestID, p))
			assert.Equal(t, []string{"HEAD /webseed/" + linkTestID + "/", "HEAD " + w}, calls())
		})
	}
}

// modClassVectors is word for word the table of Vault's modClass test (url-import
// P3, contract §2.5, joint 1): an id rest-api gives ~v and the mod calls "other"
// would answer 404 to the viewer. Change both or neither.
var modClassVectors = []struct{ id, class string }{
	{"a71016d624820123456789abcdef0123456789ab", "link"},
	{"A71016D624820123456789ABCDEF0123456789AB", "other"},
	{"9c5db5752b7c0123456789abcdef0123456789ab", "other"}, // upload, kind 0
	{"9c5db5752b7c1123456789abcdef0123456789ab", "other"}, // upload, kind 1
	{"9c5db5752b7cf123456789abcdef0123456789ab", "other"}, // upload, kind f
	{"08ada5a7a6183aae1e09d831df6748d566095a10", "torrent"},
	{"08ADA5A7A6183AAE1E09D831DF6748D566095A10", "other"},
	{"08ada5a7a6183aae1e09d831df6748d566095a1", "other"}, // 39 characters
	{"v", "other"},
}

// For is the mod's class: links always, torrents only under VAULT_TORRENTS,
// everything the mod calls "other" never.
func TestVaultCopiesFor(t *testing.T) {
	on, off := &VaultCopies{torrents: true}, &VaultCopies{}
	for _, c := range modClassVectors {
		assert.Equal(t, c.class != "other", on.For(c.id), "VAULT_TORRENTS on: %s (%s)", c.id, c.class)
		assert.Equal(t, c.class == "link", off.For(c.id), "VAULT_TORRENTS off: %s (%s)", c.id, c.class)
	}
}

// The production terms are pinned: web-ui's job key window (jobs/scripts
// vaultSettle) is vaultCopiesNegTTL + 5 s, and E3 promises links <= 30 s.
// Changing either here without web-ui is the 14.12 replay again.
func TestVaultCopiesProductionTerms(t *testing.T) {
	assert.Equal(t, time.Hour, vaultCopiesNegTTL, "web-ui jobs/scripts vaultSettle must stay this + 5 s")
	assert.Equal(t, 30*time.Second, vaultCopiesTTL)
	assert.Equal(t, 5*time.Second, vaultCopiesErrorTTL)
}
