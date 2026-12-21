// Command keeper holds a game's hash-chain secret and releases each round's
// seed to the game's leading engine, one round at a time.
//
//	keeper                                   # settings from ./crash.yaml
//	keeper -kms vault -db postgres://… -salt <public salt>
//
// The secret is stored in the games table sealed by the KMS: Vault's Transit
// engine (-kms vault, with $VAULT_ADDR and $VAULT_TOKEN) or a local key
// (-kms local, with $CRASH_SEAL_KEY). On first start the keeper creates the
// game: it generates the secret, seals it and logs the commitment to
// publish. A game whose secret is still in plain text is sealed on start.
//
// Engines with a database wait for the keeper, and pause between rounds
// while it is down. Run it apart from the engines, with its own database
// role and its own credentials for the KMS: it is the only process that can
// open the secret. Two may run for one game.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"crashgame/internal/app"
	"crashgame/internal/config"
	"crashgame/internal/keeper"
)

func main() {
	cfg, finish := config.Bind(flag.CommandLine, os.Args[1:])
	flag.StringVar(&cfg.NATS.URL, "nats", cfg.NATS.URL, "NATS server URL")
	flag.StringVar(&cfg.Database.URL, "db", cfg.Database.URL, "ledger database URL (default $CRASH_DATABASE_URL)")
	flag.StringVar(&cfg.Game.Name, "game", cfg.Game.Name, "game name")
	flag.StringVar(&cfg.Game.Salt, "salt", cfg.Game.Salt, "public salt committed before launch (required)")
	flag.IntVar(&cfg.Game.ChainLength, "chain", cfg.Game.ChainLength, "rounds in the hash chain, when the game is first created")
	flag.StringVar(&cfg.Keeper.KMS, "kms", cfg.Keeper.KMS, "what seals the chain secret: local or vault")
	flag.Parse()
	finish()

	log := cfg.Log.Logger()
	switch {
	case cfg.Database.URL == "":
		log.Error("database.url (or -db, or CRASH_DATABASE_URL) is required")
		os.Exit(2)
	case cfg.Game.Salt == "":
		log.Error("game.salt (or -salt) is required: publish it before launch so players can verify crash points")
		os.Exit(2)
	}
	sealer, err := cfg.Keeper.Sealer()
	if err != nil {
		log.Error("KMS", "err", err)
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
	nc, err := app.ConnectNATS(cfg.NATS.URL, "keeper-"+cfg.Game.Name, log)
	if err != nil {
		log.Error("connecting to NATS", "err", err)
		os.Exit(1)
	}
	defer nc.Drain()

	err = app.RunKeeper(ctx, nc, keeper.Options{
		Game: cfg.Game.Name, Salt: cfg.Game.Salt, ChainLength: cfg.Game.ChainLength,
		DB: db, Sealer: sealer, Logger: log,
	})
	if err != nil {
		log.Error("keeper stopped", "err", err)
		os.Exit(1)
	}
}
