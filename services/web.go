package services

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/pkg/errors"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"

	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
	"github.com/webtor-io/lazymap"
	"github.com/webtor-io/rest-api/docs"
	"github.com/webtor-io/rest-api/services/uploads"
	"github.com/webtor-io/torrent-store/links"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// @title           Webtor API
// @version         0.1
// @description     Simple API to communicate with Webtor service.

// @contact.name   Webtor Support
// @contact.url    https://webtor.io/support
// @contact.email  support@webtor.io

// @securityDefinitions.apikey ApiKeyHeader
// @in   header
// @name X-Api-Key
// @description Optional API key. It is not validated by this API itself, it is embedded as api-key into the signed export/speedtest URLs and validated by the upstream services that serve them.

// @securityDefinitions.apikey ApiKeyQuery
// @in   query
// @name api-key
// @description Optional API key passed as a query parameter. Same semantics as X-Api-Key header (query value takes precedence).

const (
	webHostFlag = "host"
	webPortFlag = "port"
)

type Web struct {
	host string
	port int
	ln   net.Listener
	rm   *ResourceMap
	c    *List
	e    *Export
	st   *SpeedTest
	// secret verifies X-Token (EXPORT_API_SECRET): who calls is read from it.
	secret string
	// vl caps the tracker checks (Verify) of a known private magnet per uid.
	vl *verifyLimiter
	// links opens a web address posted to /resource/; nil: links are off.
	links *Links
}

func NewWeb(c *cli.Context, rm *ResourceMap, co *List, ex *Export, st *SpeedTest, lk *Links) *Web {
	return &Web{
		host:   c.String(webHostFlag),
		port:   c.Int(webPortFlag),
		rm:     rm,
		c:      co,
		e:      ex,
		st:     st,
		secret: c.String(exportApiSecretFlag),
		vl:     newVerifyLimiter(),
		links:  lk,
	}
}

func RegisterWebFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   webHostFlag,
			Usage:  "listening host",
			Value:  "",
			EnvVar: "WEB_HOST",
		},
		cli.IntFlag{
			Name:   webPortFlag,
			Usage:  "http listening port",
			Value:  8080,
			EnvVar: "WEB_PORT",
		},
	)
}

// maxResourceBody caps the POST /resource/ body. torrent-store takes at most
// torrentStoreMaxMsgSize per message, the .torrent included, so a larger body
// can never be stored. Read whole, it only cost memory before the push
// failed: parsing a .torrent allocates several times its size.
const maxResourceBody = torrentStoreMaxMsgSize

var errBodyTooLarge = &apiError{
	Status: http.StatusRequestEntityTooLarge,
	Msg:    fmt.Sprintf("request body too large: at most %d bytes", maxResourceBody),
}

// @Summary Stores resource
// @Description Receives torrent or magnet-uri in request body.
// @Description A body over 50 MiB is refused with 413.
// @Description If magnet-uri provided instead of torrent, then it tries to fetch torrent from BitTorrent network (timeout 3 minutes).
// @Description A magnet-uri without tr= trackers that resolves to a private (BEP 27) torrent not stored yet is refused with 422 private_magnet: such a torrent only works through trackers, so upload its .torrent file or add your tracker to the magnet.
// @Description A private torrent is answered with "private": true and without its trackers. Who calls is read from the signed X-Token header only.
// @Description A private .torrent or magnet is stored for the caller; torrent-store's refusal is a 422 with code private_needs_account, private_unavailable, private_no_tracker or private_too_many_trackers.
// @Description A magnet with tr= for a stored private torrent goes through when the caller has a record of it. Otherwise its trackers are checked: accepted stores it for the caller and answers "verified": "accepted"; refused is 422 private_tracker_refused with the tracker's reason; invalid is 422 private_no_tracker; an unavailable check is 503 private_verify_unavailable with Retry-After. Checks are limited per user: 429 with Retry-After.
// @Description An infohash or a magnet without tr= of a stored private torrent is answered as GET /resource/{resource_id}: 403 private_torrent (reason sign_in, no_record or token_in_query) or 403 private_unavailable.
// @Description A private torrent is answered 503 when torrent-store cannot decide: with code store_outdated if it predates private records, without code if it is unavailable.
// @Description The body may also be the web address (http:// or https://) of a page with a torrent or of a .torrent file, when links are on (LINK_DOORS and MAGNET2TORRENT_SERVICE_HOST are set). The answer is the same ResourceResponse as for the torrent.
// @Description When the caller's door is also in LINK_MEDIA_DOORS, the body may be the direct address of a video or audio file. The answer is a ResourceResponse with link {kind, host, fp, fph, secure, strong} and without magnet_uri.
// @Description The body link:<resource_id> of such a file probes its source again and answers the ID of the version the source serves now: a new ID when the file changed, the same one when it did not.
// @Description Refusals carry ErrorResponse.code. 422: link_none, link_listing, link_several (with candidates [{name, size, infohash}]: repeat with ?pick=<infohash> and the same body), link_protected, link_refused, link_timeout, link_local, link_file (a file, while the caller's door takes no media), link_cloud, link_platform, link_signed, link_norange, link_type, link_changed (on link:<resource_id> it is link_norange: the source changed the file under the same size and version), link_gone (on link:<resource_id>: no such link, or the source no longer serves the file), link_own (a file this service itself serves). 403: link_blocked, link_door (links are off on this server or for the host of the source). 429: link_rate and link_busy, with Retry-After. 408: the client went away. 503: magnet2torrent is unavailable.
// @Description When the caller's door is in LINK_MEDIA_DOORS and link-resolver and a platform list are set (LINK_RESOLVER_SERVICE_HOST, LINK_PLATFORMS_FILE), the address of a public post of a listed platform opens its clip: a ResourceResponse with link.kind clip and link.host the host of the post. A post without a clip is read as any other page, except that a post with no torrent either is link_clip_none, not link_none.
// @Description A post with several clips is 422 link_several with candidates [{name, size: 0, infohash: "", pick, duration}]: repeat with ?pick=<pick> and the same body. A torrent candidate has pick = infohash.
// @Description Clip refusals: 422 link_clip_unavailable (removed, private, behind a sign-in or closed to this service), link_clip_private (a post of a private channel or group), link_clip_none (no video in the post can be opened: it has none, the address is a channel or profile rather than a post, or the site shows the video only in its app), link_clip_noformat (no single file to play), link_clip_broken (the site's clips cannot be read now), link_norange, link_signed, link_local, link_timeout; 429 link_busy with Retry-After; 503 when link-resolver is unavailable.
// @Description link:<resource_id> of a clip reads its post again: link_gone when the clip is no longer there, link_platform when clips of its site are off, link_clip_private when its post is now in a private channel or group.
// @Param resource body string true "resource" example("magnet:?xt=urn:btih:08ada5a7a6183aae1e09d831df6748d566095a10&dn=Sintel&tr=udp%3A%2F%2Ftracker.leechers-paradise.org%3A6969&tr=udp%3A%2F%2Ftracker.coppersurfer.tk%3A6969&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337&tr=udp%3A%2F%2Fexplodie.org%3A6969&tr=udp%3A%2F%2Ftracker.empire-js.us%3A1337&tr=wss%3A%2F%2Ftracker.btorrent.xyz&tr=wss%3A%2F%2Ftracker.openwebtorrent.com&tr=wss%3A%2F%2Ftracker.fastcast.nz&ws=https%3A%2F%2Fwebtorrent.io%2Ftorrents%2F")
// @Param pick query string false "infohash of the torrent, or the number of the clip (0–19), to open when a page or post has several (link_several)"
// @Schemes
// @Tags   resource
// @Accept */*
// @Produce json
// @Success 200 {object} ResourceResponse
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 408 {object} ErrorResponse
// @Failure 413 {object} ErrorResponse
// @Failure 422 {object} ErrorResponse
// @Failure 429 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Failure 503 {object} ErrorResponse
// @Router /resource/ [post]
func (s *Web) postResource(g *gin.Context) {
	// A declared length over the cap is refused unread; MaxBytesReader
	// catches a body without one (chunked).
	if g.Request.ContentLength > maxResourceBody {
		g.Error(errBodyTooLarge)
		return
	}
	b := http.MaxBytesReader(g.Writer, g.Request.Body, maxResourceBody)
	defer b.Close()
	bb, err := io.ReadAll(b)
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		g.Error(errBodyTooLarge)
		return
	} else if err != nil {
		g.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	cl := readClaims(g, s.secret)
	if s.links != nil && isLinkBody(bb) {
		s.postLink(g, string(bytes.TrimSpace(bb)), cl)
		return
	}
	r, err := s.rm.parse(bb)
	if err != nil {
		g.Error(err)
		return
	}
	var rr *ResourceResponse
	if r.Type == ResourceTypeSha1 && links.Is(r.ID) {
		// Read as GET reads it, never Touched or Pulled: the store refuses a
		// torrent Pull of a link ID (link_class).
		rr, err = s.manifestResponse(g, r.ID)
	} else {
		rr, err = s.storeParsed(g, r, bb, cl)
	}
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, rr)
}

// storeParsed stores r, parsed from b, for the caller and returns what
// POST /resource/ answers: a body posted as is, or the .torrent or magnet a
// web address led to.
func (s *Web) storeParsed(g *gin.Context, r *Resource, b []byte, cl callerClaims) (*ResourceResponse, error) {
	ctx := g.Request.Context()
	u := cl.uploader()
	res, resolved := r, false
	var err error
	if r.Type == ResourceTypeTorrent && r.Private {
		// Pushed here, with this caller, on every upload: the record is
		// theirs, and the resource cache is shared between callers. The
		// answer is the parsed torrent, stripped of its trackers.
		if _, err := s.rm.pushPrivate(ctx, b, u); err != nil {
			return nil, err
		}
	} else if res, resolved, err = s.rm.getParsedAs(ctx, r, b, u); err != nil {
		return nil, err
	}
	// A private torrent this request pushed, as a .torrent or a magnet it
	// resolved, was pushed for this caller. Any other is read from a stored
	// upload and is answered only after a decision: a magnet with tr= is
	// checked as a known private magnet, an infohash or a bare magnet goes
	// by the access rule.
	verified := ""
	if !resolved && res.Private && r.Type != ResourceTypeTorrent {
		if r.Type == ResourceTypeMagnet && !bareMagnet(r, b) {
			verified, err = s.knownPrivateMagnet(g, res, b, cl)
		} else {
			_, err = s.privateAllowed(g, res, routePost)
		}
		if err != nil {
			return nil, err
		}
	}
	rr := &ResourceResponse{
		ID:        res.ID,
		Name:      res.Name,
		MagnetURI: res.MagnetURI,
		Private:   res.Private,
		Verified:  verified,
	}
	s.fillResourceStructure(rr, res)
	return rr, nil
}

// @Summary Returns resource
// @Description Receives resource id and returns resource.
// @Description A private (BEP 27) torrent ("private": true) is answered only to a signed-in caller with a record of it; who calls is read from the signed X-Token header only.
// @Description Otherwise 403 with code private_torrent and reason sign_in, no_record or token_in_query (a token in the token query parameter), or 403 private_unavailable.
// @Description A private torrent is answered 503 when torrent-store cannot decide: with code store_outdated if it predates private records, without code if it is unavailable.
// @Description A web link resource (an ID starting with a71016d62482) has no magnet_uri and carries link {kind, host, fp, fph, secure, strong}; its .torrent is 404. When the host of its source is denied on the server (LINK_DENY_HOSTS), it is 403 with code link_door.
// @Schemes
// @Param resource_id path string true "resource_id" example("08ada5a7a6183aae1e09d831df6748d566095a10")
// @Tags  resource
// @Accept */*
// @Produce json
// @Success 200 {object} ResourceResponse
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Failure 503 {object} ErrorResponse
// @Router /resource/{resource_id} [get]
func (s *Web) getResource(g *gin.Context) {
	id := g.Param("resource_id")
	if strings.HasSuffix(id, ".torrent") {
		s.getTorrent(g)
		return
	}
	rr, err := s.manifestResponse(g, strings.ToLower(id))
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, rr)
}

// manifestResponse is what GET /resource/<id> answers, read from the
// lightweight manifest (Files RPC) instead of pulling and parsing the whole
// .torrent: only id/name/structure are needed. The magnet is synthesized from
// the infohash — the torrent is already in the store, so a trackerless magnet
// resolves fine for webtor. An upload and a web link have no magnet: there is
// no swarm to resolve them from.
func (s *Web) manifestResponse(g *gin.Context, id string) (*ResourceResponse, error) {
	r, err := s.rm.GetManifest(g.Request.Context(), id)
	if err != nil {
		return nil, err
	}
	if _, err := s.privateAllowed(g, r, routeResource); err != nil {
		return nil, err
	}
	rr := &ResourceResponse{
		ID:       r.ID,
		Name:     r.Name,
		Private:  r.Private,
		Reserved: r.Reserved,
		Link:     r.Link,
	}
	if !uploads.HomeHosted(r.ID) && !links.Is(r.ID) {
		rr.MagnetURI = magnetFromInfoHash(r.ID, r.Name)
	}
	s.fillResourceStructure(rr, r)
	return rr, nil
}

// fillResourceStructure sets MultiFile and, for single-file-mode torrents
// (one file at the torrent root), the single File item — so clients can
// render that common case without a /list round-trip.
func (s *Web) fillResourceStructure(rr *ResourceResponse, r *Resource) {
	rr.FilesCount = len(r.Files)
	for i := range r.Files {
		rr.Size += r.Files[i].Size
	}
	if len(r.Files) == 1 && len(r.Files[0].Path) == 1 {
		it := s.c.buildFile(r.Files[0], 0)
		rr.File = &it
		return
	}
	rr.MultiFile = true
}

// magnetFromInfoHash builds a minimal magnet URI from an infohash (and
// optional display name). The announce list is intentionally omitted —
// webtor resolves by infohash against the store, so listing/embed paths
// don't need trackers. xt stays first so the prefix matches the configured
// demo magnet (demo detection relies on a prefix match).
func magnetFromInfoHash(id, name string) string {
	m := "magnet:?xt=urn:btih:" + id
	if name != "" {
		m += "&dn=" + url.QueryEscape(name)
	}
	return m
}

// errLinkNoTorrent answers the .torrent of a web link ID, unread: the store
// would refuse a torrent Pull of it with a 403 that says nothing.
var errLinkNoTorrent = &apiError{Status: http.StatusNotFound, Msg: "a web link has no .torrent file"}

// @Summary Returns torrent for resource
// @Description Receives id and returns torrent file (binary, Content-Type application/x-bittorrent) for resource.
// @Description The .torrent of a private (BEP 27) torrent is served to internal callers only: 403 with code private_torrent_file.
// @Schemes
// @Param resource_id path string true "resource_id" example("08ada5a7a6183aae1e09d831df6748d566095a10")
// @Tags  resource
// @Accept */*
// @Produce application/x-bittorrent
// @Success 200 {file} binary "torrent file"
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /resource/{resource_id}.torrent [get]
func (s *Web) getTorrent(g *gin.Context) {
	id := g.Param("resource_id")
	id = strings.TrimSuffix(id, ".torrent")
	if links.Is(strings.ToLower(id)) {
		g.Error(errLinkNoTorrent)
		return
	}
	r, err := s.rm.Get(g.Request.Context(), []byte(id))
	if err != nil {
		g.Error(err)
		return
	}
	if _, err := s.privateAllowed(g, r, routeTorrent); err != nil {
		g.Error(err)
		return
	}
	g.Data(http.StatusOK, "application/x-bittorrent", r.Torrent)
}

// @Summary Lists resource
// @Description Lists files and directories of specific resource.
// @Description All ids in response can be used for export.
// @Description A private (BEP 27) torrent ("private": true) is answered only to a signed-in caller with a record of it; who calls is read from the signed X-Token header only.
// @Description Otherwise 403 with code private_torrent and reason sign_in, no_record or token_in_query (a token in the token query parameter), or 403 private_unavailable.
// @Description A private torrent is answered 503 when torrent-store cannot decide: with code store_outdated if it predates private records, without code if it is unavailable.
// @Param resource_id path  string true  "resource_id" example("08ada5a7a6183aae1e09d831df6748d566095a10")
// @Param path        query string false "path"
// @Param limit       query int    false "limit"
// @Param offset      query int    false "offset"
// @Param output      query string false "output" Enums(list, tree)
// @Param sort        query string false "sort order; if omitted, items are returned in the torrent's original file order" Enums(name, size)
// @Schemes
// @Tags   list
// @Accept */*
// @Produce json
// @Success 200 {object} ListResponse
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Failure 503 {object} ErrorResponse
// @Router /resource/{resource_id}/list [get]
func (s *Web) getList(g *gin.Context) {
	args, err := ListGetArgsFromParams(g)
	if err != nil {
		g.Error(err)
		return
	}
	id := strings.ToLower(g.Param("resource_id"))
	r, err := s.rm.GetManifest(g.Request.Context(), id)
	if err != nil {
		g.Error(err)
		return
	}
	if _, err := s.privateAllowed(g, r, routeList); err != nil {
		g.Error(err)
		return
	}
	args.Ctx = g.Request.Context()
	cr, err := s.c.Get(r, args)
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, cr)
}

// @Summary Exports resource content
// @Description Provides url for exporting resource content. content_id is
// @Description either the SHA1 of the file's path (returned by /list) or
// @Description the file's index in the torrent's natural file order
// @Description (matches the fileIdx convention used by Stremio addons).
// @Description A private (BEP 27) torrent ("private": true) is answered only to a signed-in caller with a record of it; who calls is read from the signed X-Token header only.
// @Description Otherwise 403 with code private_torrent and reason sign_in, no_record or token_in_query (a token in the token query parameter), or 403 private_unavailable.
// @Description A private torrent is answered 503 when torrent-store cannot decide: with code store_outdated if it predates private records, without code if it is unavailable.
// @Description The export urls of a private torrent carry a token re-signed to the resource and the caller, valid for at most 24 hours.
// @Param resource_id path  string true  "resource_id" example("08ada5a7a6183aae1e09d831df6748d566095a10")
// @Param content_id  path  string true  "content_id"  example("ca2453df3e7691c28934eebed5a253ee0aabd29f")
// @Param types query string false "comma-separated list of export types to generate; allowed values: download, stream, torrent_client_stat, subtitles, media_probe; if omitted or empty, all types are exported; an unknown value yields 400" example("download,stream")
// @Param api-key query string false "API key embedded into the generated export URLs; falls back to X-Api-Key header, then to the server-configured key"
// @Param X-Api-Key header string false "API key embedded into the generated export URLs (used if api-key query parameter is absent)"
// @Param token query string false "JWT embedded into the generated export URLs; falls back to X-Token header; if neither is provided, the server signs its own token with the configured role; the token's role claim selects the download subdomains"
// @Param X-Token header string false "JWT embedded into the generated export URLs (used if token query parameter is absent)"
// @Param user-id query string false "opaque user identifier propagated into the generated export URLs; falls back to X-User-Id header"
// @Param X-User-Id header string false "opaque user identifier propagated into the generated export URLs (used if user-id query parameter is absent)"
// @Param request-id query string false "request correlation identifier propagated into the generated export URLs; falls back to X-Request-Id header"
// @Param X-Request-Id header string false "request correlation identifier propagated into the generated export URLs (used if request-id query parameter is absent)"
// @Param imdb-id query string false "IMDB identifier forwarded into the subtitles export URL (subtitles type only)"
// @Param archive-format query string false "archive format for directory downloads" Enums(zip, tar) default(zip)
// @Param paths query []string false "limit a directory archive to the selected file/folder paths (repeatable); each path must exist in the torrent and be inside the exported directory; at most 1024 paths and about 6000 percent-encoded bytes in total" collectionFormat(multi)
// @Schemes
// @Tags export
// @Accept */*
// @Produce json
// @Success 200 {object} ExportResponse
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Failure 503 {object} ErrorResponse
// @Router /resource/{resource_id}/export/{content_id} [get]
func (s *Web) getExport(g *gin.Context) {
	args, err := ExportGetArgsFromParams(g)
	if err != nil {
		g.Error(err)
		return
	}
	contentID := strings.ToLower(g.Param("content_id"))
	resourceID := strings.ToLower(g.Param("resource_id"))
	// The manifest (ID, Name, Files) is all export needs; Get pulled and
	// parsed the whole .torrent — 21 MB for a 184k-file dump, over the 10 s
	// store timeout, which is where the 504s on export came from.
	r, err := s.rm.GetManifest(g.Request.Context(), resourceID)
	if err != nil {
		g.Error(err)
		return
	}
	pg, err := s.privateAllowed(g, r, routeExport)
	if err != nil {
		g.Error(err)
		return
	}

	var item *ListItem
	if idx, ierr := strconv.Atoi(contentID); ierr == nil {
		// content_id is a file index into the torrent's natural file order.
		// Lets clients (Stremio addon) skip the /list round-trip when they
		// already know which file in the torrent they want.
		if idx < 0 || idx >= len(r.Files) {
			g.Error(errors.Errorf("file idx %d out of range (resource has %d files)", idx, len(r.Files)))
			return
		}
		it := s.c.buildFile(r.Files[idx], idx)
		item = &it
	} else if sha1R.Match([]byte(contentID)) {
		if it, ok := s.c.FindByID(r, contentID); ok {
			item = it
		}
	} else {
		g.Error(errors.Errorf("failed to parse content id %v", contentID))
		return
	}

	if item == nil {
		g.Error(errors.Errorf("content with id %v not found", contentID))
		return
	}
	res, err := s.e.Get(r, item, args, pg)
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, res)
}

// recoverToLog is the panic recovery for the router. gin.Default's recovery
// writes to stderr only, outside logrus: the 2026-09-18 /list panic answered
// ~19k empty 500s a day for 19 hours while rest-api's own error count (the
// one the monitoring reads) went DOWN, and the fault was found from the
// consumer's side. A panic is an error like any other and is logged as one,
// with the request that triggered it and the stack.
func recoverToLog(c *gin.Context, recovered any) {
	logPanic(c, recovered, debug.Stack())
	c.AbortWithStatus(http.StatusInternalServerError)
}

// logPanic reports a panic to logrus and to panics_total (RestAPIPanics
// reads it). A panic in a lazymap loader never reaches recoverToLog: lazymap
// returns it as a *lazymap.PanicError, and errorHandler reports it here.
func logPanic(c *gin.Context, value any, stack []byte) {
	log.WithFields(log.Fields{
		"method": c.Request.Method,
		"path":   c.Request.URL.Path,
		"query":  c.Request.URL.RawQuery,
		"panic":  fmt.Sprint(value),
		"stack":  string(stack),
	}).Error("panic recovered")
	panicsTotal.WithLabelValues(routeLabel(c)).Inc()
}

// skipAccessLog keeps /internal/ requests out of the access log: their path
// carries a uid. They are still counted by route in httpMetrics, and their
// errors are logged.
func skipAccessLog(c *gin.Context) bool {
	return strings.HasPrefix(c.Request.URL.Path, "/internal/")
}

// newRouter is the middleware stack without routes, shared with tests so the
// ordering they exercise is the one production runs: metrics wrap recovery
// (see httpMetrics for why), the error handler sits inside both.
func newRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{Skip: skipAccessLog}), httpMetrics(), gin.CustomRecovery(recoverToLog))
	r.UseRawPath = true
	return r
}

func (s *Web) errorHandler(c *gin.Context) {
	c.Next()
	if len(c.Errors) == 0 {
		return
	}
	err := c.Errors[0]
	var pe *lazymap.PanicError
	if errors.As(err.Err, &pe) {
		// A bug, whatever its text says: a panic value containing "not
		// found" must not become a 404, and neither it nor the stack goes
		// to the client.
		logPanic(c, pe.Value, pe.Stack)
		c.PureJSON(http.StatusInternalServerError, &ErrorResponse{Error: http.StatusText(http.StatusInternalServerError)})
		return
	}
	if clientGone(c.Request.Context(), err.Err) {
		// Nobody reads the answer. Before 2026-12-07 these fell through
		// errorStatus to 500: up to 41 an hour on GET /resource/:resource_id,
		// viewers closing a resource page while web-ui asked for it, counted
		// as our failures.
		log.WithError(err.Err).WithField("route", c.FullPath()).Info("client closed request")
		c.AbortWithStatus(statusClientClosedRequest)
		return
	}
	var ae *apiError
	if errors.As(err.Err, &ae) {
		// By type and ahead of the keyword match below, which a wrapping
		// message could steer: clients tell these cases apart by status and
		// code. Below 500 the client sent something that cannot work: warn.
		if ae.RetryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(ae.RetryAfter))
		}
		if ae.Status < http.StatusInternalServerError {
			log.Warn(err)
		} else {
			log.Error(err)
		}
		c.PureJSON(ae.Status, &ErrorResponse{Error: ae.Msg, Code: ae.Code, Reason: ae.Reason, Candidates: ae.Candidates})
		return
	}
	log.Error(err)
	c.PureJSON(errorStatus(err.Err), &ErrorResponse{Error: err.Error()})
}

// statusClientClosedRequest is nginx's status for a request its client left
// before the answer, as web-ui and the ingress record it.
const statusClientClosedRequest = 499

// clientGone says the request failed because its client left: the request's
// context is done and the error is a cancellation, Go's or the gRPC status an
// upstream call turned it into (torrent-store's Files, magnet2torrent). A
// cancellation while the client is still there is ours and stays a 500, and
// any other error of a client that left keeps its own status.
func clientGone(client context.Context, err error) bool {
	return client.Err() != nil && (errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled)
}

// errorStatus is the status errorHandler answers err with.
func errorStatus(err error) int {
	var pe *lazymap.PanicError
	var ae *apiError
	switch msg := err.Error(); {
	case errors.As(err, &pe):
		return http.StatusInternalServerError
	case errors.As(err, &ae):
		return ae.Status
	case strings.Contains(msg, "failed to parse"):
		return http.StatusBadRequest
	case strings.Contains(msg, "forbidden"):
		return http.StatusForbidden
	case strings.Contains(msg, "not found"):
		return http.StatusNotFound
	case strings.Contains(msg, "timeout"):
		return http.StatusRequestTimeout
	case strings.Contains(msg, "deadline exceeded"):
		// Upstream ran out of time, not the client — 504, so consumers
		// (RapidAPI et al.) can tell a transient dependency stall from a bug
		// on our side and retry instead of filing a bug report.
		return http.StatusGatewayTimeout
	}
	return http.StatusInternalServerError
}

func (s *Web) Serve() error {
	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	ln, err := net.Listen("tcp", addr)
	s.ln = ln
	if err != nil {
		return errors.Wrap(err, "Failed to web listen to tcp connection")
	}
	r := newRouter()
	r.Use(s.errorHandler)
	s.routes(r)

	docs.SwaggerInfo.BasePath = "/"
	log.Infof("serving Web at %v", addr)
	return http.Serve(s.ln, r)
}

// routes registers every route Serve serves; tests run them behind the same
// middleware.
func (s *Web) routes(r *gin.Engine) {
	rg := r.Group("/resource")
	{
		rg.POST("/", s.postResource)
		rg.GET("/:resource_id", s.getResource)
		rg.GET("/:resource_id/list", s.getList)
		rg.GET("/:resource_id/export/:content_id", s.getExport)
	}
	ig := r.Group("/internal/private-trackers")
	{
		ig.GET("/:uid", s.listPrivateTrackers)
		ig.DELETE("/:uid", s.deletePrivateTrackers)
	}
	ug := r.Group("/internal/uploads")
	{
		ug.POST("/token", s.postUploadToken)
		ug.PUT("/:id", s.putUpload)
		ug.DELETE("/:id", s.deleteUpload)
	}
	if s.st != nil {
		r.GET("/speedtest", s.getSpeedtest)
	}
	r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
}

// @Summary Returns speed test urls
// @Description Returns urls for measuring download speed. Each url points to a /speedtest endpoint on a download host and carries the size, token and api-key query parameters.
// @Description One "standard" url. The token's role claim selects which download subdomains are eligible.
// @Param token query string false "JWT embedded into the generated speed test URLs; falls back to X-Token header; if neither is provided, the server signs its own token with the configured role"
// @Param X-Token header string false "JWT embedded into the generated speed test URLs (used if token query parameter is absent)"
// @Param api-key query string false "API key embedded into the generated speed test URLs; falls back to X-Api-Key header, then to the server-configured key"
// @Param X-Api-Key header string false "API key embedded into the generated speed test URLs (used if api-key query parameter is absent)"
// @Schemes
// @Tags speedtest
// @Accept */*
// @Produce json
// @Success 200 {object} SpeedtestResponse
// @Failure 500 {object} ErrorResponse
// @Router /speedtest [get]
func (s *Web) getSpeedtest(g *gin.Context) {
	urls, err := s.st.GetURLs(g)
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, &SpeedtestResponse{URLs: urls})
}

func (s *Web) Close() {
	log.Info("closing Web")
	defer func() {
		log.Info("Web closed")
	}()
	if s.ln != nil {
		_ = s.ln.Close()
	}
}
