package main

import (
	"net"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	s "github.com/webtor-io/rest-api/services"
)

func makeServeCMD() cli.Command {
	serveCmd := cli.Command{
		Name:    "serve",
		Aliases: []string{"s"},
		Usage:   "Serves web server",
		Action:  serve,
	}
	configureServe(&serveCmd)
	return serveCmd
}

func configureServe(c *cli.Command) {
	c.Flags = cs.RegisterProbeFlags(c.Flags)
	c.Flags = cs.RegisterRedisClientFlags(c.Flags)
	c.Flags = cs.RegisterPromFlags(c.Flags)
	c.Flags = cs.RegisterPprofFlags(c.Flags)
	c.Flags = s.RegisterWebFlags(c.Flags)
	c.Flags = s.RegisterTorrentStoreFlags(c.Flags)
	c.Flags = s.RegisterMagnet2TorrentFlags(c.Flags)
	c.Flags = s.RegisterLinkResolverFlags(c.Flags)
	c.Flags = s.RegisterLinkFlags(c.Flags)
	c.Flags = s.RegisterExportFlags(c.Flags)
	c.Flags = s.RegisterNodesStatFlags(c.Flags)
	c.Flags = s.RegisterVideoInfoServiceFlags(c.Flags)
	c.Flags = s.RegisterCacheMapFlags(c.Flags)
	c.Flags = s.RegisterVaultCopiesFlags(c.Flags)
}

func serve(c *cli.Context) error {

	var services []cs.Servable

	// Setting Probe
	probe := cs.NewProbe(c)
	if probe != nil {
		services = append(services, probe)
		defer probe.Close()
	}

	// Setting Prom
	prom := cs.NewProm(c)
	if prom != nil {
		services = append(services, prom)
		defer prom.Close()
	}

	// Setting PPROF
	pprof := cs.NewPprof(c)
	if pprof != nil {
		services = append(services, pprof)
		defer pprof.Close()
	}

	// Setting TorrentStore
	ts := s.NewTorrentStore(c)
	defer ts.Close()

	// Setting HTTP Client
	// Not http.DefaultClient: every cache probe goes to the same host, and the
	// default 2 idle conns per host force a fresh TLS handshake on most of
	// them. Per-request deadlines come from the callers' contexts, so no
	// client-level Timeout here — only the dial/handshake stages are bounded.
	httpCl := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   3 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   3 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}

	// Setting CacheMap
	cm := s.NewCacheMap(c, httpCl)

	// Setting VaultCopies (nil: VAULT_URL is not set, no ~v)
	vc, err := s.NewVaultCopies(c, httpCl)
	if err != nil {
		return err
	}

	// Setting Magnet2Torrent
	m2t := s.NewMagnet2Torrent(c)
	defer m2t.Close()

	// Setting LinkResolver (nil: clips off)
	lr := s.NewLinkResolver(c)
	if lr != nil {
		defer lr.Close()
	}

	// Setting Links (nil: off)
	lk := s.NewLinks(c, m2t, lr)
	if lk != nil { // without links no Redis client is made
		rc := cs.NewRedisClient(c)
		defer rc.Close()
		lk.WithRedis(rc.Get())
	}

	// Setting ResourceMap
	rm := s.NewResourceMap(ts, m2t, s.NewUploadManifest(c, httpCl))

	// Setting List
	li := s.NewList()

	// Setting K8SClient
	kcl := s.NewK8SClient()

	// Setting NodeStat
	ns := s.NewNodesStat(c, kcl)

	// Setting Subdomains
	sd := s.NewSubdomains(ns)

	// Setting URLBuilder
	ub := s.NewURLBuilder(c, sd, cm, vc)

	var exporters []s.Exporter

	// Setting DownloadExporter
	de := s.NewDownloadExporter(ub)
	if de != nil {
		exporters = append(exporters, de)
	}

	tb := s.NewTagBuilder(ub, li)

	// Setting StreamExporter
	se := s.NewStreamExporter(ub, tb)
	if se != nil {
		exporters = append(exporters, se)
	}

	// Setting TorrentStatExporter
	tse := s.NewTorrentStatExporter(ub)
	if tse != nil {
		exporters = append(exporters, tse)
	}

	// Setting SubtitlesExporter
	vie := s.NewSubtitlesExporter(c, ub)
	if vie != nil {
		exporters = append(exporters, vie)
	}

	// Setting MediaProbeExporter
	mpe := s.NewMediaProbeExporter(ub)
	if mpe != nil {
		exporters = append(exporters, mpe)
	}

	// Setting Export
	ex := s.NewExport(exporters...)

	// Setting SpeedTest
	st := s.NewSpeedTest(c, ns)

	// Setting Web
	web := s.NewWeb(c, rm, li, ex, st, lk)
	if web != nil {
		services = append(services, web)
		defer web.Close()
	}

	// Setting Serve
	serve := cs.NewServe(services...)

	// And SERVE!
	err = serve.Serve()
	if err != nil {
		log.WithError(err).Error("got server error")
	}
	return err
}
