// Command ledger applies the engines' event log to the Postgres ledger and
// answers balance requests.
//
//	ledger                        # settings from ./crash.yaml
//	ledger -config prod.yaml -db postgres://…
//
// It grants game.starting_balance to each new player (play money).
// One ledger serves every game. Running a second as a standby is safe.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"crashgame/internal/app"
	"crashgame/internal/bus"
	"crashgame/internal/config"
)

func main() {
	cfg, finish := config.Bind(flag.CommandLine, os.Args[1:])
	flag.StringVar(&cfg.NATS.URL, "nats", cfg.NATS.URL, "NATS server URL")
	flag.StringVar(&cfg.Database.URL, "db", cfg.Database.URL, "ledger database URL (default $CRASH_DATABASE_URL)")
	flag.IntVar(&cfg.NATS.Replicas, "replicas", cfg.NATS.Replicas, "JetStream replicas for the event stream (3 in production)")
	flag.BoolVar(&cfg.Ledger.AdoptStream, "adopt-stream", cfg.Ledger.AdoptStream, "if the event stream no longer continues from the stored position, apply it as it is (after accounting for the gap)")
	flag.Parse()
	finish()

	log := cfg.Log.Logger()
	if cfg.Database.URL == "" {
		log.Error("database.url (or -db, or CRASH_DATABASE_URL) is required")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := app.ConnectDB(ctx, cfg.Database.URL)
	if err != nil {
		log.Error("connecting to the database", "err", err)
		os.Exit(1)
	}
	defer db.Close()
	nc, err := app.ConnectNATS(cfg.NATS.URL, "ledger", log)
	if err != nil {
		log.Error("connecting to NATS", "err", err)
		os.Exit(1)
	}
	defer nc.Drain()

	err = app.RunLedger(ctx, nc, db, app.LedgerOptions{
		Stream:      bus.StreamConfig{Replicas: cfg.NATS.Replicas, MaxAge: cfg.NATS.Retention},
		OrphanAge:   cfg.Ledger.OrphanAge,
		AdoptStream: cfg.Ledger.AdoptStream,
		Grant:       int64(cfg.Game.StartingBalance),
		Logger:      log,
	})
	if err != nil {
		log.Error("ledger stopped", "err", err)
		os.Exit(1)
	}
}
