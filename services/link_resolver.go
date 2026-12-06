package services

import (
	"fmt"
	"sync"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	lrp "github.com/webtor-io/link-resolver/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// LinkResolver is the client of link-resolver, which reads a public post of a
// platform of LINK_PLATFORMS_FILE. Its answers are small: no message size
// is raised.
type LinkResolver struct {
	cl   lrp.LinkResolverClient
	host string
	port int
	conn *grpc.ClientConn
	err  error
	once sync.Once
}

// LinkResolverGetter is the link-resolver client of Links.
type LinkResolverGetter interface {
	Get() (lrp.LinkResolverClient, error)
}

const (
	linkResolverHostFlag = "link-resolver-host"
	linkResolverPortFlag = "link-resolver-port"
)

// RegisterLinkResolverFlags takes the variables Kubernetes sets for Service
// link-resolver. No LINK_RESOLVER_PORT fallback: Kubernetes sets it to
// tcp://<ip>:50051, which no int flag parses.
func RegisterLinkResolverFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   linkResolverHostFlag,
			Usage:  "link-resolver host; empty turns clips off",
			EnvVar: "LINK_RESOLVER_SERVICE_HOST",
		},
		cli.IntFlag{
			Name:   linkResolverPortFlag,
			Usage:  "link-resolver port",
			Value:  50051,
			EnvVar: "LINK_RESOLVER_SERVICE_PORT",
		},
	)
}

// NewLinkResolver is nil, clips off, without a host.
func NewLinkResolver(c *cli.Context) *LinkResolver {
	host := c.String(linkResolverHostFlag)
	if host == "" {
		return nil
	}
	return &LinkResolver{host: host, port: c.Int(linkResolverPortFlag)}
}

func (s *LinkResolver) get() (lrp.LinkResolverClient, error) {
	log.Info("initializing LinkResolver")
	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(upstreamUnaryInterceptor(upstreamLinkResolver)),
	)
	s.conn = conn
	if err != nil {
		return nil, errors.Wrapf(err, "failed to dial link-resolver addr=%v", addr)
	}
	return lrp.NewLinkResolverClient(s.conn), nil
}

func (s *LinkResolver) Get() (lrp.LinkResolverClient, error) {
	s.once.Do(func() {
		s.cl, s.err = s.get()
	})
	return s.cl, s.err
}

func (s *LinkResolver) Close() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
}
