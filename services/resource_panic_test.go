package services

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	tsp "github.com/webtor-io/torrent-store/proto"
)

// zeroPieceLengthTorrent is a one-file torrent with "piece length" 0:
// parseTorrent divided by it and panicked.
var zeroPieceLengthTorrent = []byte("d4:infod6:lengthi1e4:name1:a12:piece lengthi0e6:pieces20:aaaaaaaaaaaaaaaaaaaaee")

// emptyPiecesTorrent is the shape behind the 14 panics on POST /resource/ of
// 2026-12-13: two files over more than one piece and no piece hashes. The
// second file started at piece 1 of none: slice bounds out of range [1:0].
func emptyPiecesTorrent(t *testing.T) []byte {
	return encodeTorrent(t, map[string]any{
		"name":         "T",
		"piece length": 1024,
		"pieces":       "",
		"files": []map[string]any{
			{"path": []string{"a.bin"}, "length": 1024},
			{"path": []string{"b.bin"}, "length": 10},
		},
	})
}

// shortRootTorrent is a v2 torrent whose file has a pieces root of 5 bytes:
// anacrolix's FileTree.PiecesRootAsByteArray panics on anything but 0 or 32.
func shortRootTorrent(t *testing.T) []byte {
	return encodeTorrent(t, map[string]any{
		"name":         "V",
		"piece length": 16384,
		"meta version": 2,
		"file tree": map[string]any{
			"a.bin": map[string]any{"": map[string]any{"length": 1, "pieces root": "short"}},
		},
	})
}

// A torrent whose piece hashes do not match its files is refused as one that
// does not parse, by the rules the seeder loads it with (anacrolix
// validateInfo), instead of panicking or going on to a seeder that refuses it.
func TestParseTorrent_refusesInconsistentPieces(t *testing.T) {
	single := func(pieceLength, length, piecesBytes int) []byte {
		return encodeTorrent(t, map[string]any{
			"name":         "T",
			"piece length": pieceLength,
			"length":       length,
			"pieces":       strings.Repeat("x", piecesBytes),
		})
	}
	for _, tc := range []struct {
		name    string
		torrent []byte
		want    string
	}{
		{"no pieces, two files", emptyPiecesTorrent(t), "piece count and file lengths are at odds"},
		{"too few pieces", single(1024, 3000, 20), "piece count and file lengths are at odds"},
		{"too many pieces", single(1024, 10, 40), "piece count and file lengths are at odds"},
		{"pieces not a multiple of 20", single(1024, 1024, 21), "pieces has invalid length"},
		{"zero piece length", zeroPieceLengthTorrent, "piece length must be positive"},
		{"negative piece length", single(-1024, 1024, 20), "piece length must be positive"},
		{"v2 pieces root not 32 bytes", shortRootTorrent(t), "pieces root has invalid length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r *Resource
			var err error
			require.NotPanics(t, func() { r, err = NewTestResourceMap().parseTorrent(tc.torrent) })
			require.Nil(t, r)
			require.EqualError(t, err, "failed to parse torrent: "+tc.want)
		})
	}
}

// A v2 torrent is not refused for what is not wrong with it: no v1
// "pieces", a piece count off the v1 formula (files are piece-aligned: 2
// pieces, where ceil(110/1024) is 1), a file with no pieces root (the seeder
// accepts one) next to one with 32 bytes.
func TestParseTorrent_acceptsV2(t *testing.T) {
	info := map[string]any{
		"name":         "V",
		"piece length": 1024,
		"meta version": 2,
		"file tree": map[string]any{
			"a.bin": map[string]any{"": map[string]any{"length": 100}},
			"b.bin": map[string]any{"": map[string]any{"length": 10, "pieces root": strings.Repeat("r", 32)}},
		},
	}
	r, err := NewTestResourceMap().parseTorrent(encodeTorrent(t, info))
	require.NoError(t, err)
	require.Len(t, r.Files, 2)
	require.Equal(t, []string{"V", "b.bin"}, r.Files[1].Path)
	require.EqualValues(t, 10, r.Files[1].Size)
}

// POST /resource/ answers such a torrent 400 "failed to parse torrent", as
// any torrent that does not parse, whether it is the body or what
// torrent-store holds for an infohash, and counts no panic.
func TestPostResource_inconsistentPiecesIs400(t *testing.T) {
	const atOdds = "piece count and file lengths are at odds"
	bad := emptyPiecesTorrent(t)
	for _, tc := range []struct {
		name  string
		body  []byte
		setup func(ts *TorrentStoreClientMock)
		want  string
	}{
		// No mock is set: reaching torrent-store fails the case.
		{"uploaded", bad, nil, atOdds},
		{"uploaded v2, short pieces root", shortRootTorrent(t), nil, "pieces root has invalid length"},
		{"stored", []byte("0123456789abcdef0123456789abcdef01234567"), func(ts *TorrentStoreClientMock) {
			ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
			ts.On("Pull", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullReply{Torrent: bad}, nil)
		}, atOdds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm := NewTestResourceMap()
			tscl, _ := rm.ts.Get()
			ts := tscl.(*TorrentStoreClientMock)
			if tc.setup != nil {
				tc.setup(ts)
			}
			w := &Web{rm: rm}
			r := newRouter()
			r.Use(w.errorHandler)
			r.POST("/resource/", w.postResource)
			panics := panicsTotal.WithLabelValues("/resource/")
			before := counter(t, panics)

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/resource/", bytes.NewReader(tc.body)))

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.JSONEq(t, `{"error":"failed to parse torrent: `+tc.want+`"}`, rec.Body.String())
			assert.Equal(t, 0.0, counter(t, panics)-before, "panics_total{/resource/} delta")
			ts.AssertExpectations(t)
		})
	}
}

// A panic inside a ResourceMap loader must come back as an error and leave
// the key loadable. On lazymap 24fcf0a the panic escaped Get and the next
// Get re-ran the first caller's f (with its context); from a258d93 until
// 55fd9cb every later Get of the key blocked forever.
func TestResourceMap_loaderPanicIsAnErrorAndKeyRetries(t *testing.T) {
	rm := NewTestResourceMap()
	tscl, _ := rm.ts.Get()
	ts := tscl.(*TorrentStoreClientMock)
	ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
	// A torrent no longer panics parseTorrent (zeroPieceLengthTorrent did); the store does.
	ts.On("Pull", mock.Anything, mock.Anything, mock.Anything).Panic("loader panic").Once()
	ts.On("Pull", mock.Anything, mock.Anything, mock.Anything).Return(&tsp.PullReply{Torrent: loadSintel(t)}, nil)

	type result struct {
		r        *Resource
		err      error
		panicked any
	}
	get := func() result {
		ch := make(chan result, 1)
		go func() {
			var res result
			defer func() {
				res.panicked = recover()
				ch <- res
			}()
			res.r, res.err = rm.Get(context.Background(), []byte("08ada5a7a6183aae1e09d831df6748d566095a10"))
		}()
		select {
		case res := <-ch:
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("Get hung: the key is wedged after a panic in its loader")
			return result{}
		}
	}

	first := get()
	assert.Nil(t, first.panicked, "the loader's panic escaped Get")
	assert.Nil(t, first.r)
	assert.ErrorContains(t, first.err, "loader panic")

	second := get()
	require.Nil(t, second.panicked, "the loader's panic escaped Get")
	require.NoError(t, second.err)
	assertSintel(t, second.r)
}

// A loader panic reaches errorHandler as an error, not through recovery. It
// is answered 500 whatever its text says ("not found" would be a 404 by the
// keyword match), with no panic value or stack in the body, and is logged
// and counted as a panic like the ones recovery catches.
func TestErrorHandler_loaderPanicIs500AndLogged(t *testing.T) {
	hook := test.NewGlobal()
	defer hook.Reset()
	rm := NewTestResourceMap()
	tscl, _ := rm.ts.Get()
	ts := tscl.(*TorrentStoreClientMock)
	const value = "torrent not found: secret-value"
	ts.On("Touch", mock.Anything, mock.Anything, mock.Anything).Panic(value)

	w := &Web{rm: rm}
	r := newRouter()
	r.Use(w.errorHandler)
	r.POST("/resource/", w.postResource)
	panics := panicsTotal.WithLabelValues("/resource/")
	before := counter(t, panics)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/resource/", bytes.NewReader([]byte("08ada5a7a6183aae1e09d831df6748d566095a10"))))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.JSONEq(t, `{"error":"Internal Server Error"}`, rec.Body.String())
	assert.Equal(t, 1.0, counter(t, panics)-before, "panics_total{/resource/} delta")
	var logged bool
	for _, e := range hook.AllEntries() {
		if e.Message == "panic recovered" {
			logged = true
			assert.Equal(t, value, e.Data["panic"])
			assert.Contains(t, e.Data["stack"], "goroutine ")
			assert.Equal(t, "/resource/", e.Data["path"])
		}
	}
	assert.True(t, logged, "no 'panic recovered' log entry")
}
