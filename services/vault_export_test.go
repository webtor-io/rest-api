package services

import (
	"crypto/sha1"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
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
	// The archive of a torrent Vault holds whole, under VAULT_TORRENTS: no
	// role, no ~v.
	ub.vc.torrents = true
	u, err = ub.Build(&Resource{ID: archiveTestID, Name: "dir"}, vaultDir, stubParamGetter{}, ExportTypeDownload)
	require.NoError(t, err)
	assert.Equal(t, "/"+archiveTestID+"/dir~arch/dir.zip", u.Path)
	assert.Empty(t, calls())
}

var vaultDirMKV = &ListItem{Name: "b.mkv", PathStr: "/dir/b.mkv", Path: []string{"dir", "b.mkv"}, Type: ListTypeFile, Ext: "mkv", MediaFormat: Video}

// vaultTorrentBuilder is vaultExportBuilder under VAULT_TORRENTS.
func vaultTorrentBuilder(t *testing.T, code int, role string) (ub *URLBuilder, vaultCalls func() int, probePaths func() []string) {
	t.Helper()
	ub, vaultCalls, probePaths = vaultExportBuilder(t, code, role)
	if ub.vc != nil {
		ub.vc.torrents = true
	}
	return ub, vaultCalls, probePaths
}

// Under VAULT_TORRENTS a torrent file Vault holds whole gets ~v/<name> as a
// link's does; uploads, an upper-case id, role vault and ?stats do not, and
// Vault is not asked for them.
func TestVaultModTorrentExportURL(t *testing.T) {
	T := "/" + torrentID
	vod := fmt.Sprintf("%x", sha1.Sum([]byte(torrentID)))
	upper := strings.ToUpper(torrentID)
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
		{"download", torrentID, vaultMP4, ExportTypeDownload, 200, "free", T + "/b.mp4~v/b.mp4", 1},
		{"in a directory", torrentID, vaultDirMKV, ExportTypeDownload, 200, "free", T + "/dir/b.mkv~v/b.mkv", 1},
		{"stream vod", torrentID, vaultMP4, ExportTypeStream, 200, "free", T + "/b.mp4~v/b.mp4~vod/hls/" + vod + "/index.m3u8", 1},
		{"stream hls", torrentID, vaultDirMKV, ExportTypeStream, 200, "free", T + "/dir/b.mkv~v/b.mkv~hls/index.m3u8", 1},
		{"media probe", torrentID, vaultDirMKV, ExportTypeMediaProbe, 200, "free", T + "/dir/b.mkv~v/b.mkv~hls/index.json", 1},
		{"subtitles", torrentID, vaultMP4, ExportTypeSubtitles, 200, "free", T + "/b.mp4~v/b.mp4~vi/subtitles.json", 1},
		{"srt", torrentID, vaultSRT, ExportTypeStream, 200, "free", T + "/x.srt~v/x.srt~vtt/x.vtt", 1},
		{"torrent stat", torrentID, vaultMP4, ExportTypeTorrentStat, 200, "free", T + "/b.mp4", 0},
		{"no copy", torrentID, vaultMP4, ExportTypeDownload, 404, "free", T + "/b.mp4", 1},
		{"vault fails", torrentID, vaultMP4, ExportTypeDownload, 500, "free", T + "/b.mp4", 1},
		{"role vault", torrentID, vaultMP4, ExportTypeDownload, 200, "vault", T + "/b.mp4", 0},
		{"upload kind 0", "9c5db5752b7c0123456789abcdef0123456789ab", vaultMP4, ExportTypeDownload, 200, "free", "/9c5db5752b7c0123456789abcdef0123456789ab/b.mp4", 0},
		{"upload kind 1", "9c5db5752b7c1123456789abcdef0123456789ab", vaultMP4, ExportTypeDownload, 200, "free", "/9c5db5752b7c1123456789abcdef0123456789ab/b.mp4", 0},
		{"upload kind f", "9c5db5752b7cf123456789abcdef0123456789ab", vaultMP4, ExportTypeDownload, 200, "free", "/9c5db5752b7cf123456789abcdef0123456789ab/b.mp4", 0},
		{"upper-case torrent", upper, vaultMP4, ExportTypeDownload, 200, "free", "/" + upper + "/b.mp4", 0},
		{"link", linkTestID, vaultMP4, ExportTypeDownload, 200, "free", "/link/" + linkTestID + "/b.mp4~v/b.mp4", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			ub, vaultCalls, probePaths := vaultTorrentBuilder(t, c.code, c.role)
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

// VAULT_TORRENTS off: every torrent export is byte for byte the one built
// without VAULT_URL, and Vault is not asked (joint 6, the condition of P3-2).
func TestVaultTorrentsOffByteForByte(t *testing.T) {
	dir := &ListItem{Name: "dir", PathStr: "/dir", Path: []string{"dir"}, Type: ListTypeDirectory}
	for _, c := range []struct {
		name string
		item *ListItem
		et   ExportType
	}{
		{"download", vaultMP4, ExportTypeDownload},
		{"in a directory", vaultDirMKV, ExportTypeDownload},
		{"stream vod", vaultMP4, ExportTypeStream},
		{"stream hls", vaultDirMKV, ExportTypeStream},
		{"media probe", vaultDirMKV, ExportTypeMediaProbe},
		{"subtitles", vaultMP4, ExportTypeSubtitles},
		{"srt", vaultSRT, ExportTypeStream},
		{"torrent stat", vaultMP4, ExportTypeTorrentStat},
		{"archive", dir, ExportTypeDownload},
	} {
		t.Run(c.name, func(t *testing.T) {
			ub, vaultCalls, _ := vaultExportBuilder(t, 200, "free")
			plain := *ub
			plain.vc = nil
			r := &Resource{ID: torrentID, Name: c.item.Name}
			want, err := plain.Build(r, c.item, stubParamGetter{}, c.et)
			require.NoError(t, err)
			got, err := ub.Build(r, c.item, stubParamGetter{}, c.et)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, want.String(), got.String())
			assert.Equal(t, want.BuildExportMeta(), got.BuildExportMeta())
			assert.Equal(t, 0, vaultCalls())
		})
	}
}

// archiveTestID is a synthetic torrent: 40 lower-case hex, neither the link
// class nor an upload.
const archiveTestID = "0123456789abcdef0123456789abcdef01234567"

var (
	vaultRootDir = &ListItem{PathStr: "/", Type: ListTypeDirectory}
	vaultDir     = &ListItem{Name: "dir", PathStr: "/dir", Path: []string{"dir"}, Type: ListTypeDirectory}
)

// Owner's decision 18.12: the archive of a torrent Vault holds whole is
// "<dir>~v~arch/<name>". thp e078c5d hands torrent-archiver X-Path
// "<dir>~v" and X-Origin-Path "<dir>" (services/url_parser.go:201-215,
// web.go:693-694; "/~v" and "/" for the root), and the archiver then reads
// each file through ~v. Everything else is today's ~arch; Vault is asked only
// where Whole asks it, and a failed check is no ~v, never a failed export.
func TestVaultModTorrentArchive(t *testing.T) {
	T := "/" + archiveTestID
	nested := &ListItem{Name: "b", PathStr: "/a/b", Path: []string{"a", "b"}, Type: ListTypeDirectory}
	tilde := &ListItem{Name: "S~1:2", PathStr: "/S~1:2", Path: []string{"S~1:2"}, Type: ListTypeDirectory}
	under := &ListItem{Name: "sub", PathStr: "/S~1:2/sub", Path: []string{"S~1:2", "sub"}, Type: ListTypeDirectory}
	partial := func(t *testing.T) *httptest.Server { s, _ := vaultPartialStub(t, http.StatusNotFound, nil); return s }
	stub := func(code int) func(t *testing.T) *httptest.Server {
		return func(t *testing.T) *httptest.Server { s, _ := vaultStub(t, code); return s }
	}
	for _, c := range []struct {
		name      string
		id        string
		item      *ListItem
		et        ExportType
		vault     func(t *testing.T) *httptest.Server // nil: no VAULT_URL
		torrents  bool
		role      string
		wantPath  string
		wantCalls int
		wantSkips int
	}{
		{"whole", archiveTestID, vaultDir, ExportTypeDownload, stub(200), true, "free", T + "/dir~v~arch/dir.zip", 1, 0},
		{"whole, root", archiveTestID, vaultRootDir, ExportTypeDownload, stub(200), true, "free", T + "/~v~arch/Show.zip", 1, 0},
		{"whole, nested", archiveTestID, nested, ExportTypeDownload, stub(200), true, "free", T + "/a/b~v~arch/b.zip", 1, 0},
		{"partial", archiveTestID, vaultDir, ExportTypeDownload, partial, true, "free", T + "/dir~arch/dir.zip", 1, 0},
		{"not held", archiveTestID, vaultDir, ExportTypeDownload, stub(404), true, "free", T + "/dir~arch/dir.zip", 1, 0},
		{"check fails", archiveTestID, vaultDir, ExportTypeDownload, stub(500), true, "free", T + "/dir~arch/dir.zip", 1, 0},
		{"role vault", archiveTestID, vaultDir, ExportTypeDownload, stub(200), true, roleVault, T + "/dir~arch/dir.zip", 0, 0},
		{"~ in the directory", archiveTestID, tilde, ExportTypeDownload, stub(200), true, "free", T + "/S~1:2~arch/S~1:2.zip", 1, 1},
		{"~ above the directory", archiveTestID, under, ExportTypeDownload, stub(200), true, "free", T + "/S~1:2/sub~arch/sub.zip", 1, 1},
		{"~, not held", archiveTestID, tilde, ExportTypeDownload, stub(404), true, "free", T + "/S~1:2~arch/S~1:2.zip", 1, 0},
		{"VAULT_TORRENTS off", archiveTestID, vaultDir, ExportTypeDownload, stub(200), false, "free", T + "/dir~arch/dir.zip", 0, 0},
		{"no VAULT_URL", archiveTestID, vaultDir, ExportTypeDownload, nil, true, "free", T + "/dir~arch/dir.zip", 0, 0},
		{"link", linkTestID, vaultDir, ExportTypeDownload, stub(200), true, "free", "/link/" + linkTestID + "/dir~arch/dir.zip", 0, 0},
		{"upload", vaultTestUploadID, vaultDir, ExportTypeDownload, stub(200), true, "free", "/" + vaultTestUploadID + "/dir~arch/dir.zip", 0, 0},
		{"stream of the directory", archiveTestID, vaultDir, ExportTypeStream, stub(200), true, "free", T + "/dir", 0, 0},
		{"subtitles of the directory", archiveTestID, vaultDir, ExportTypeSubtitles, stub(200), true, "free", T + "/dir~vi/subtitles.json", 0, 0},
		{"torrent stat of the directory", archiveTestID, vaultDir, ExportTypeTorrentStat, stub(200), true, "free", T + "/dir", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ub, _, probePaths := vaultExportBuilder(t, 0, c.role)
			var calls atomic.Int32
			if c.vault != nil {
				srv := c.vault(t)
				inner := srv.Config.Handler
				srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					inner.ServeHTTP(w, r)
				})
				ub.vc = newVaultCopies(srv.URL, srv.Client())
				ub.vc.torrents = c.torrents
			}
			hook := test.NewGlobal()
			u, err := ub.Build(&Resource{ID: c.id, Name: "Show"}, c.item, stubParamGetter{}, c.et)
			require.NoError(t, err)
			require.NotNil(t, u)
			assert.Equal(t, c.wantPath, u.Path)
			assert.Equal(t, c.wantCalls, int(calls.Load()))
			for _, p := range probePaths() {
				assert.NotContains(t, p, "~v", "the ?done probe and its CacheMap key go without the mod")
			}
			skips := 0
			for _, e := range hook.AllEntries() {
				assert.NotContains(t, e.Message+" "+fmt.Sprint(e.Data), "S~1", "the line carries no path")
				if e.Message == vaultTildeSkips {
					skips++
				}
			}
			assert.Equal(t, c.wantSkips, skips)
			switch c.et {
			case ExportTypeDownload:
				assert.Equal(t, "true", u.Query().Get("download"))
			case ExportTypeTorrentStat:
				assert.Equal(t, "true", u.Query().Get("stats"))
			}
		})
	}
}

// ~v changes the archive's path only: the format and the selection (?paths)
// are the query built without it, byte for byte.
func TestVaultModTorrentArchiveQuery(t *testing.T) {
	g := tokenGetter{query: map[string]string{"archive-format": "tar", "paths": "dir/b.mkv"}}
	r := &Resource{ID: archiveTestID, Name: "Show", Files: []*File{{Path: []string{"dir", "b.mkv"}}, {Path: []string{"dir", "c.mkv"}}}}
	ub, vaultCalls, _ := vaultTorrentBuilder(t, 200, "free")
	plain := *ub
	plain.vc = nil
	want, err := plain.Build(r, vaultDir, g, ExportTypeDownload)
	require.NoError(t, err)
	got, err := ub.Build(r, vaultDir, g, ExportTypeDownload)
	require.NoError(t, err)
	assert.Equal(t, "/"+archiveTestID+"/dir~arch/dir.tar", want.Path)
	assert.Equal(t, "/"+archiveTestID+"/dir~v~arch/dir.tar", got.Path)
	assert.Equal(t, []string{"dir/b.mkv"}, got.Query()["paths"])
	assert.Equal(t, want.RawQuery, got.RawQuery)
	assert.Equal(t, 1, vaultCalls())
}

// A torrent file whose path has "~" is read from the seeder, as before P3: ~v
// after it would answer 400 at thp. One line, without the path.
func TestVaultModTorrentTilde(t *testing.T) {
	ub, _, _ := vaultTorrentBuilder(t, 200, "free")
	tilde := "Show ~ Part:1 (2020).mp4"
	item := &ListItem{Name: tilde, PathStr: "/S~1:2/" + tilde, Path: []string{"S~1:2", tilde}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
	hook := test.NewGlobal()
	u, err := ub.Build(&Resource{ID: torrentID, Name: "Show"}, item, stubParamGetter{}, ExportTypeDownload)
	require.NoError(t, err)
	assert.Equal(t, "/"+torrentID+"/S~1:2/"+tilde, u.Path)
	skips := 0
	for _, e := range hook.AllEntries() {
		assert.NotContains(t, e.Message+" "+fmt.Sprint(e.Data), "Part", "the line carries no path")
		if e.Message == vaultTildeSkips {
			skips++
		}
	}
	assert.Equal(t, 1, skips)
}

// vaultPartialBuilder is vaultExportBuilder (role free) under VAULT_TORRENTS
// with its Vault on srv; calls are srv's.
func vaultPartialBuilder(t *testing.T, srv *httptest.Server) *URLBuilder {
	t.Helper()
	ub, _, _ := vaultExportBuilder(t, 0, "free")
	ub.vc = newVaultCopies(srv.URL, srv.Client())
	ub.vc.torrents = true
	return ub
}

// Owner's decision 09.12, for both classes: a file of a resource Vault holds
// whole gets ~v; of a resource it holds in part, only a file Vault holds; of a
// resource it does not hold, none, and Vault is asked once (the root), so
// torrents without any copy do not double Vault's and PG's calls.
func TestVaultModPartialCopy(t *testing.T) {
	for _, cl := range []struct{ name, id, prefix string }{
		{"link", linkTestID, "/link/" + linkTestID},
		{"torrent", torrentID, "/" + torrentID},
	} {
		w := "/webseed/" + cl.id
		root, e1, e2 := "HEAD "+w+"/", "HEAD "+w+"/dir/b.mkv", "HEAD "+w+"/b.mp4"
		build := func(t *testing.T, ub *URLBuilder, item *ListItem) string {
			t.Helper()
			u, err := ub.Build(&Resource{ID: cl.id, Name: item.Name}, item, stubParamGetter{}, ExportTypeDownload)
			require.NoError(t, err)
			return u.Path
		}
		t.Run(cl.name+", whole", func(t *testing.T) {
			srv, calls := vaultPartialStub(t, http.StatusOK, nil)
			ub := vaultPartialBuilder(t, srv)
			assert.Equal(t, cl.prefix+"/dir/b.mkv~v/b.mkv", build(t, ub, vaultDirMKV))
			assert.Equal(t, cl.prefix+"/b.mp4~v/b.mp4", build(t, ub, vaultMP4))
			assert.Equal(t, []string{root}, calls())
		})
		t.Run(cl.name+", partial, the file stored", func(t *testing.T) {
			srv, calls := vaultPartialStub(t, http.StatusNotFound, map[string]int{w + "/dir/b.mkv": http.StatusOK})
			ub := vaultPartialBuilder(t, srv)
			assert.Equal(t, cl.prefix+"/dir/b.mkv~v/b.mkv", build(t, ub, vaultDirMKV))
			assert.Equal(t, cl.prefix+"/b.mp4", build(t, ub, vaultMP4), "another file of the resource, not in Vault")
			assert.Equal(t, []string{root, e1, e2}, calls())
		})
		t.Run(cl.name+", partial, the file not stored", func(t *testing.T) {
			srv, calls := vaultPartialStub(t, http.StatusNotFound, map[string]int{w + "/b.mp4": http.StatusOK})
			ub := vaultPartialBuilder(t, srv)
			assert.Equal(t, cl.prefix+"/dir/b.mkv", build(t, ub, vaultDirMKV))
			assert.Equal(t, []string{root, e1}, calls())
		})
		t.Run(cl.name+", no resource", func(t *testing.T) {
			srv, calls := vaultStub(t, http.StatusNotFound)
			ub := vaultPartialBuilder(t, srv)
			assert.Equal(t, cl.prefix+"/dir/b.mkv", build(t, ub, vaultDirMKV))
			assert.Equal(t, cl.prefix+"/b.mp4", build(t, ub, vaultMP4))
			assert.Equal(t, []string{root}, calls(), "exactly one HEAD")
		})
		t.Run(cl.name+", partial, ~ in the stored file's path", func(t *testing.T) {
			tilde := "Show ~ Part:1 (2020).mp4"
			item := &ListItem{Name: tilde, PathStr: "/S~1:2/" + tilde, Path: []string{"S~1:2", tilde}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
			srv, _ := vaultPartialStub(t, http.StatusNotFound, map[string]int{w + item.PathStr: http.StatusOK})
			ub := vaultPartialBuilder(t, srv)
			hook := test.NewGlobal()
			assert.Equal(t, cl.prefix+"/S~1:2/"+tilde, build(t, ub, item))
			skips := 0
			for _, e := range hook.AllEntries() {
				assert.NotContains(t, e.Message+" "+fmt.Sprint(e.Data), "Part", "the line carries no path")
				if e.Message == vaultTildeSkips {
					skips++
				}
			}
			assert.Equal(t, 1, skips)
		})
	}
}
