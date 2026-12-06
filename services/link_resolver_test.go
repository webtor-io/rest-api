package services

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
)

// busyResolver refuses Resolve as link-resolver does when its slots are taken.
type busyResolver struct {
	lrp.UnimplementedLinkResolverServer
}

func (busyResolver) Resolve(context.Context, *lrp.ResolveRequest) (*lrp.ResolveReply, error) {
	return nil, infoErrMeta(codes.ResourceExhausted, "link-resolver", "resolver_busy", map[string]string{"retry_after": "12"})
}

// infoErrMeta is infoErr with ErrorInfo metadata.
func infoErrMeta(c codes.Code, domain, reason string, md map[string]string) error {
	st, _ := status.New(c, "refused").WithDetails(&errdetails.ErrorInfo{Domain: domain, Reason: reason, Metadata: md})
	return st.Err()
}

// platformsJSON is a platform list with one enabled rule "example" over
// example.org, with these doors (none: every media door).
func platformsJSON(doors ...string) string {
	b, _ := json.Marshal(map[string][]platforms.Rule{"platforms": {{
		Name:       "example",
		Hosts:      []string{"example.org"},
		Extractors: []string{"examplevideo"},
		Key:        "{id}",
		UA:         "honest",
		Secret:     []string{"^/c/"},
		Doors:      append([]string{}, doors...),
		Enabled:    true,
	}}})
	return string(b)
}

// resolverFromEnv runs NewLinkResolver over the variables set.
func resolverFromEnv(t *testing.T) *LinkResolver {
	t.Helper()
	var lr *LinkResolver
	app := cli.NewApp()
	app.Flags = RegisterLinkResolverFlags(nil)
	app.Action = func(c *cli.Context) error {
		lr = NewLinkResolver(c)
		return nil
	}
	require.NoError(t, app.Run([]string{"rest-api"}))
	return lr
}

// The client reaches link-resolver at the Service's host and port, with
// Kubernetes' LINK_RESOLVER_PORT=tcp://… beside them, and counts its calls
// under its own upstream; a refusal keeps its ErrorInfo.
func TestLinkResolverClient(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	lrp.RegisterLinkResolverServer(gs, busyResolver{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	port := strconv.Itoa(lis.Addr().(*net.TCPAddr).Port)
	t.Setenv("LINK_RESOLVER_SERVICE_HOST", "127.0.0.1")
	t.Setenv("LINK_RESOLVER_SERVICE_PORT", port)
	t.Setenv("LINK_RESOLVER_PORT", "tcp://127.0.0.1:"+port)

	lr := resolverFromEnv(t)
	require.NotNil(t, lr)
	t.Cleanup(lr.Close)
	cl, err := lr.Get()
	require.NoError(t, err)
	refused := upstreamRequestsTotal.WithLabelValues("link-resolver", "Resolve", outcomeRefused)
	before := counter(t, refused)
	_, err = cl.Resolve(context.Background(), &lrp.ResolveRequest{Url: "https://example.org/p/1"})
	reason, _ := errorInfoReason(err)
	assert.Equal(t, "resolver_busy", reason)
	assert.EqualValues(t, 1, counter(t, refused)-before)

	t.Run("no host", func(t *testing.T) {
		t.Setenv("LINK_RESOLVER_SERVICE_HOST", "")
		_ = os.Unsetenv("LINK_RESOLVER_SERVICE_HOST")
		assert.Nil(t, resolverFromEnv(t))
	})
}

// One clips line at start, after the link media line, only with links on.
func TestLinkClipsStartupLines(t *testing.T) {
	file := filepath.Join(t.TempDir(), "platforms.json")
	require.NoError(t, os.WriteFile(file, []byte(platformsJSON()), 0o644))
	base := map[string]string{"MAGNET2TORRENT_SERVICE_HOST": "127.0.0.1", "LINK_DOORS": "webtor.io", "LINK_MEDIA_DOORS": "webtor.io"}
	with := func(kv ...string) map[string]string {
		env := maps.Clone(base)
		for i := 0; i < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		return env
	}
	off := with("LINK_RESOLVER_SERVICE_HOST", "10.0.0.7", "LINK_PLATFORMS_FILE", file)
	delete(off, "LINK_DOORS")
	for _, c := range []struct {
		name  string
		env   map[string]string
		lines []string
		on    bool
	}{
		{"no host", with(), []string{"clips: off, LINK_RESOLVER_SERVICE_HOST is not set"}, false},
		{"no file", with("LINK_RESOLVER_SERVICE_HOST", "10.0.0.7"), []string{"clips: off, LINK_PLATFORMS_FILE is not set"}, false},
		// Kill switch 3: no media door closes clips too, and the line says so.
		{"no media door", with("LINK_RESOLVER_SERVICE_HOST", "10.0.0.7", "LINK_PLATFORMS_FILE", file, "LINK_MEDIA_DOORS", ""),
			[]string{"clips: off, link media is off"}, false},
		{"media door not a link door", with("LINK_RESOLVER_SERVICE_HOST", "10.0.0.7", "LINK_PLATFORMS_FILE", file, "LINK_MEDIA_DOORS", "alt.example.org"),
			[]string{"clips: off, link media is off"}, false},
		// Kubernetes sets LINK_RESOLVER_PORT=tcp://… beside the Service's
		// host: it is not read, and the port stays 50051.
		{"on", with("LINK_RESOLVER_SERVICE_HOST", "10.0.0.7", "LINK_RESOLVER_PORT", "tcp://10.0.0.7:50051", "LINK_PLATFORMS_FILE", file),
			[]string{"clips: on, link-resolver 10.0.0.7:50051, platforms " + file + " re-read every 30s"}, true},
		{"links off", off, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, entries := linksFromEnv(t, c.env, NewMagnet2TorrentMock())
			var lines, msgs []string
			for _, e := range entries {
				msgs = append(msgs, e.Message)
				if strings.HasPrefix(e.Message, "clips:") {
					assert.Equal(t, log.InfoLevel, e.Level)
					lines = append(lines, e.Message)
				}
			}
			assert.Equal(t, c.lines, lines)
			if c.lines == nil {
				assert.Nil(t, l)
				return
			}
			require.NotNil(t, l)
			if !c.on {
				assert.Nil(t, l.lr)
				assert.Nil(t, l.plats)
				return
			}
			assert.NotNil(t, l.lr)
			assert.Equal(t, file, l.plats.Path())
			assert.Contains(t, msgs, "link platforms loaded")
		})
	}
}
