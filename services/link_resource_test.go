package services

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tsp "github.com/webtor-io/torrent-store/proto"
)

var f64, e64 = strings.Repeat("f", 64), strings.Repeat("e", 64)

// linkFiles is torrent-store's Files answer for a link: one file at the root.
func linkFiles(name string, size int64) *tsp.FilesReply {
	public := false
	return &tsp.FilesReply{Name: name, Private: &public, Files: []*tsp.FileInfo{{Path: []string{name}, Length: size}},
		Link: &tsp.LinkInfo{Kind: "direct", Host: "files.example.org", Fp: f64, Fph: e64, Secure: true, Strong: true}}
}

var linkJSON = `"link":{"kind":"direct","host":"files.example.org","fp":"` + f64 + `","fph":"` + e64 + `","secure":true,"strong":true}`

// filesOf matches a Files request for id.
func filesOf(id string) any {
	return mock.MatchedBy(func(in *tsp.FilesRequest) bool { return in.GetInfoHash() == id })
}

// assertLinkBody checks what a web link resource answers: its link, its one
// file, and no magnet.
func assertLinkBody(t *testing.T, body string) {
	t.Helper()
	for _, want := range []string{linkJSON, `"multi_file":false`, `"files_count":1`, `"size":734003200`, `"private":false`, `"name":"b.mp4"`} {
		assert.Contains(t, body, want)
	}
	assert.NotContains(t, body, "magnet_uri")
}

func TestLinkResourceGet(t *testing.T) {
	h, _, ts, _ := newPrivateWeb(t)
	ts.On("Files", mock.Anything, filesOf(linkTestID), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
	rec := send(t, h, "GET", "/resource/"+linkTestID, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assertLinkBody(t, rec.Body.String())
	ts.AssertNotCalled(t, "Touch", mock.Anything, mock.Anything, mock.Anything)
	ts.AssertNotCalled(t, "Pull", mock.Anything, mock.Anything, mock.Anything)
}

// A clip's link carries its post's description; a link without one has no desc key.
func TestLinkResourceDesc(t *testing.T) {
	h, _, ts, _ := newPrivateWeb(t)
	clip := clipFiles()
	clip.Link.Desc = "a post\nline two"
	ts.On("Files", mock.Anything, filesOf(idClipA), mock.Anything).Return(clip, nil)
	ts.On("Files", mock.Anything, filesOf(linkTestID), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)

	rec := send(t, h, "GET", "/resource/"+idClipA, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"desc":"a post\nline two"`)

	rec = send(t, h, "GET", "/resource/"+linkTestID, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"desc"`)
}

// An ID posted as the body is read as GET reads it: the torrent path would
// Touch and Pull, and the store refuses a torrent Pull of a link ID.
func TestLinkResourcePostID(t *testing.T) {
	h, _, ts, _ := newPrivateWeb(t)
	ts.On("Files", mock.Anything, filesOf(linkTestID), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
	rec := send(t, h, "POST", "/resource/", "", []byte(linkTestID))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assertLinkBody(t, rec.Body.String())
	for _, m := range []string{"Touch", "Pull", "Push"} {
		ts.AssertNotCalled(t, m, mock.Anything, mock.Anything, mock.Anything)
	}
}

func TestLinkTorrentFileNotFound(t *testing.T) {
	h, _, ts, _ := newPrivateWeb(t)
	for _, id := range []string{linkTestID, strings.ToUpper(linkTestID)} {
		rec := send(t, h, "GET", "/resource/"+id+".torrent", "", nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
		assert.JSONEq(t, `{"error":"a web link has no .torrent file"}`, rec.Body.String(), id)
	}
	assert.Empty(t, ts.Calls)
}

func TestTorrentResourceKeepsMagnet(t *testing.T) {
	h, _, ts, _ := newPrivateWeb(t)
	public := false
	ts.On("Files", mock.Anything, filesOf(torrentID), mock.Anything).Return(&tsp.FilesReply{Name: "Movie", Private: &public,
		Files: []*tsp.FileInfo{{Path: []string{"Movie", "Movie.mp4"}, Length: 129241752}}}, nil)
	rec := send(t, h, "GET", "/resource/"+torrentID, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"magnet_uri":"magnet:?xt=urn:btih:`+torrentID)
	assert.NotContains(t, rec.Body.String(), `"link"`)
}

// host_denied (LINK_DENY_HOSTS) is link_door wherever the store answers it;
// a PermissionDenied without ErrorInfo stays a ban or the stoplist: 403, no code.
func TestLinkResourceHostDenied(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		check func(t *testing.T, body string)
	}{
		{"host_denied", infoErr(codes.PermissionDenied, "torrent-store", "host_denied"), func(t *testing.T, body string) {
			assert.JSONEq(t, `{"error":"web links are off on this server","code":"link_door"}`, body)
		}},
		{"no ErrorInfo", status.Error(codes.PermissionDenied, ""), func(t *testing.T, body string) {
			assert.NotContains(t, body, `"code"`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, ts, _ := newPrivateWeb(t)
			ts.On("Files", mock.Anything, filesOf(linkTestID), mock.Anything).Return(nil, tc.err)
			for _, req := range []struct{ method, target string }{
				{"GET", "/resource/" + linkTestID},
				{"POST", "/resource/"}, // the body is the ID
			} {
				rec := send(t, h, req.method, req.target, "", []byte(linkTestID))
				assert.Equal(t, http.StatusForbidden, rec.Code, req.method)
				tc.check(t, rec.Body.String())
			}
			ts.AssertNumberOfCalls(t, "Files", 2) // a refusal is not cached
		})
	}
}

// A link's manifest is kept a minute, in its own map: a torrent's stays 600 s.
func TestLinkManifestMinute(t *testing.T) {
	prev := linkManifestExpire
	linkManifestExpire = 100 * time.Millisecond
	t.Cleanup(func() { linkManifestExpire = prev })
	rm := NewTestResourceMap()
	ts, _ := resourceMapMocks(rm)
	public := false
	ts.On("Files", mock.Anything, filesOf(linkTestID), mock.Anything).Return(linkFiles("b.mp4", 734003200), nil)
	ts.On("Files", mock.Anything, filesOf(torrentID), mock.Anything).Return(&tsp.FilesReply{Name: "Movie", Private: &public,
		Files: []*tsp.FileInfo{{Path: []string{"Movie", "Movie.mp4"}, Length: 129241752}}}, nil)
	ctx := context.Background()

	for range 2 {
		r, err := rm.GetManifest(ctx, linkTestID)
		require.NoError(t, err)
		require.NotNil(t, r.Link)
		assert.Equal(t, "files.example.org", r.Link.Host)
	}
	ts.AssertNumberOfCalls(t, "Files", 1)
	time.Sleep(300 * time.Millisecond)
	_, err := rm.GetManifest(ctx, linkTestID)
	require.NoError(t, err)
	ts.AssertNumberOfCalls(t, "Files", 2)

	r, err := rm.GetManifest(ctx, torrentID)
	require.NoError(t, err)
	assert.Nil(t, r.Link)
	_, inTorrents := rm.manifests.Status(torrentID)
	_, inLinks := rm.linkManifests.Status(torrentID)
	assert.True(t, inTorrents)
	assert.False(t, inLinks)
}
