package services

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/webtor-io/lazymap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const spreadDomain = "export.example"

var spreadPool = []string{"node-a", "node-b", "node-c", "node-d"}

type spreadLabels int

const (
	labelsNone       spreadLabels = iota // no node labelled
	labelsAllButHome                     // every pool node but id's home
	labelsOutside                        // only node-x, outside the pool
	labelsDrained                        // as labelsAllButHome, those nodes roles-allowed=drain
)

// spreadNodes: four nodes in pool worker and node-x, labelled, outside it.
// The labelled pool nodes are all but id's home, so a download that spreads
// never lands on home and one that does not always does.
func spreadNodes(id string, l spreadLabels) []NodeStat {
	home := rendezvousOrder(id, spreadPool)[0]
	nodes := []NodeStat{{Name: "node-x", Subdomain: "x", Pools: []string{"core"}, VaultSpread: l != labelsNone}}
	for _, n := range spreadPool {
		st := NodeStat{Name: n, Subdomain: n[len("node-"):], Pools: []string{"worker"}}
		if n != home && (l == labelsAllButHome || l == labelsDrained) {
			st.VaultSpread = true
			if l == labelsDrained {
				st.RolesAllowed = []string{"drain"}
			}
		}
		nodes = append(nodes, st)
	}
	return nodes
}

// spreadBuilder is a URLBuilder under subdomains (pool worker) over nodes,
// with VaultCopies on vault (nil: no VAULT_URL) and VAULT_TORRENTS as
// torrents; the ?done probe goes to a THP stub that answers 404.
func spreadBuilder(t *testing.T, nodes []NodeStat, vault *httptest.Server, torrents bool) *URLBuilder {
	t.Helper()
	discardLog(t)
	thp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(thp.Close)
	tu, err := url.Parse(thp.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(tu.Port())
	require.NoError(t, err)
	cm := newTestCacheMap(thp.Client(), time.Second)
	cm.useInternalTorrentHTTPProxy = true
	cm.torrentHTTPProxyHost = tu.Hostname()
	cm.torrentHTTPProxyPort = port
	ns := &NodesStat{LazyMap: lazymap.New[[]NodeStat](&lazymap.Config{Expire: time.Hour})}
	_, _ = ns.LazyMap.Get("", func() ([]NodeStat, error) { return nodes, nil })
	ub := &URLBuilder{
		sd:                NewSubdomains(ns),
		cm:                cm,
		domain:            "https://" + spreadDomain,
		apiSecret:         tokenTestSecret,
		useSubdomains:     true,
		subdomainsK8SPool: "worker",
		pathPrefix:        "/",
	}
	if vault != nil {
		ub.vc = newVaultCopies(vault.URL, vault.Client())
		ub.vc.torrents = torrents
	}
	return ub
}

func spreadBuild(t *testing.T, ub *URLBuilder, id string, item *ListItem, et ExportType, role, session string) *MyURL {
	t.Helper()
	tok := signed(t, jwt.MapClaims{"role": role, "sessionID": session})
	u, err := ub.Build(&Resource{ID: id, Name: item.Name}, item, hdr(tok), et)
	require.NoError(t, err)
	require.NotNil(t, u)
	return u
}

func spreadHost(n string) string { return n[len("node-"):] + "." + spreadDomain }

var spreadDir = &ListItem{Name: "dir", PathStr: "/dir", Path: []string{"dir"}, Type: ListTypeDirectory}

// A download (a file or ~arch) of a torrent Vault holds whole goes to a
// vault-spread node picked by session: one session keeps its node, across
// calls and across builders (rest-api replicas); sessions cover every
// labelled pool node and never node-x, outside the pool.
func TestVaultSpreadDownload(t *testing.T) {
	home := rendezvousOrder(torrentID, spreadPool)[0]
	labelled := map[string]bool{}
	for _, n := range spreadPool {
		if n != home {
			labelled[spreadHost(n)] = true
		}
	}
	vault, _ := vaultStub(t, http.StatusOK)
	ub := spreadBuilder(t, spreadNodes(torrentID, labelsAllButHome), vault, true)

	file := spreadBuild(t, ub, torrentID, vaultMP4, ExportTypeDownload, "free", "s1")
	assert.True(t, labelled[file.Host], file.Host)
	assert.Equal(t, "/"+torrentID+"/b.mp4~v/b.mp4", file.Path)

	arch := spreadBuild(t, ub, torrentID, spreadDir, ExportTypeDownload, "free", "s1")
	assert.True(t, labelled[arch.Host], arch.Host)
	assert.Equal(t, "/"+torrentID+"/dir~v~arch/dir.zip", arch.Path)
	assert.Equal(t, file.Host, arch.Host, "one session, one torrent: one node")

	other := spreadBuilder(t, spreadNodes(torrentID, labelsAllButHome), vault, true)
	for i := 0; i < 3; i++ {
		assert.Equal(t, file.Host, spreadBuild(t, ub, torrentID, vaultMP4, ExportTypeDownload, "free", "s1").Host)
		assert.Equal(t, file.Host, spreadBuild(t, other, torrentID, vaultMP4, ExportTypeDownload, "free", "s1").Host)
	}

	seen := map[string]int{}
	for i := 0; i < 60; i++ {
		seen[spreadBuild(t, ub, torrentID, vaultMP4, ExportTypeDownload, "free", "s"+strconv.Itoa(i)).Host]++
	}
	assert.Len(t, seen, len(labelled), "%v", seen)
	for h := range seen {
		assert.True(t, labelled[h], "%s is not a labelled pool node", h)
	}
}

// Everything else is the URL built without any label, byte for byte, on id's
// home; where noVault, Vault is not asked either (no labels, no VAULT_TORRENTS:
// deploying the code changes nothing).
func TestVaultSpreadExclusions(t *testing.T) {
	whole := func(t *testing.T) *httptest.Server { s, _ := vaultStub(t, http.StatusOK); return s }
	for _, c := range []struct {
		name     string
		id       string
		item     *ListItem
		et       ExportType
		vault    func(t *testing.T) *httptest.Server
		torrents bool
		role     string
		session  string
		labels   spreadLabels
		noVault  bool
	}{
		{"partial", torrentID, vaultMP4, ExportTypeDownload, func(t *testing.T) *httptest.Server {
			s, _ := vaultPartialStub(t, http.StatusNotFound, map[string]int{"/webseed/" + torrentID + "/b.mp4": http.StatusOK})
			return s
		}, true, "free", "s1", labelsAllButHome, false},
		{"partial archive", torrentID, spreadDir, ExportTypeDownload, func(t *testing.T) *httptest.Server {
			s, _ := vaultPartialStub(t, http.StatusNotFound, nil)
			return s
		}, true, "free", "s1", labelsAllButHome, false},
		{"none", torrentID, vaultMP4, ExportTypeDownload, func(t *testing.T) *httptest.Server { s, _ := vaultStub(t, http.StatusNotFound); return s }, true, "free", "s1", labelsAllButHome, false},
		{"vault error", torrentID, vaultMP4, ExportTypeDownload, func(t *testing.T) *httptest.Server { s, _ := vaultStub(t, http.StatusInternalServerError); return s }, true, "free", "s1", labelsAllButHome, false},
		{"P3 off", torrentID, vaultMP4, ExportTypeDownload, whole, false, "free", "s1", labelsAllButHome, true},
		{"P3 off archive", torrentID, spreadDir, ExportTypeDownload, whole, false, "free", "s1", labelsAllButHome, true},
		{"no VAULT_URL", torrentID, vaultMP4, ExportTypeDownload, nil, true, "free", "s1", labelsAllButHome, true},
		{"stream", torrentID, vaultMP4, ExportTypeStream, whole, true, "free", "s1", labelsAllButHome, false},
		{"stream hls", torrentID, vaultMKV, ExportTypeStream, whole, true, "free", "s1", labelsAllButHome, false},
		{"subtitle stream", torrentID, vaultSRT, ExportTypeStream, whole, true, "free", "s1", labelsAllButHome, false},
		{"subtitles", torrentID, vaultMP4, ExportTypeSubtitles, whole, true, "free", "s1", labelsAllButHome, false},
		{"media probe", torrentID, vaultMKV, ExportTypeMediaProbe, whole, true, "free", "s1", labelsAllButHome, false},
		{"torrent stat", torrentID, vaultMP4, ExportTypeTorrentStat, whole, true, "free", "s1", labelsAllButHome, true},
		{"upload", vaultTestUploadID, vaultMP4, ExportTypeDownload, whole, true, "free", "s1", labelsAllButHome, true},
		{"link", linkTestID, vaultMP4, ExportTypeDownload, whole, true, "free", "s1", labelsAllButHome, false},
		{"role vault", torrentID, spreadDir, ExportTypeDownload, whole, true, roleVault, "s1", labelsAllButHome, true},
		// The archive asks Vault itself now (~v~arch, Whole): the spread's
		// own order is seen in the host only.
		{"empty session", torrentID, spreadDir, ExportTypeDownload, whole, true, "free", "", labelsAllButHome, false},
		{"no labelled node", torrentID, spreadDir, ExportTypeDownload, whole, true, "free", "s1", labelsNone, false},
		{"labelled only outside the pool", torrentID, spreadDir, ExportTypeDownload, whole, true, "free", "s1", labelsOutside, false},
		{"labelled nodes drained", torrentID, spreadDir, ExportTypeDownload, whole, true, "free", "s1", labelsDrained, false},
		{"labelled nodes drained, no role", torrentID, spreadDir, ExportTypeDownload, whole, true, "", "s1", labelsDrained, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var vault *httptest.Server
			var calls atomic.Int32
			if c.vault != nil {
				vault = c.vault(t)
				inner := vault.Config.Handler
				vault.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					inner.ServeHTTP(w, r)
				})
			}
			nodes := spreadNodes(c.id, c.labels)
			got := spreadBuild(t, spreadBuilder(t, nodes, vault, c.torrents), c.id, c.item, c.et, c.role, c.session)
			if c.noVault {
				assert.Zero(t, calls.Load(), "Vault asked")
			}
			for i := range nodes {
				nodes[i].VaultSpread = false
			}
			plain := spreadBuild(t, spreadBuilder(t, nodes, vault, c.torrents), c.id, c.item, c.et, c.role, c.session)
			assert.Equal(t, spreadHost(rendezvousOrder(c.id, spreadPool)[0]), got.Host)
			assert.Equal(t, plain.String(), got.String())
		})
	}
}

// restapi_export_host_total counts downloads only: home or vault_spread.
func TestVaultSpreadHostMetric(t *testing.T) {
	vault, _ := vaultStub(t, http.StatusOK)
	ub := spreadBuilder(t, spreadNodes(torrentID, labelsAllButHome), vault, true)
	homeC, spreadC := exportHostTotal.WithLabelValues(exportHostHome), exportHostTotal.WithLabelValues(exportHostVaultSpread)
	h0, s0 := counter(t, homeC), counter(t, spreadC)
	spreadBuild(t, ub, torrentID, vaultMP4, ExportTypeDownload, "free", "s1")
	spreadBuild(t, ub, torrentID, spreadDir, ExportTypeDownload, "free", "")
	spreadBuild(t, ub, torrentID, vaultMP4, ExportTypeStream, "free", "s1")
	assert.Equal(t, 1.0, counter(t, spreadC)-s0)
	assert.Equal(t, 1.0, counter(t, homeC)-h0)
}

// The switch is the node label <prefix>vault-spread=true, read with the rest
// of the node's labels; any other value, or none, is off.
func TestNodesStatVaultSpreadLabel(t *testing.T) {
	node := func(name, v string) corev1.Node {
		n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"webtor.io/subdomain": name}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
		if v != "" {
			n.Labels["webtor.io/vault-spread"] = v
		}
		return n
	}
	list := corev1.NodeList{TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"},
		Items: []corev1.Node{node("node-a", "true"), node("node-b", "false"), node("node-c", ""), node("node-d", "True")}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	}))
	t.Cleanup(api.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: api.URL})
	require.NoError(t, err)
	kcl := &K8SClient{}
	kcl.once.Do(func() { kcl.cl = cs })
	ns := &NodesStat{LazyMap: lazymap.New[[]NodeStat](&lazymap.Config{Expire: time.Hour}), kcl: kcl, labelPrefix: "webtor.io/"}
	stats, err := ns.Get()
	require.NoError(t, err)
	got := map[string]bool{}
	for _, s := range stats {
		got[s.Name] = s.VaultSpread
	}
	assert.Equal(t, map[string]bool{"node-a": true, "node-b": false, "node-c": false, "node-d": false}, got)
}
