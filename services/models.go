package services

type ResourceResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	MagnetURI string `json:"magnet_uri,omitempty"`
	// MultiFile is false for single-file-mode torrents (one file sitting at
	// the torrent root). Clients can render such a torrent straight away
	// without a /list round-trip.
	MultiFile bool `json:"multi_file"`
	// File is the single file of a single-file torrent (nil when MultiFile).
	// Lets clients skip /list for the common single-file case.
	File *ListItem `json:"file,omitempty"`
	// Size is the torrent's total size in bytes (sum of all files). Lets
	// clients read the size without paginating /list — a real win on torrents
	// with tens of thousands of files.
	Size int64 `json:"size"`
	// FilesCount is the number of files in the torrent.
	FilesCount int `json:"files_count"`
	// Private is true for a BEP 27 private torrent. Always present: its
	// absence must never be read as false.
	Private bool `json:"private"`
	// Reserved is set for an upload only: the bytes it holds on its seeder
	// (finished files plus the declared size of unfinished ones), or the sum
	// of its files for a copy kept in Vault. A torrent has no such key.
	Reserved *int64 `json:"reserved,omitempty"`
	// Verified is "accepted" when a magnet's tracker accepted it and the
	// record was created by this request; empty otherwise.
	Verified string `json:"verified,omitempty"`
	// Link is set for a web link resource only (an ID starting with
	// a71016d62482): what it tells of its source. Such a resource has no
	// magnet_uri and no .torrent file.
	Link *LinkInfo `json:"link,omitempty"`
}

// LinkInfo is what a web link resource tells of its source, never the
// address: torrent-store's FilesReply.link. The JSON is web-ui's contract.
type LinkInfo struct {
	// Kind is direct: a video or audio file served by its address as is; clip: a clip of a platform's post.
	Kind string `json:"kind"`
	// Host is the host name of the source.
	Host string `json:"host"`
	// FP is the content fingerprint, 64 hex: SHA-256 of the size and the
	// first and last 64 KiB of the file.
	FP string `json:"fp"`
	// FPH is FP bound to the site of the source, 64 hex.
	FPH string `json:"fph"`
	// Secure is true when the source is read over https.
	Secure bool `json:"secure"`
	// Strong is true when a strong ETag pins the version, false when Last-Modified does.
	Strong bool `json:"strong"`
	// Desc is the post's description, a video of a post only.
	Desc string `json:"desc,omitempty"`
}

type ErrorResponse struct {
	Error string `json:"error"`
	// Code tells refusals apart (private_torrent, private_magnet, ...).
	Code string `json:"code,omitempty"`
	// Reason refines Code (for private_torrent: sign_in, no_record, token_in_query).
	Reason string `json:"reason,omitempty"`
	// Candidates are the torrents of a page with several (code link_several).
	Candidates []LinkCandidate `json:"candidates,omitempty"`
}

// LinkCandidate is one torrent of a page with several, or one clip of a post
// with several: POST the same address again with ?pick=<pick> to open it.
// The JSON is web-ui's contract.
type LinkCandidate struct {
	Name     string `json:"name"`     // a clip's title
	Size     int64  `json:"size"`     // 0 when unknown, and for a clip
	InfoHash string `json:"infohash"` // "" for a clip
	// Pick is what ?pick= takes: a torrent's infohash, a clip's position.
	Pick     string `json:"pick"`
	Duration int    `json:"duration,omitempty"` // a clip's seconds, 0 when unknown
}

type ListType string

const (
	ListTypeFile      ListType = "file"
	ListTypeDirectory ListType = "directory"
)

type ListItem struct {
	ID          string      `json:"id"`
	Name        string      `json:"name,omitempty"`
	PathStr     string      `json:"path"`
	Path        []string    `json:"-"`
	Type        ListType    `json:"type"`
	Size        int64       `json:"size"`
	MediaFormat MediaFormat `json:"media_format,omitempty"`
	MimeType    string      `json:"mime_type,omitempty"`
	Ext         string      `json:"ext,omitempty"`
	// Index is the file's position in the torrent's natural file order
	// (r.Files), i.e. the content_id accepted by /resource/<hash>/export/<idx>.
	// Valid only for Type == file items; directory items leave it zero. Lets
	// clients address the file directly without re-deriving the index from
	// the sorted/paginated list order.
	Index int `json:"index"`
}

type ListResponse struct {
	ListItem
	Items []ListItem `json:"items"`
	Count int        `json:"items_count"`
}

type ExportItem struct {
	ExportStreamItem
	ExportMetaItem
	Type string `json:"-"`
	URL  string `json:"url,omitempty"`
}

type ExportSource struct {
	Src  string `json:"src"`
	Type string `json:"type"`
}

type ExportTrack struct {
	Src     string         `json:"src"`
	Kind    ExportKindType `json:"kind"`
	SrcLang string         `json:"srclang,omitempty"`
	Label   string         `json:"label,omitempty"`
}

type ExportPreloadType string

const (
	ExportPreloadTypeAuto ExportPreloadType = "auto"
	ExportPreloadTypeNone ExportPreloadType = "none"
)

type ExportKindType string

const (
	ExportKindTypeSubtitles ExportKindType = "subtitles"
)

type ExportTagName string

const (
	ExportTagNameVideo ExportTagName = "video"
	ExportTagNameAudio ExportTagName = "audio"
	ExportTagNameImage ExportTagName = "img"
)

type ExportTag struct {
	Name    ExportTagName     `json:"tag,omitempty"`
	Preload ExportPreloadType `json:"preload,omitempty"`
	Sources []ExportSource    `json:"sources,omitempty"`
	Tracks  []ExportTrack     `json:"tracks,omitempty"`
	Src     string            `json:"src,omitempty"`
	Alt     string            `json:"alt,omitempty"`
	Poster  string            `json:"poster,omitempty"`
}

type ExportStreamItem struct {
	Tag *ExportTag `json:"html_tag,omitempty"`
}

type ExportMetaItem struct {
	Meta *ExportMeta `json:"meta,omitempty"`
}

type ExportMeta struct {
	Transcode      bool `json:"transcode,omitempty"`
	Multibitrate   bool `json:"multibitrate,omitempty"`
	Cache          bool `json:"cache,omitempty"`
	TranscodeCache bool `json:"transcode_cache,omitempty"`
}

type ExportResponse struct {
	Source      ListItem              `json:"source"`
	ExportItems map[string]ExportItem `json:"exports"`
}

type Subtitles struct {
	URL string `json:"url"`
}
