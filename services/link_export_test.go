package services

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const linkTestID = "a71016d62482" + "0123456789abcdef0123456789ab"

// linkExportBuilder is an URLBuilder whose ?done probe finds nothing cached.
func linkExportBuilder(t *testing.T, prefix string) *URLBuilder {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return &URLBuilder{cm: newTestCacheMap(srv.Client(), time.Second), domain: srv.URL, pathPrefix: prefix}
}

func TestExportLinkPath(t *testing.T) {
	file := &ListItem{Name: "b.mp4", PathStr: "/b.mp4", Path: []string{"b.mp4"}, Type: ListTypeFile, Ext: "mp4", MediaFormat: Video}
	nearMiss := "a71016d6248" + strings.Repeat("3", 29) // 11 hex of the prefix: a torrent
	for _, c := range []struct{ id, prefix, want string }{
		{linkTestID, "/", "/link/" + linkTestID + "/b.mp4"},
		{linkTestID, "/torrent-http-proxy/", "/torrent-http-proxy/link/" + linkTestID + "/b.mp4"},
		{torrentID, "/", "/" + torrentID + "/b.mp4"},
		{nearMiss, "/", "/" + nearMiss + "/b.mp4"},
	} {
		ex, err := NewDownloadExporter(linkExportBuilder(t, c.prefix)).Export(&Resource{ID: c.id, Name: "b.mp4"}, file, stubParamGetter{})
		require.NoError(t, err)
		u, _ := url.Parse(ex.URL)
		assert.Equal(t, c.want, u.Path, c.id)
	}
}

func TestExportLinkDirectoryHasNoDownload(t *testing.T) {
	ub := linkExportBuilder(t, "/")
	dir := &ListItem{PathStr: "/", Type: ListTypeDirectory}
	link := &Resource{ID: linkTestID, Name: "b.mp4"}

	ex, err := NewDownloadExporter(ub).Export(link, dir, stubParamGetter{})
	require.NoError(t, err)
	assert.Nil(t, ex)

	ex, err = NewDownloadExporter(ub).Export(&Resource{ID: torrentID, Name: "b.mp4"}, dir, stubParamGetter{})
	require.NoError(t, err)
	require.NotNil(t, ex)
	assert.Contains(t, ex.URL, "~arch/")

	resp, err := NewExport(NewDownloadExporter(ub)).Get(link, dir, &ExportGetArgs{Types: []ExportType{ExportTypeDownload}}, stubParamGetter{})
	require.NoError(t, err)
	assert.NotContains(t, resp.ExportItems, string(ExportTypeDownload))
}
