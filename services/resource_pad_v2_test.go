package services

import (
	"bytes"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"
)

func encodeTorrent(t *testing.T, info any) []byte {
	t.Helper()
	ib, err := bencode.Marshal(info)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, (&metainfo.MetaInfo{InfoBytes: ib}).Write(&buf))
	return buf.Bytes()
}

// A v1 torrent with BEP 47 padding: the flag comes from the "p" attribute
// where the encoder set it, and from the ".pad/<n>" name where it did not.
// Padding stays in Files at its own index.
func TestParseTorrent_MarksPadFiles(t *testing.T) {
	pieces := make([]byte, 20*3) // 2058 bytes in 1024-byte pieces
	info := metainfo.Info{
		Name:        "T",
		PieceLength: 1024,
		Pieces:      pieces,
		Files: []metainfo.FileInfo{
			{Path: []string{"a.mkv"}, Length: 1000},
			{Path: []string{".pad", "24"}, Length: 24, ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}},
			{Path: []string{"b.mkv"}, Length: 1000},
			{Path: []string{".pad", "24"}, Length: 24}, // no attr: name only
			{Path: []string{"c.srt"}, Length: 10},
		},
	}
	r, err := NewTestResourceMap().parseTorrent(encodeTorrent(t, info))
	require.NoError(t, err)
	require.Len(t, r.Files, 5)
	want := []bool{false, true, false, true, false}
	for i, f := range r.Files {
		require.Equal(t, want[i], f.Pad, "file %d %v", i, f.Path)
	}
	require.Equal(t, []string{"T", "b.mkv"}, r.Files[2].Path)
}
