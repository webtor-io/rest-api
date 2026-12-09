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
)

const vaultURLFlag = "vault-url"

// copyCheckMethod names the copy check in the upstream metrics.
const copyCheckMethod = "CopyCheck"

const (
	vaultCopyCheckTimeout = time.Second
	vaultCopiesTTL        = 30 * time.Second
	vaultCopiesErrorTTL   = 5 * time.Second
	vaultCopiesCapacity   = 10000
)

const (
	vaultCopyCheckFailed = "vault copies: copy check failed, the export goes without ~v"
	vaultTildeInPath     = "vault copies: the file path has ~, the export goes without ~v"
)

// RegisterVaultCopiesFlags reads VAULT_URL only: VAULT_SERVICE_HOST and
// VAULT_PORT come from service links into every pod of the namespace, and
// would turn copies on where nobody asked for them.
func RegisterVaultCopiesFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   vaultURLFlag,
		Usage:  "Vault address, http(s)://host[:port]; empty: link exports go without ~v",
		EnvVar: "VAULT_URL",
	})
}

// VaultCopies answers whether Vault keeps a copy of a link resource: its
// /webseed/<id>/ root answers 200 only to a stored one.
type VaultCopies struct {
	base string // VAULT_URL without the trailing "/"
	cl   *http.Client
	m    *lazymap.LazyMap[bool]
}

// NewVaultCopies is nil without VAULT_URL. A VAULT_URL that is not
// http(s)://host[:port] is an error; the error does not repeat the value.
func NewVaultCopies(c *cli.Context, cl *http.Client) (*VaultCopies, error) {
	raw := c.String(vaultURLFlag)
	if raw == "" {
		log.Info("vault copies: off, VAULT_URL is not set")
		return nil, nil
	}
	if !validVaultURL(raw) {
		return nil, errors.New("vault copies: VAULT_URL must be http(s)://host[:port]")
	}
	log.Info("vault copies: on, ~v for links with a stored copy")
	return newVaultCopies(strings.TrimSuffix(raw, "/"), cl), nil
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
	noRedirects := *cl
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &VaultCopies{
		base: base,
		cl:   &noRedirects,
		m: lazymap.New[bool](&lazymap.Config{
			Expire:      vaultCopiesTTL,
			ErrorExpire: vaultCopiesErrorTTL,
			StoreErrors: true,
			Capacity:    vaultCopiesCapacity,
		}),
	}
}

// Stored is false whenever the check fails: the export then goes without ~v,
// to the source, rather than failing every link while Vault is down.
func (s *VaultCopies) Stored(id string) bool {
	stored, _ := s.m.Get(id, func() (bool, error) { return s.check(id) })
	return stored
}

func (s *VaultCopies) check(id string) (bool, error) {
	code, err := s.head(id)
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

// head returns Vault's status for the copy root. Its error carries no URL.
func (s *VaultCopies) head(id string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vaultCopyCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.base+"/webseed/"+id+"/", nil)
	if err != nil {
		return 0, withoutURL(err)
	}
	start := time.Now()
	res, err := s.cl.Do(req)
	observeUpstream(upstreamVault, copyCheckMethod, httpOutcome(res, err), start)
	if err != nil {
		return 0, withoutURL(err)
	}
	_ = res.Body.Close()
	return res.StatusCode, nil
}
