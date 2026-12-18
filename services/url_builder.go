package services

import (
	"crypto/sha1"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/torrent-store/links"

	"github.com/urfave/cli"
)

type MyURL struct {
	url.URL
	cached          bool
	transcode       bool
	multibitrate    bool
	transcodeCached bool
}

func (s *MyURL) BuildExportMeta() *ExportMeta {
	return &ExportMeta{
		Cache:          s.cached,
		Transcode:      s.transcode,
		TranscodeCache: s.transcodeCached,
	}
}

type URLBuilder struct {
	sd                *Subdomains
	cm                *CacheMap
	domain            string
	apiSecret         string
	apiKey            string
	apiRole           string
	useSubdomains     bool
	subdomainsK8SPool string
	pathPrefix        string
	vc                *VaultCopies
}

func NewURLBuilder(c *cli.Context, sd *Subdomains, cm *CacheMap, vc *VaultCopies) *URLBuilder {
	return &URLBuilder{
		sd:                sd,
		cm:                cm,
		vc:                vc,
		domain:            c.String(exportDomainFlag),
		apiKey:            c.String(exportApiKeyFlag),
		apiSecret:         c.String(exportApiSecretFlag),
		apiRole:           c.String(exportApiRoleFlag),
		useSubdomains:     c.BoolT(exportUseSubdomainsFlag),
		subdomainsK8SPool: c.String(exportSubdomainsK8SPoolFlag),
		pathPrefix:        c.String(exportPathPrefixFlag),
	}
}

func (s *URLBuilder) Build(r *Resource, i *ListItem, g ParamGetter, et ExportType) (*MyURL, error) {
	bubc := BaseURLBuilder{
		sd:                s.sd,
		cm:                s.cm,
		r:                 r,
		i:                 i,
		g:                 g,
		domain:            s.domain,
		apiKey:            s.apiKey,
		apiSecret:         s.apiSecret,
		apiRole:           s.apiRole,
		useSubdomains:     s.useSubdomains,
		subdomainsK8SPool: s.subdomainsK8SPool,
		pathPrefix:        s.pathPrefix,
		vc:                s.vc,
		et:                et,
	}
	if et == ExportTypeTorrentStat {
		// ?stats=true is a question to link-seeder; the mod would hand it
		// back as a 302 to the source (M8).
		bubc.vc = nil
	}
	switch et {
	case ExportTypeDownload:
		dub := &DownloadURLBuilder{
			BaseURLBuilder: bubc,
		}
		return dub.Build()
	case ExportTypeStream:
		sub := &StreamURLBuilder{
			BaseURLBuilder: bubc,
		}
		return sub.Build()
	case ExportTypeTorrentStat:
		sub := &TorrentStatURLBuilder{
			BaseURLBuilder: bubc,
		}
		return sub.Build()
	case ExportTypeSubtitles:
		sub := &SubtitlesURLBuilder{
			BaseURLBuilder: bubc,
		}
		return sub.Build()
	case ExportTypeMediaProbe:
		sub := &MediaProbeURLBuilder{
			StreamURLBuilder: StreamURLBuilder{
				BaseURLBuilder: bubc,
			},
		}
		return sub.Build()
	}
	return nil, nil
}

type BaseURLBuilder struct {
	sd                *Subdomains
	cm                *CacheMap
	r                 *Resource
	i                 *ListItem
	g                 ParamGetter
	domain            string
	apiSecret         string
	apiKey            string
	apiRole           string
	subdomainsK8SPool string
	useSubdomains     bool
	pathPrefix        string
	vc                *VaultCopies
	et                ExportType
}

type DownloadURLBuilder struct {
	BaseURLBuilder
}

type StreamURLBuilder struct {
	BaseURLBuilder
}

type TorrentStatURLBuilder struct {
	BaseURLBuilder
}

type SubtitlesURLBuilder struct {
	BaseURLBuilder
}

type MediaProbeURLBuilder struct {
	StreamURLBuilder
}

type ServiceType string

const (
	ServiceTypeArchive   ServiceType = "arch"
	ServiceTypeTranscode ServiceType = "hls"
	ServiceTypeVOD       ServiceType = "vod"
	ServiceTypeSRT2VTT   ServiceType = "vtt"
	ServiceTypeVideoInfo ServiceType = "vi"
	ServiceTypeVault     ServiceType = "v"
)

// roleVault is the role Vault's worker signs its tokens with: its reads are
// the ones that fill the copy, never the copy itself.
const roleVault = "vault"

const ServiceSeparator = "~"

func (s *BaseURLBuilder) getApiKey() string {
	if s.g.Query("api-key") != "" {
		return s.g.Query("api-key")
	}
	if s.g.GetHeader("X-Api-Key") != "" {
		return s.g.GetHeader("X-Api-Key")
	}
	if s.apiKey != "" {
		return s.apiKey
	}
	return ""
}

func (s *BaseURLBuilder) getToken() (string, error) {
	if s.g.Query("token") != "" {
		return s.g.Query("token"), nil
	}
	if s.g.GetHeader("X-Token") != "" {
		return s.g.GetHeader("X-Token"), nil
	}
	if s.apiSecret != "" {
		claims := jwt.MapClaims{}
		if s.apiRole != "" {
			claims["role"] = s.apiRole
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		tokenString, err := token.SignedString([]byte(s.apiSecret))
		if err != nil {
			return "", err
		}
		return tokenString, nil
	}
	return "", nil
}

func (s *BaseURLBuilder) getClaims() (jwt.MapClaims, error) {
	tokenString, err := s.getToken()
	if err != nil {
		return nil, err
	}
	return parseToken(tokenString, s.apiSecret)
}

func (s *BaseURLBuilder) getRole() (string, error) {
	claims, err := s.getClaims()
	if err != nil {
		return "", err
	}
	if r, ok := claims["role"].(string); ok {
		return r, nil
	}
	return "", nil
}

func (s *BaseURLBuilder) getUserID() string {
	if s.g.Query("user-id") != "" {
		return s.g.Query("user-id")
	}
	if s.g.GetHeader("X-User-Id") != "" {
		return s.g.GetHeader("X-User-Id")
	}
	return ""
}

func (s *BaseURLBuilder) getRequestID() string {
	if s.g.Query("request-id") != "" {
		return s.g.Query("request-id")
	}
	if s.g.GetHeader("X-Request-Id") != "" {
		return s.g.GetHeader("X-Request-Id")
	}
	return ""
}

func (s *BaseURLBuilder) BuildBaseURL(i *MyURL) (u *MyURL, err error) {
	u = i
	// The link class is read through THP's /link/ route; /torrent/ and
	// /upload/ are never issued for it (R4-3).
	ns := ""
	if links.Is(s.r.ID) {
		ns = "link/"
	}
	u.Path = s.pathPrefix + ns + s.r.ID + "/" + strings.Trim(s.i.PathStr, "/")
	q := u.Query()
	apiKey := s.getApiKey()
	if apiKey != "" {
		q.Add("api-key", apiKey)
	}
	token, err := s.getToken()
	if err != nil {
		return nil, err
	}
	if token != "" {
		q.Add("token", token)
	}
	userID := s.getUserID()
	if userID != "" {
		q.Add("user-id", userID)
	}
	requestID := s.getRequestID()
	if requestID != "" {
		q.Add("request-id", requestID)
	}
	u.RawQuery = q.Encode()
	cached, err := s.cm.Get(u)
	if err != nil {
		return nil, err
	}
	u.cached = cached
	// url-import E3, P3: a link file, or under VAULT_TORRENTS a torrent file,
	// whose copy Vault holds is read through thp's ~v mod (Vault decides: the
	// copy, or the source); an archive gets its ~v in BuildDownloadURL. Added
	// after the ?done probe, so the probe and its CacheMap key stay without the
	// mod; the builders' mods (~vod, ~hls, ~vi, ~vtt) follow it. The name after
	// ~v/ is thp's Content-Disposition name on ?download. A token that does not
	// parse adds nothing: VAULT_URL must never fail an export.
	if s.vc != nil && s.vc.For(s.r.ID) && s.i.Type == ListTypeFile {
		if role, err := s.getRole(); err == nil && role != roleVault && s.vc.Stored(s.r.ID, s.i.PathStr) {
			if strings.Contains(s.i.PathStr, ServiceSeparator) {
				// thp's URL parser carries a "~x:y" segment's extra into the
				// next mod it knows, and ~v would answer 400: such a file is
				// read from the source, as before E3. No path in the line.
				log.WithField("id", s.r.ID).Info(vaultTildeInPath)
			} else {
				u.Path += ServiceSeparator + string(ServiceTypeVault) + "/" + s.GetLastName()
			}
		}
	}
	return
}

func (s *BaseURLBuilder) BuildScheme(i *MyURL) (u *MyURL, err error) {
	u = i
	if s.domain == "" {
		u.Scheme = "http"
		return
	}
	du, err := url.Parse(s.domain)
	if err != nil {
		return nil, err
	}
	u.Scheme = du.Scheme
	return
}

func (s *BaseURLBuilder) BuildDomain(i *MyURL) (u *MyURL, err error) {
	u = i
	if s.domain == "" {
		return u, nil
	}
	du, err := url.Parse(s.domain)
	if err != nil {
		return nil, err
	}
	domain := du.Host
	if s.useSubdomains {
		pool := s.subdomainsK8SPool
		role, err := s.getRole()
		if err != nil {
			return nil, err
		}
		subs, err := s.sd.Get(s.r.ID, pool, role)
		if err != nil {
			return nil, err
		}
		if len(subs) > 0 {
			domain = subs[0] + "." + domain
		}
		if s.et == ExportTypeDownload {
			choice := exportHostHome
			if sub := s.vaultSpread(pool, role); sub != "" {
				domain = sub + "." + du.Host
				choice = exportHostVaultSpread
			}
			exportHostTotal.WithLabelValues(choice).Inc()
		}
	}
	u.Host = domain
	return
}

// vaultSpread is the subdomain a download (a file or ~arch) goes to instead
// of the infohash's home, "" for home. Only for a torrent Vault holds whole:
// whatever node the client lands on, the seeder answers it with a redirect to
// Vault, and the bytes come from S3 through that node's s3-cache. Keyed by
// the token's sessionID, so one session stays on one node; never for Vault's
// own reads, and never fails the export. Vault is asked last: with no
// labelled node left, or without VAULT_TORRENTS, it is not asked at all.
func (s *BaseURLBuilder) vaultSpread(pool, role string) string {
	if role == roleVault {
		return ""
	}
	claims, err := s.getClaims()
	if err != nil {
		return ""
	}
	session, _ := claims["sessionID"].(string)
	if session == "" {
		return ""
	}
	sub, err := s.sd.VaultSpread(s.r.ID, session, pool, role)
	if err != nil || sub == "" || !s.vc.Whole(s.r.ID) {
		return ""
	}
	return sub
}

func (s *BaseURLBuilder) GetLastName() string {
	p := []string{s.r.Name}
	p = append(p, s.i.Path...)
	return p[len(p)-1]
}

// maxSelectedPaths mirrors the torrent-archiver limit for the ?paths=
// selection; a checked folder covers its whole subtree with a single path,
// so real selections stay far below it.
const maxSelectedPaths = 1024

// maxSelectedPathsEncodedLen bounds the percent-encoded byte length the
// selection adds to the signed download URL. Edge proxies (ingress-nginx et
// al.) reject request lines past ~8k, so a valid export must never mint a
// URL the edge would then refuse; this is the effective selection bound.
const maxSelectedPathsEncodedLen = 6000

// getSelectedPaths validates the repeated ?paths= query values (a partial
// archive selection) against the resource manifest and the exported item,
// returning them sorted and normalized to torrent-rooted form without
// leading slash — the shape torrent-archiver matches metainfo paths
// against. Sorting makes the selection a set so the signed URL (and the
// archiver ETag behind it) doesn't depend on client ordering.
//
// Error texts deliberately carry the errorHandler mapping substrings
// ("failed to parse" → 400, "not found" → 404): these are client-input
// errors and must not surface as 5xx.
func (s *DownloadURLBuilder) getSelectedPaths() ([]string, error) {
	values := s.g.QueryArray("paths")
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > maxSelectedPaths {
		return nil, errors.Errorf("failed to parse paths, should be less than %d", maxSelectedPaths)
	}
	filePaths := make([]string, len(s.r.Files))
	for n, f := range s.r.Files {
		filePaths[n] = strings.Join(f.Path, "/")
	}
	base := strings.Trim(s.i.PathStr, "/")
	var res []string
	encodedLen := 0
	for _, v := range values {
		if strings.ContainsRune(v, 0) {
			return nil, errors.Errorf("failed to parse paths, NUL byte in %q", v)
		}
		p := strings.Trim(v, "/")
		if p == "" {
			continue
		}
		if base != "" && p != base && !strings.HasPrefix(p, base+"/") {
			return nil, errors.Errorf("failed to parse paths, %q is outside of exported directory %q", v, s.i.PathStr)
		}
		matched := false
		prefix := p + "/"
		for _, fp := range filePaths {
			if fp == p || strings.HasPrefix(fp, prefix) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, errors.Errorf("path %q not found in resource", v)
		}
		encodedLen += len(url.QueryEscape(p)) + len("&paths=")
		if encodedLen > maxSelectedPathsEncodedLen {
			return nil, errors.Errorf("failed to parse paths, encoded length should be less than %d", maxSelectedPathsEncodedLen)
		}
		res = append(res, p)
	}
	sort.Strings(res)
	return slices.Compact(res), nil
}

func (s *DownloadURLBuilder) BuildDownloadURL(i *MyURL) (u *MyURL, err error) {
	u = i
	l := s.GetLastName()
	q := u.Query()
	if s.i.Type == ListTypeDirectory {
		// The extension picks the archive format inside torrent-archiver;
		// zip stays the default so existing API consumers are unaffected.
		if s.g.Query("archive-format") == "tar" {
			l += ".tar"
		} else {
			l += ".zip"
		}
		// Owner 18.12: the archive of a torrent Vault holds whole goes
		// "<dir>~v~arch/": torrent-archiver sees X-Path = X-Origin-Path + "~v"
		// and reads each file through ~v. The file rule otherwise: not for
		// Vault's own reads, never a failed export, after the ?done probe.
		// Not with "~" in the path either, only to keep that rule one rule:
		// the archiver reads a file whose path has "~" without ~v, and under
		// such a directory that is every file. A file the mod passes back
		// (no copy, Vault's PG down) thp fetches from itself as an external
		// request: limiter slots and the viewer's bucket (P3 contract, r3).
		if role, err := s.getRole(); err == nil && role != roleVault && s.vc.Whole(s.r.ID) {
			if strings.Contains(s.i.PathStr, ServiceSeparator) {
				log.WithField("id", s.r.ID).Info(vaultTildeInPath)
			} else {
				u.Path += ServiceSeparator + string(ServiceTypeVault)
			}
		}
		u.Path += ServiceSeparator + string(ServiceTypeArchive) + "/" + l
		paths, perr := s.getSelectedPaths()
		if perr != nil {
			return nil, perr
		}
		for _, p := range paths {
			q.Add("paths", p)
		}
	}
	q.Add("download", "true")
	u.RawQuery = q.Encode()
	return
}

func (s *DownloadURLBuilder) Build() (u *MyURL, err error) {
	u = &MyURL{}
	u, err = s.BuildScheme(u)
	if err != nil {
		return
	}
	u, err = s.BuildDomain(u)
	if err != nil {
		return
	}
	u, err = s.BuildBaseURL(u)
	if err != nil {
		return
	}
	u, err = s.BuildDownloadURL(u)
	if err != nil {
		return
	}
	return
}

func (s *StreamURLBuilder) Build() (u *MyURL, err error) {
	u = &MyURL{}
	u, err = s.BuildScheme(u)
	if err != nil {
		return
	}
	u, err = s.BuildDomain(u)
	if err != nil {
		return
	}
	u, err = s.BuildBaseURL(u)
	if err != nil {
		return
	}
	u, err = s.BuildStreamURL(u, "/index.m3u8")
	if err != nil {
		return
	}
	return
}

func (s *StreamURLBuilder) BuildTranscodeURL(i *MyURL, suffix string) (u *MyURL, err error) {
	u = i
	u.Path += ServiceSeparator + string(ServiceTypeTranscode) + suffix
	u.transcode = true
	// No cache probe: content-transcoder has had no pre-transcoded output
	// since its session API (76cc495, 2026-03) — ?done=true on ~hls has
	// answered 404 ever since, ~12k times a day for nothing, and reviving
	// that route briefly turned the answer into a 200 that every player
	// read as "cached" (2026-09-18). transcode_cache stays false.
	u.transcodeCached = false
	return u, nil
}

func (s *StreamURLBuilder) BuildVODURL(i *MyURL, suffix string) (u *MyURL) {
	u = i
	u.Path += ServiceSeparator + string(ServiceTypeVOD) + "/hls/" + fmt.Sprintf("%x", sha1.Sum([]byte(s.r.ID+s.i.ID))) + suffix
	return u
}

func (s *StreamURLBuilder) BuildVideoStreamURL(i *MyURL, suffix string) (u *MyURL, err error) {
	u = i
	if shouldTranscode(s.i.Ext) {
		u, err = s.BuildTranscodeURL(i, suffix)
		return
	} else {
		u = s.BuildVODURL(i, suffix)
	}
	return
}

func (s *StreamURLBuilder) BuildAudioStreamURL(i *MyURL, suffix string) (u *MyURL, err error) {
	u = i
	if shouldTranscode(s.i.Ext) {
		u, err = s.BuildTranscodeURL(i, suffix)
		return
	}
	return
}

func (s *StreamURLBuilder) BuildSRT2VTTURL(i *MyURL) (u *MyURL) {
	u = i
	name := s.GetLastName()
	l := strings.TrimSuffix(name, filepath.Ext(name)) + ".vtt"
	u.Path += ServiceSeparator + string(ServiceTypeSRT2VTT) + "/" + l
	return u
}

// vttConvertibleExts are the text-subtitle formats srt2vtt can turn into
// WebVTT. It sniffs SSA/ASS by content rather than by extension, so the only
// thing gating them here is this list. Bitmap subtitles (sub/idx, sup) get no
// stream URL at all. web-ui keeps the same list for user-uploaded subtitles.
var vttConvertibleExts = map[string]struct{}{
	"srt": {},
	"ass": {},
	"ssa": {},
}

func (s *StreamURLBuilder) BuildSubtitleStreamURL(i *MyURL) (u *MyURL, err error) {
	if _, ok := vttConvertibleExts[s.i.Ext]; ok {
		u = s.BuildSRT2VTTURL(i)
		return
	}
	// Already WebVTT: hand out the file itself rather than routing it through
	// a converter that has nothing to convert. Returning no URL at all is not
	// an option — callers treat a recognised subtitle as always having one,
	// and the nil crashed both the stream export and the track builder.
	if s.i.Ext == "vtt" {
		u = i
	}
	return
}

func (s *StreamURLBuilder) BuildStreamURL(i *MyURL, suffix string) (u *MyURL, err error) {
	u = i
	switch s.i.MediaFormat {
	case Video:
		return s.BuildVideoStreamURL(u, suffix)
	case Audio:
		return s.BuildAudioStreamURL(u, suffix)
	case Subtitle:
		return s.BuildSubtitleStreamURL(u)
	}
	return
}

func (s *TorrentStatURLBuilder) BuildStatURL(i *MyURL) *MyURL {
	u := i
	q := u.Query()
	if !i.cached {
		q.Add("stats", "true")
	} else {
		return &MyURL{}
	}
	u.RawQuery = q.Encode()
	return u
}

func (s *TorrentStatURLBuilder) Build() (u *MyURL, err error) {
	u = &MyURL{}
	u, err = s.BuildScheme(u)
	if err != nil {
		return
	}
	u, err = s.BuildDomain(u)
	if err != nil {
		return
	}
	u, err = s.BuildBaseURL(u)
	if err != nil {
		return
	}
	if u.cached {
		return nil, nil
	}
	u = s.BuildStatURL(u)
	return
}

func (s *SubtitlesURLBuilder) BuildSubtitlesURL(i *MyURL) (u *MyURL) {
	u = i
	u.Path += ServiceSeparator + string(ServiceTypeVideoInfo) + "/subtitles.json"

	q := u.Query()
	if s.g.Query("imdb-id") != "" {
		q.Add("imdb-id", s.g.Query("imdb-id"))
	}
	u.RawQuery = q.Encode()
	return u
}

func (s *SubtitlesURLBuilder) Build() (u *MyURL, err error) {
	u = &MyURL{}
	u, err = s.BuildScheme(u)
	if err != nil {
		return
	}
	u, err = s.BuildDomain(u)
	if err != nil {
		return
	}
	u, err = s.BuildBaseURL(u)
	if err != nil {
		return
	}
	u = s.BuildSubtitlesURL(u)
	return
}

func (s *MediaProbeURLBuilder) Build() (u *MyURL, err error) {
	u = &MyURL{}
	u, err = s.BuildScheme(u)
	if err != nil {
		return
	}
	u, err = s.BuildDomain(u)
	if err != nil {
		return
	}
	u, err = s.BuildBaseURL(u)
	if err != nil {
		return
	}
	u, err = s.BuildStreamURL(u, "/index.json")
	if err != nil {
		return
	}
	if !u.transcode {
		return nil, nil
	}
	return
}
