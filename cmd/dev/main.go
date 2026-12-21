// Command dev runs the whole game in one process: an embedded NATS server
// with JetStream, the engine, a gateway with a browser page at /, 600
// WebSocket bots to play against and, with -db, the ledger and the keeper,
// which holds the hash-chain secret. Every player, you and the bots alike,
// starts with the same -deposit.
//
//	go run ./cmd/dev                                # balances in memory
//	go run ./cmd/dev -db postgres://…               # the real ledger; balances persist
//	open http://localhost:8080
//
// Settings come from ./crash.yaml (see -print-config); the flags below
// override it.
//
// The engine and gateway talk over real NATS (on -nats-port) exactly as they
// do when deployed separately, so the nats CLI can watch the traffic too:
//
//	nats sub 'crash.>'
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"

	"crashgame/internal/app"
	"crashgame/internal/config"
	"crashgame/internal/gateway"
	"crashgame/internal/keeper"
)

func main() {
	cfg, finish := config.Bind(flag.CommandLine, os.Args[1:])
	if cfg.Game.StartingBalance == 0 {
		cfg.Game.StartingBalance = 1000_00 // nobody can play without one
	}
	if cfg.Game.Salt == "" {
		cfg.Game.Salt = "dev-salt"
	}
	flag.StringVar(&cfg.Dev.Addr, "addr", cfg.Dev.Addr, "address of the game page and WebSocket")
	flag.IntVar(&cfg.Dev.NATSPort, "nats-port", cfg.Dev.NATSPort, "embedded NATS port (-1 for any free port)")
	flag.IntVar(&cfg.Dev.Bots, "bots", cfg.Dev.Bots, "WebSocket bots playing alongside you")
	flag.Var(&cfg.Game.StartingBalance, "deposit", "starting balance in dollars, the same for every player and bot")
	flag.DurationVar(&cfg.Game.BettingWindow, "betting", cfg.Game.BettingWindow, "betting window")
	flag.BoolVar(&cfg.Dev.Fast, "fast", cfg.Dev.Fast, "speed the curve up 5x, so 2x comes at ~2.3s")
	flag.StringVar(&cfg.Database.URL, "db", cfg.Database.URL, "ledger database URL; empty keeps balances in memory")
	flag.StringVar(&cfg.Keeper.KMS, "kms", cfg.Keeper.KMS, "with -db, what seals the chain secret: local or vault")
	flag.Parse()
	finish()

	grant := int64(cfg.Game.StartingBalance)
	if grant < 10 {
		fmt.Fprintln(os.Stderr, "-deposit must be at least 0.10")
		os.Exit(2)
	}
	addr, dbURL := cfg.Dev.Addr, cfg.Database.URL
	log := cfg.Log.Logger()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	storeDir, keep, err := jetStreamDir(dbURL)
	if err != nil {
		log.Error("JetStream store", "err", err)
		os.Exit(1)
	}
	if !keep {
		defer os.RemoveAll(storeDir)
	}
	port := cfg.Dev.NATSPort
	if port > 0 {
		// Another NATS (say, docker compose's) may hold the port. Nothing
		// outside this process needs ours, so take any free port instead of
		// failing.
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
			log.Warn("NATS port in use; the embedded NATS will use a free port instead", "port", port, "err", err)
			port = -1
		} else {
			l.Close()
		}
	}
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: port, NoSigs: true, JetStream: true, StoreDir: storeDir})
	if err != nil {
		log.Error("starting NATS", "err", err)
		os.Exit(1)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		log.Error("the embedded NATS did not start", "port", port, "store", storeDir)
		os.Exit(1)
	}
	defer ns.Shutdown()
	log.Info("embedded NATS running", "url", ns.ClientURL(), "store", storeDir)

	round, _ := cfg.Game.Round() // validated by finish
	if cfg.Dev.Fast {
		round.Curve.K *= 5
	}

	var (
		wg     sync.WaitGroup
		failed atomic.Bool
	)
	run := func(name string, fn func(ctx context.Context) error) {
		wg.Go(func() {
			err := fn(ctx)
			if err == nil || ctx.Err() != nil && errors.Is(err, context.Canceled) {
				return // stopped because something else did
			}
			log.Error(name+" stopped", "err", err)
			failed.Store(true)
			stop()
		})
	}

	engNC, err := app.ConnectNATS(ns.ClientURL(), "dev-engine", log)
	if err != nil {
		log.Error("connecting to NATS", "err", err)
		os.Exit(1)
	}
	defer engNC.Close()
	gwNC, err := app.ConnectNATS(ns.ClientURL(), "dev-gateway", log)
	if err != nil {
		log.Error("connecting to NATS", "err", err)
		os.Exit(1)
	}
	defer gwNC.Close()

	var db *pgxpool.Pool
	if dbURL != "" {
		if db, err = app.ConnectDB(ctx, dbURL); err != nil {
			log.Error("connecting to the database", "err", err)
			os.Exit(1)
		}
		defer db.Close()
		ledgerNC, err := app.ConnectNATS(ns.ClientURL(), "dev-ledger", log)
		if err != nil {
			log.Error("connecting to NATS", "err", err)
			os.Exit(1)
		}
		defer ledgerNC.Close()
		run("ledger", func(ctx context.Context) error {
			return app.RunLedger(ctx, ledgerNC, db, app.LedgerOptions{
				Grant: grant, OrphanAge: cfg.Ledger.OrphanAge, AdoptStream: cfg.Ledger.AdoptStream, Logger: log,
			})
		})

		if cfg.Keeper.KMS == "local" && cfg.Keeper.LocalKey == "" {
			if cfg.Keeper.LocalKey, err = devSealKey(dbURL, log); err != nil {
				log.Error("the keeper's local key", "err", err)
				os.Exit(1)
			}
		}
		sealer, err := cfg.Keeper.Sealer()
		if err != nil {
			log.Error("KMS", "err", err)
			os.Exit(1)
		}
		keeperNC, err := app.ConnectNATS(ns.ClientURL(), "dev-keeper", log)
		if err != nil {
			log.Error("connecting to NATS", "err", err)
			os.Exit(1)
		}
		defer keeperNC.Close()
		run("keeper", func(ctx context.Context) error {
			return app.RunKeeper(ctx, keeperNC, keeper.Options{
				Game: cfg.Game.Name, Salt: cfg.Game.Salt, ChainLength: cfg.Game.ChainLength,
				DB: db, Sealer: sealer, Logger: log,
			})
		})
	}

	page := pageHandler()
	adminToken := cfg.Admin.Token
	if adminToken == "" {
		adminToken = randomToken()
	}
	run("gateway", func(ctx context.Context) error {
		return app.RunGateway(ctx, gwNC, app.GatewayOptions{
			Game: cfg.Game.Name, Addr: addr, Auth: gateway.DevAuth, Extra: page, Tuning: cfg.Gateway.Tuning(),
			AdminToken: adminToken, RoundLossCap: int64(cfg.Game.MaxRoundLoss), Logger: log,
		})
	})
	run("engine", func(ctx context.Context) error {
		return app.RunEngine(ctx, engNC, app.EngineOptions{
			Game: cfg.Game.Name, Round: round, BettingWindow: cfg.Game.BettingWindow, ChainLength: cfg.Game.ChainLength,
			Grant: grant, DB: db, LeaseTTL: cfg.Engine.LeaseTTL, Logger: log,
		})
	})
	for i := range cfg.Dev.Bots {
		wg.Go(func() { runBot(ctx, "ws://"+addr+"/ws", i, log) })
	}

	log.Info("open the game", "url", "http://"+addr, "bots", cfg.Dev.Bots, "deposit", "$"+cfg.Game.StartingBalance.String())
	if cfg.Admin.Token == "" {
		// Made up for this run: the link carries it so `make admin` can print it.
		log.Info("house dashboard", "url", "http://"+addr+"/admin#token="+adminToken)
	} else {
		// A configured token stays out of the logs.
		log.Info("house dashboard", "url", "http://"+addr+"/admin", "token", "admin.token")
	}
	<-ctx.Done()
	wg.Wait()
	if failed.Load() {
		ns.Shutdown()
		if !keep {
			os.RemoveAll(storeDir)
		}
		os.Exit(1)
	}
}

// jetStreamDir picks where the embedded NATS keeps its event stream. With a
// database it must outlive the process: the ledger's position counts events
// in that stream, and a fresh stream would leave the events after it
// unapplied. Each database gets its own directory, so two never share one.
// Without a database a temporary directory does, and keep is false.
func jetStreamDir(dbURL string) (dir string, keep bool, err error) {
	if dbURL == "" {
		dir, err = os.MkdirTemp("", "crashgame-jetstream-")
		return dir, false, err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", false, err
	}
	sum := sha256.Sum256([]byte(dbURL))
	dir = filepath.Join(cache, "crashgame", "jetstream-"+hex.EncodeToString(sum[:6]))
	return dir, true, os.MkdirAll(dir, 0o700)
}

// devSealKey returns the local key that seals the chain secret in dbURL's
// database, making one on first use. It is kept beside the event store, one
// per database, because a game sealed with it cannot be opened without it.
// It keeps the secret out of the database and its backups, which is the
// point here; production uses Vault (keeper.kms: vault).
func devSealKey(dbURL string, log *slog.Logger) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(dbURL))
	path := filepath.Join(cache, "crashgame", "seal-"+hex.EncodeToString(sum[:6])+".key")
	if b, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(b)), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	key := keeper.NewLocalKey()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) { // another run made it first
		b, err := os.ReadFile(path)
		return strings.TrimSpace(string(b)), err
	}
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(key + "\n"); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	log.Info("made a local key to seal the chain secret; the game cannot start without it", "path", path)
	return key, nil
}

// randomToken makes up an admin token for one run of cmd/dev.
func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
