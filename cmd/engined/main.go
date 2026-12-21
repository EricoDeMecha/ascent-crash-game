// Command engined runs one game's round engine on NATS.
//
//	engined                       # settings from ./crash.yaml
//	engined -config prod.yaml -salt <public salt>
//
// Flags override the config file; see crash.yaml for every setting.
// With -db, run two or more per game: they elect a leader through a lease in
// NATS and the others stand by. If the leader dies, a standby takes over
// within -lease-ttl; on SIGTERM the leader finishes its round and hands over
// at once. The game's keeper (cmd/keeper) must run too: it creates the game
// and releases each round's seed, and an engine never holds the chain.
// Without -db it runs in dev mode, with balances and the hash chain in
// memory, and must be the only engine for its game.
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
	flag.StringVar(&cfg.Game.Name, "game", cfg.Game.Name, "game name; one engine per game")
	flag.DurationVar(&cfg.Game.BettingWindow, "betting", cfg.Game.BettingWindow, "betting window between rounds")
	flag.StringVar(&cfg.Game.Salt, "salt", cfg.Game.Salt, "public salt committed before launch (required)")
	flag.IntVar(&cfg.Game.ChainLength, "chain", cfg.Game.ChainLength, "rounds in the in-memory hash chain, without -db (with -db the keeper sets it)")
	flag.Var(&cfg.Game.StartingBalance, "grant", "play money for each new player, in dollars; 0 for real money")
	flag.IntVar(&cfg.NATS.Replicas, "replicas", cfg.NATS.Replicas, "JetStream replicas for the event stream (3 in production)")
	flag.DurationVar(&cfg.Engine.LeaseTTL, "lease-ttl", cfg.Engine.LeaseTTL, "how long a dead leader keeps the game before a standby takes over (fixed when the lease bucket is first created)")
	flag.Parse()
	finish()

	log := cfg.Log.Logger()
	if cfg.Game.Salt == "" {
		log.Error("game.salt (or -salt) is required: publish it before launch so players can verify crash points")
		os.Exit(2)
	}
	round, _ := cfg.Game.Round() // validated by finish

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	nc, err := app.ConnectNATS(cfg.NATS.URL, "engined-"+cfg.Game.Name, log)
	if err != nil {
		log.Error("connecting to NATS", "err", err)
		os.Exit(1)
	}
	defer nc.Drain()

	opts := app.EngineOptions{
		Game: cfg.Game.Name, Round: round, BettingWindow: cfg.Game.BettingWindow,
		ChainLength: cfg.Game.ChainLength, Grant: int64(cfg.Game.StartingBalance),
		Stream:   bus.StreamConfig{Replicas: cfg.NATS.Replicas, MaxAge: cfg.NATS.Retention},
		LeaseTTL: cfg.Engine.LeaseTTL, Holder: cfg.Engine.Holder, Logger: log,
	}
	if cfg.Database.URL != "" {
		if opts.DB, err = app.ConnectDB(ctx, cfg.Database.URL); err != nil {
			log.Error("connecting to the database", "err", err)
			os.Exit(1)
		}
		defer opts.DB.Close()
	} else if opts.Grant == 0 {
		opts.Grant = 1_000_00 // dev mode needs play money to be playable
	}
	if err := app.RunEngine(ctx, nc, opts); err != nil {
		log.Error("engine stopped", "err", err)
		os.Exit(1)
	}
}
