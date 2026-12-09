package services

import (
	"crypto/sha1"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const vaultTestUploadID = "9c5db5752b7c" + "0123456789abcdef0123456789ab" // the upload class: uploads.HomeHosted

// vaultExportBuilder is a URLBuilder with domain = a THP stub that answers the
// ?done probe 404 and records each probe's path, apiSecret
// "vault-export-secret" and apiRole role (so getRole reads role from the
// token the builder signs itself). Unless code is 0 it has a VaultCopies on a
// vaultStub(t, code); vaultCalls counts that stub's requests.
func vaultExportBuilder(t *testing.T, code int, role string) (ub *URLBuilder, vaultCalls func() int, probePaths func() []string) {
	t.Helper()
	discardLog(t)
	var mu sync.Mutex
	var probes []string
	thp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		probes = append(probes, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(thp.Close)
	ub = &URLBuilder{
		cm:         newTestCacheMap(thp.Client(), time.Second),
		domain:     thp.URL,
		apiSecret:  "vault-export-secret",
		apiRole:    role,
		pathPrefix: "/",
	}
	vaultCalls = func() int { return 0 }
	if code != 0 {
		vault, calls := vaultStub(t, code)
		ub.vc = newVaultCopies(vault.URL, vault.Client())
		vaultCalls = func() int { return len(calls()) }
	}
	return ub, vaultCalls, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), probes...)
	}
}

var (
	vaultMP4 = &ListItem{Name: "b.mp4", PathStr: "/b.mp4", Path: []string{"b.mp4"}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
	vaultMKV = &ListItem{Name: "b.mkv", PathStr: "/b.mkv", Path: []string{"b.mkv"}, Type: ListTypeFile, Ext: "mkv", MediaFormat: Video}
	vaultSRT = &ListItem{Name: "x.srt", PathStr: "/x.srt", Path: []string{"x.srt"}, Type: ListTypeFile, Ext: "srt", MediaFormat: Subtitle}
	vaultVTT = &ListItem{Name: "x.vtt", PathStr: "/x.vtt", Path: []string{"x.vtt"}, Type: ListTypeFile, Ext: "vtt", MediaFormat: Subtitle}
	vaultMP3 = &ListItem{Name: "a.mp3", PathStr: "/a.mp3", Path: []string{"a.mp3"}, Type: ListTypeFile, Ext: "mp3", MediaFormat: Audio}
)

// ~v/<name> follows the source path only for a link file whose copy Vault
// holds; every other export keeps today's URL and does not ask Vault.
func TestVaultModInExportURL(t *testing.T) {
	L := "/link/" + linkTestID
	vod := fmt.Sprintf("%x", sha1.Sum([]byte(linkTestID)))
	for _, c := range []struct {
		name      string
		id        string
		item      *ListItem
		et        ExportType
		code      int
		role      string
		wantPath  string
		wantCalls int
	}{
		{"download", linkTestID, vaultMP4, ExportTypeDownload, 200, "free", L + "/b.mp4~v/b.mp4", 1},
		{"stream vod", linkTestID, vaultMP4, ExportTypeStream, 200, "free", L + "/b.mp4~v/b.mp4~vod/hls/" + vod + "/index.m3u8", 1},
		{"stream hls", linkTestID, vaultMKV, ExportTypeStream, 200, "free", L + "/b.mkv~v/b.mkv~hls/index.m3u8", 1},
		{"media probe", linkTestID, vaultMKV, ExportTypeMediaProbe, 200, "free", L + "/b.mkv~v/b.mkv~hls/index.json", 1},
		{"subtitles", linkTestID, vaultMP4, ExportTypeSubtitles, 200, "free", L + "/b.mp4~v/b.mp4~vi/subtitles.json", 1},
		{"srt", linkTestID, vaultSRT, ExportTypeStream, 200, "free", L + "/x.srt~v/x.srt~vtt/x.vtt", 1},
		{"vtt", linkTestID, vaultVTT, ExportTypeStream, 200, "free", L + "/x.vtt~v/x.vtt", 1},
		{"audio direct", linkTestID, vaultMP3, ExportTypeStream, 200, "free", L + "/a.mp3~v/a.mp3", 1},
		{"torrent stat", linkTestID, vaultMP4, ExportTypeTorrentStat, 200, "free", L + "/b.mp4", 0},
		{"no copy", linkTestID, vaultMP4, ExportTypeDownload, 404, "free", L + "/b.mp4", 1},
		{"vault fails", linkTestID, vaultMP4, ExportTypeDownload, 500, "free", L + "/b.mp4", 1},
		{"role vault", linkTestID, vaultMP4, ExportTypeDownload, 200, "vault", L + "/b.mp4", 0},
		{"torrent", torrentID, vaultMP4, ExportTypeDownload, 200, "free", "/" + torrentID + "/b.mp4", 0},
		{"upload", vaultTestUploadID, vaultMP4, ExportTypeDownload, 200, "free", "/" + vaultTestUploadID + "/b.mp4", 0},
		{"no VAULT_URL", linkTestID, vaultMP4, ExportTypeDownload, 0, "free", L + "/b.mp4", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ub, vaultCalls, probePaths := vaultExportBuilder(t, c.code, c.role)
			u, err := ub.Build(&Resource{ID: c.id, Name: c.item.Name}, c.item, stubParamGetter{}, c.et)
			require.NoError(t, err)
			require.NotNil(t, u)
			assert.Equal(t, c.wantPath, u.Path)
			assert.Equal(t, c.wantCalls, vaultCalls())
			for _, p := range probePaths() {
				assert.NotContains(t, p, "~v", "the ?done probe and its CacheMap key go without the mod")
			}
			switch c.et {
			case ExportTypeDownload:
				assert.Equal(t, "true", u.Query().Get("download"))
			case ExportTypeTorrentStat:
				assert.Equal(t, "true", u.Query().Get("stats"))
			}
		})
	}
}

// thp's URL parser carries the extra of a "~x:y" segment that is no mod into
// the next mod it knows (torrent-http-proxy services/url_parser.go,
// extractMod), so ~v after such a name answers 400 to every export of the
// file. A link file whose path has "~" is read from the source, as before E3;
// each skip of a stored copy logs one line without the path.
func TestVaultModTildeInPath(t *testing.T) {
	L := "/link/" + linkTestID
	tilde := "Show ~ Part:1 (2020).mp4"
	named := &ListItem{Name: tilde, PathStr: "/" + tilde, Path: []string{tilde}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
	inDir := &ListItem{Name: "b.mp4", PathStr: "/S~1:2/b.mp4", Path: []string{"S~1:2", "b.mp4"}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
	for _, c := range []struct {
		name      string
		id        string
		item      *ListItem
		code      int
		wantPath  string
		wantSkips int
	}{
		{"link, ~ in name, copy", linkTestID, named, 200, L + "/" + tilde, 1},
		{"link, ~ in directory, copy", linkTestID, inDir, 200, L + "/S~1:2/b.mp4", 1},
		{"link, ~ in name, no copy", linkTestID, named, 404, L + "/" + tilde, 0},
		{"link, plain name, copy", linkTestID, vaultMP4, 200, L + "/b.mp4~v/b.mp4", 0},
		{"torrent, ~ in name", torrentID, named, 200, "/" + torrentID + "/" + tilde, 0},
		{"upload, ~ in name", vaultTestUploadID, named, 200, "/" + vaultTestUploadID + "/" + tilde, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ub, _, _ := vaultExportBuilder(t, c.code, "free")
			hook := test.NewGlobal()
			u, err := ub.Build(&Resource{ID: c.id, Name: c.item.Name}, c.item, stubParamGetter{}, ExportTypeDownload)
			require.NoError(t, err)
			require.NotNil(t, u)
			assert.Equal(t, c.wantPath, u.Path)
			skips := 0
			for _, e := range hook.AllEntries() {
				assert.NotContains(t, e.Message+" "+fmt.Sprint(e.Data), "~1", "the line carries no path")
				assert.NotContains(t, e.Message+" "+fmt.Sprint(e.Data), "Part", "the line carries no path")
				if e.Message == vaultTildeSkips {
					skips++
				}
			}
			assert.Equal(t, c.wantSkips, skips)
		})
	}
}

// /export builds a URL for a link directory too (the media probe exporter
// asks for every item); a directory never gets ~v and Vault is not asked.
func TestVaultModLinkDirectory(t *testing.T) {
	ub, vaultCalls, _ := vaultExportBuilder(t, 200, "free")
	ex, err := NewMediaProbeExporter(ub).Export(&Resource{ID: linkTestID, Name: "b.mp4"}, &ListItem{PathStr: "/", Type: ListTypeDirectory}, stubParamGetter{})
	require.NoError(t, err)
	assert.Nil(t, ex)
	assert.Equal(t, 0, vaultCalls())
}

// The name after ~v/ is escaped with the base: "#" does not cut the URL, "?"
// does not start the query early, and the parsed path carries the exact name
// thp hands the mod in X-Path.
func TestVaultModNameEscaping(t *testing.T) {
	ub, _, _ := vaultExportBuilder(t, 200, "free")
	name := "a, b+c #1?%.mp4"
	item := &ListItem{Name: name, PathStr: "/" + name, Path: []string{name}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
	ex, err := NewDownloadExporter(ub).Export(&Resource{ID: linkTestID, Name: name}, item, stubParamGetter{})
	require.NoError(t, err)
	require.NotNil(t, ex)
	u, err := url.Parse(ex.URL)
	require.NoError(t, err)
	assert.Equal(t, "/link/"+linkTestID+"/"+name+"~v/"+name, u.Path)
	assert.Equal(t, "true", u.Query().Get("download"))
	assert.NotEmpty(t, u.Query().Get("token"))
	assert.Equal(t, 1, strings.Count(ex.URL, "?"), ex.URL)
	assert.NotContains(t, ex.URL, "#")
}

// VAULT_URL set, but no token on the request and no EXPORT_API_SECRET (no
// subdomains): the role does not parse, so the link export goes as today —
// no ~v, no error, Vault not asked.
func TestVaultModWithoutToken(t *testing.T) {
	discardLog(t)
	thp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(thp.Close)
	vault, calls := vaultStub(t, 200)
	ub := &URLBuilder{
		cm:         newTestCacheMap(thp.Client(), time.Second),
		domain:     thp.URL,
		pathPrefix: "/",
		vc:         newVaultCopies(vault.URL, vault.Client()),
	}
	u, err := ub.Build(&Resource{ID: linkTestID, Name: "b.mp4"}, vaultMP4, stubParamGetter{}, ExportTypeDownload)
	require.NoError(t, err)
	assert.Equal(t, "/link/"+linkTestID+"/b.mp4", u.Path)
	assert.Empty(t, calls())
}
