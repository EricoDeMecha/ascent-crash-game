// Command gateway serves WebSocket clients for one game and talks to its
// engine over NATS. Run as many as connection count needs.
//
//	gateway                       # settings from ./crash.yaml
//	gateway -config prod.yaml -addr :8080
//
// There is no production authenticator yet, so gateway.dev_auth is required: it
// trusts ?user= on the WebSocket URL, which lets anyone claim any name.
package main

import (
	"context"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"crashgame/internal/app"
	"crashgame/internal/config"
	"crashgame/internal/gateway"
)

func main() {
	cfg, finish := config.Bind(flag.CommandLine, os.Args[1:])
	flag.StringVar(&cfg.NATS.URL, "nats", cfg.NATS.URL, "NATS server URL")
	flag.StringVar(&cfg.Game.Name, "game", cfg.Game.Name, "game name")
	flag.StringVar(&cfg.Gateway.Addr, "addr", cfg.Gateway.Addr, "listen address")
	flag.BoolVar(&cfg.Gateway.DevAuth, "dev-auth", cfg.Gateway.DevAuth, "trust ?user= (development only)")
	flag.StringVar(&cfg.Gateway.Web, "web", cfg.Gateway.Web, "directory of the game page to serve at /, e.g. cmd/dev/web")
	flag.Func("origins", "comma-separated extra browser origins, e.g. play.example.com", func(v string) error {
		cfg.Gateway.Origins = strings.Split(v, ",")
		return nil
	})
	flag.Parse()
	finish()

	log := cfg.Log.Logger()
	if !cfg.Gateway.DevAuth {
		log.Error("no production authenticator is configured yet; set gateway.dev_auth (or -dev-auth) to run with ?user= logins")
		os.Exit(2)
	}

	if cfg.Admin.Token == "" {
		log.Info("house dashboard off: set admin.token (or $CRASH_ADMIN_TOKEN) to serve it at /admin")
	} else {
		log.Info("house dashboard", "url", "http://"+cfg.Gateway.Addr+"/admin", "token", "admin.token")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	nc, err := app.ConnectNATS(cfg.NATS.URL, "gateway-"+cfg.Game.Name, log)
	if err != nil {
		log.Error("connecting to NATS", "err", err)
		os.Exit(1)
	}
	defer nc.Drain()

	var page http.Handler
	if cfg.Gateway.Web != "" {
		if _, err := os.Stat(filepath.Join(cfg.Gateway.Web, "index.html")); err != nil {
			log.Error("gateway.web has no index.html; build the client with `make web`", "dir", cfg.Gateway.Web, "err", err)
			os.Exit(2)
		}
		page = http.FileServer(http.Dir(cfg.Gateway.Web))
	}
	err = app.RunGateway(ctx, nc, app.GatewayOptions{
		Game:   cfg.Game.Name,
		Addr:   cfg.Gateway.Addr,
		Auth:   gateway.DevAuth,
		Tuning: cfg.Gateway.Tuning(),
		Extra:  page,
		// The dashboard is off without a token (admin.token).
		AdminToken:   cfg.Admin.Token,
		RoundLossCap: int64(cfg.Game.MaxRoundLoss),
		Logger:       log,
	})
	if err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}
