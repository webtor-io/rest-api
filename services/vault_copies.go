package services

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/lazymap"
	"github.com/webtor-io/rest-api/services/uploads"
	"github.com/webtor-io/torrent-store/links"
)

const (
	vaultURLFlag      = "vault-url"
	vaultTorrentsFlag = "vault-torrents"
)

// The two steps of the copy check in the upstream metrics: the resource's
// root, then, for a resource Vault holds in part, the file.
const (
	copyCheckMethod     = "CopyCheck"
	fileCopyCheckMethod = "FileCopyCheck"
)

// vaultPartialHeader is "1" on the 404 of a /webseed/<id>/ root whose resource
// is in Vault, not being deleted and not wholly stored (vault 8c43326).
const vaultPartialHeader = "X-Vault-Partial"

const (
	vaultCopyCheckTimeout = time.Second
	// vaultCopiesTTL keeps a root that is whole or partial, a file's answer,
	// and a link's "not held".
	vaultCopiesTTL = 30 * time.Second
	// vaultCopiesNegTTL keeps a torrent's "not held" (a root 404 without
	// X-Vault-Partial): owner 18.12, P3 K1, the best term of a week's replay
	// (Vault calls -3.6 % to -5.5 %; past an hour more saves miss ~v and K1
	// worsens). A torrent saved meanwhile gets ~v up to this late: web-ui's job
	// key window (jobs/scripts vaultSettle) must be this + 5 s, and K3's
	// remainder (addresses issued before rest-api saw the copy) grows to
	// <= 3600 s. Links keep vaultCopiesTTL: E3 promises them <= 30 s.
	vaultCopiesNegTTL   = time.Hour
	vaultCopiesErrorTTL = 5 * time.Second
	// Per map. The replay put <= 686 "not held" ids on a pod per hour; the
	// map evicts past 9000.
	vaultCopiesCapacity = 10000
)

const (
	vaultCopyCheckFailed = "vault copies: copy check failed, the export goes without ~v"
	vaultTildeInPath     = "vault copies: the file path has ~, the export goes without ~v"
)

// RegisterVaultCopiesFlags reads VAULT_URL only: VAULT_SERVICE_HOST and
// VAULT_PORT come from service links into every pod of the namespace, and
// would turn copies on where nobody asked for them. Nor VAULT_MOD_*, which
// Service vault-mod puts there: hence VAULT_TORRENTS.
func RegisterVaultCopiesFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   vaultURLFlag,
		Usage:  "Vault address, http(s)://host[:port]; empty: link exports go without ~v",
		EnvVar: "VAULT_URL",
	}, cli.BoolFlag{
		Name:   vaultTorrentsFlag,
		Usage:  "torrents Vault holds whole get ~v too; only where Vault's mod decides torrents (url-import P3)",
		EnvVar: "VAULT_TORRENTS",
	})
}

// VaultCopies answers whether Vault keeps a copy of a resource's file, in two
// steps (owner's decision 09.12). The /webseed/<id>/ root answers 200 only to
// a resource stored whole; its 404 says X-Vault-Partial: 1 when the resource is
// in Vault but not wholly stored, and only then is /webseed/<id>/<path> asked,
// which answers 200 to a stored file. A resource Vault does not hold, almost
// every torrent, costs one request (a torrent's, one an hour on a pod).
type VaultCopies struct {
	base     string // VAULT_URL without the trailing "/"
	torrents bool   // VAULT_TORRENTS: torrents get ~v as well as links
	cl       *http.Client
	roots    *lazymap.LazyMap[copyRoot] // per id
	absent   *lazymap.LazyMap[struct{}] // torrent ids whose root said "not held", vaultCopiesNegTTL
	files    *lazymap.LazyMap[bool]     // per /webseed/<id>/<escaped path>
}

// copyRoot is what a /webseed/<id>/ root answered.
type copyRoot int

const (
	rootNone    copyRoot = iota // 404 without X-Vault-Partial, or the check failed
	rootWhole                   // 200
	rootPartial                 // 404 with X-Vault-Partial: 1: ask for the file
)

// NewVaultCopies is nil without VAULT_URL, whatever VAULT_TORRENTS says:
// "" is the rollback of E3, and it must not fail the start. A VAULT_URL that
// is not http(s)://host[:port] is an error; the error does not repeat the value.
func NewVaultCopies(c *cli.Context, cl *http.Client) (*VaultCopies, error) {
	raw := c.String(vaultURLFlag)
	if raw == "" {
		log.Info("vault copies: off, VAULT_URL is not set")
		return nil, nil
	}
	if !validVaultURL(raw) {
		return nil, errors.New("vault copies: VAULT_URL must be http(s)://host[:port]")
	}
	vc := newVaultCopies(strings.TrimSuffix(raw, "/"), cl)
	vc.torrents = c.Bool(vaultTorrentsFlag)
	if vc.torrents {
		log.Info("vault copies: on, ~v for links and torrents with a stored copy")
	} else {
		log.Info("vault copies: on, ~v for links with a stored copy; torrents off, VAULT_TORRENTS is not set")
	}
	return vc, nil
}

// For: a link, or with VAULT_TORRENTS a torrent; never an upload. The torrent
// test is Vault's modClass, so both sides agree on every id (the same vectors
// in both repositories).
func (s *VaultCopies) For(id string) bool {
	return links.Is(id) || s.torrents && len(id) == 40 && strings.Trim(id, "0123456789abcdef") == "" && !uploads.HomeHosted(id)
}

// validVaultURL looks for "#" in raw: url.Parse leaves Fragment "" for an
// empty one ("http://vault#"), and the base would carry it into every check.
func validVaultURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil &&
		(u.Scheme == "http" || u.Scheme == "https") &&
		u.Hostname() != "" &&
		u.User == nil &&
		(u.Path == "" || u.Path == "/") &&
		u.RawQuery == "" &&
		!u.ForceQuery &&
		!strings.Contains(raw, "#")
}

// newVaultCopies shares cl's transport but not its redirect policy: a 3xx is
// not a copy, and following it to a page that answers 200 would put ~v on
// every link.
func newVaultCopies(base string, cl *http.Client) *VaultCopies {
	return newVaultCopiesTTL(base, cl, vaultCopiesTTL, vaultCopiesNegTTL, vaultCopiesErrorTTL)
}

// newVaultCopiesTTL is newVaultCopies with its terms, which tests shorten:
// lazymap's timers run on the real clock.
func newVaultCopiesTTL(base string, cl *http.Client, ttl, negTTL, errTTL time.Duration) *VaultCopies {
	noRedirects := *cl
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg := &lazymap.Config{
		Expire:      ttl,
		ErrorExpire: errTTL,
		StoreErrors: true,
		Capacity:    vaultCopiesCapacity,
	}
	return &VaultCopies{
		base:   base,
		cl:     &noRedirects,
		roots:  lazymap.New[copyRoot](cfg),
		absent: lazymap.New[struct{}](&lazymap.Config{Expire: negTTL, Capacity: vaultCopiesCapacity}),
		files:  lazymap.New[bool](cfg),
	}
}

// Stored is false whenever a check fails: the export then goes without ~v,
// to the source, rather than failing every link while Vault is down. path is
// the file's path in the resource, "/dir/name" as listed.
func (s *VaultCopies) Stored(id, path string) bool {
	root := s.root(id)
	if root != rootPartial {
		return root == rootWhole
	}
	// Escaped by segment: Vault reads "/dir/name" back, and a "#", "?" or "%"
	// in a name neither cuts the path nor changes it.
	p := (&url.URL{Path: "/webseed/" + id + "/" + strings.TrimPrefix(path, "/")}).EscapedPath()
	stored, _ := s.files.Get(p, func() (bool, error) {
		code, _, err := s.head(fileCopyCheckMethod, p)
		return copyStored(id, code, err)
	})
	return stored
}

// Whole: a torrent, under VAULT_TORRENTS, whose /webseed/<id>/ root answers
// 200 — the check and the cache Stored uses, so ~v and the spread of
// downloads (BuildDomain) cost Vault one HEAD per id between them. Never a
// link or an upload, false on any error, and Vault is not asked without
// VAULT_TORRENTS. nil (no VAULT_URL) is false.
func (s *VaultCopies) Whole(id string) bool {
	return s != nil && !links.Is(id) && s.For(id) && s.root(id) == rootWhole
}

// root is rootNone whenever the check fails (checkRoot's value, or lazymap's
// zero on a panic).
func (s *VaultCopies) root(id string) copyRoot {
	// lazymap has one Expire per map, so a torrent's "not held" outlives the
	// roots entry in absent. Status reads it without Touch, which would re-arm
	// the timer and keep a hot id for good.
	if st, _ := s.absent.Status(id); st == lazymap.Done {
		return rootNone
	}
	r, err := s.roots.Get(id, func() (copyRoot, error) { return s.checkRoot(id) })
	if r == rootNone && err == nil && !links.Is(id) {
		_, _ = s.absent.Get(id, func() (struct{}, error) { return struct{}{}, nil })
	}
	return r
}

func (s *VaultCopies) checkRoot(id string) (copyRoot, error) {
	code, partial, err := s.head(copyCheckMethod, "/webseed/"+id+"/")
	whole, err := copyStored(id, code, err)
	switch {
	case whole:
		return rootWhole, nil
	case err == nil && partial: // a 404
		return rootPartial, nil
	}
	return rootNone, err
}

// copyStored reads a check's answer: 200 stored, 404 not, anything else an
// error, logged without the path.
func copyStored(id string, code int, err error) (bool, error) {
	switch {
	case err != nil:
		log.WithField("id", id).WithError(err).Warn(vaultCopyCheckFailed)
	case code == http.StatusOK:
		return true, nil
	case code == http.StatusNotFound:
		return false, nil
	default:
		err = errors.Errorf("vault copies: copy check answered %d", code)
		log.WithField("id", id).WithField("status", code).Warn(vaultCopyCheckFailed)
	}
	return false, err
}

// head returns Vault's status for path and whether it says X-Vault-Partial.
// Its error carries no URL.
func (s *VaultCopies) head(method, path string) (int, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vaultCopyCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.base+path, nil)
	if err != nil {
		return 0, false, withoutURL(err)
	}
	start := time.Now()
	res, err := s.cl.Do(req)
	observeUpstream(upstreamVault, method, httpOutcome(res, err), start)
	if err != nil {
		return 0, false, withoutURL(err)
	}
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get(vaultPartialHeader) == "1", nil
}
