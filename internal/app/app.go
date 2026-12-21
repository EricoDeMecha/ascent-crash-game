// Package app wires the processes: cmd/engined, cmd/gateway, cmd/ledger and
// cmd/dev all start through it.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/gateway"
	"crashgame/internal/keeper"
	"crashgame/internal/lease"
	"crashgame/internal/ledger"
	"crashgame/internal/wallet"
)

// ConnectNATS connects with settings suited to long-running services: it
// retries the first connection and reconnects forever, logging each change.
func ConnectNATS(url, name string, log *slog.Logger, opts ...nats.Option) (*nats.Conn, error) {
	base := []nats.Option{
		nats.Name(name),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(500 * time.Millisecond),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil { // nil means we closed the connection ourselves
				log.Warn("nats disconnected", "err", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) { log.Info("nats reconnected", "url", nc.ConnectedUrl()) }),
		nats.ErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, err error) {
			subject := ""
			if sub != nil {
				subject = sub.Subject
			}
			log.Error("nats error", "subject", subject, "err", err)
		}),
	}
	return nats.Connect(url, append(base, opts...)...)
}

// EngineOptions configures RunEngine.
type EngineOptions struct {
	Game          string
	Round         engine.RoundConfig // Round.Salt is the game's public salt
	BettingWindow time.Duration
	ChainLength   int   // rounds in the in-memory chain, without DB
	Grant         int64 // play money for each new player; 0 with real money
	// DB is the ledger database. With it, the game's keeper (RunKeeper) must
	// run too: it creates the game and releases each round's seed. Without
	// it the engine runs in dev mode: an in-memory wallet and chain, both
	// lost on restart, events on core NATS with no ledger, and no lease, so
	// it must be the only engine.
	DB     *pgxpool.Pool
	Stream bus.StreamConfig
	// LeaseTTL is how long the game stays down when its engine dies, before
	// a standby takes over. It is fixed when the lease bucket is created;
	// later values are ignored. Default lease.DefaultTTL.
	LeaseTTL time.Duration
	// Holder names this process in the lease, for operators. Default
	// hostname:pid.
	Holder string
	Logger *slog.Logger
}

// RunEngine runs one game's engine on nc until ctx is canceled.
//
// With a database, any number of engines may run for a game: they compete
// for its lease, one leads and the others stand by. A leader that loses its
// lease stops at once and stands by again; when ctx is canceled it finishes
// the running round (or aborts one still taking bets) and hands the lease
// straight to a standby.
func RunEngine(ctx context.Context, nc *nats.Conn, o EngineOptions) error {
	var err error
	if o.DB == nil {
		err = runMemoryEngine(ctx, nc, o)
	} else {
		err = runLeaseEngine(ctx, nc, o)
	}
	if ctx.Err() != nil {
		return nil // canceled, possibly mid-setup: that is a normal stop
	}
	return err
}

func runLeaseEngine(ctx context.Context, nc *nats.Conn, o EngineOptions) error {
	log := o.Logger
	if err := ledger.Migrate(ctx, o.DB); err != nil {
		return err
	}
	js, err := jetstream.New(nc, jetstream.WithPublishAsyncMaxPending(4096))
	if err != nil {
		return err
	}
	if _, err := bus.EnsureStream(ctx, js, o.Stream); err != nil {
		return fmt.Errorf("event stream: %w", err)
	}
	kv, err := lease.EnsureBucket(ctx, js, o.LeaseTTL, o.Stream.Replicas)
	if err != nil {
		return err
	}
	if o.Holder == "" {
		host, _ := os.Hostname()
		o.Holder = fmt.Sprintf("%s:%d", host, os.Getpid())
	}
	elector, err := lease.NewElector(ctx, kv, o.Game, o.Holder, log)
	if err != nil {
		return err
	}
	for {
		l, err := elector.Acquire(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		log.Info("leading the game", "game", o.Game, "token", l.Token(), "holder", o.Holder)
		err = lead(ctx, nc, js, l, o)
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if rerr := l.Release(relCtx); rerr != nil {
			log.Warn("releasing the lease failed; a standby takes over when it expires", "err", rerr)
		}
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, engine.ErrHalted), errors.Is(err, ledger.ErrFenced):
			log.Warn("no longer leading; standing by", "game", o.Game, "token", l.Token())
		default:
			return err
		}
	}
}

// lead runs the engine while l is held. It returns engine.ErrHalted or
// ledger.ErrFenced if the lease was lost, nil if ctx was canceled.
func lead(ctx context.Context, nc *nats.Conn, js jetstream.JetStream, l *lease.Lease, o EngineOptions) error {
	log := o.Logger.With("token", l.Token())
	token := l.Token()

	// halt closes when the lease is lost, or when Postgres says a newer
	// engine has claimed the game, whichever comes first.
	halt := make(chan struct{})
	var haltOnce sync.Once
	stop := func() { haltOnce.Do(func() { close(halt) }) }
	led := make(chan struct{})
	defer close(led)
	go func() {
		select {
		case <-l.Lost():
			stop()
		case <-led:
		}
	}()

	game, err := waitForGame(ctx, o)
	if err != nil {
		return err
	}
	// Fence out every older engine before reading where to resume: after
	// this, none of them can debit a stake or open a round.
	if err := ledger.ClaimGame(ctx, o.DB, o.Game, token); err != nil {
		return err
	}
	first, err := ledger.NextRound(ctx, o.DB, o.Game)
	if err != nil {
		return err
	}
	pub, err := bus.NewJetStreamPublisher(js, o.Game, token, log)
	if err != nil {
		return err
	}
	wal := ledger.NewWallet(o.DB, o.Game, ledger.WalletOptions{
		Grant: o.Grant, OnChange: ledger.PublishBalances(nc, log), Token: token, OnFenced: stop, Logger: log,
	})
	openRound := func(ctx context.Context, round uint64) error {
		err := ledger.OpenRound(ctx, o.DB, o.Game, round, token)
		if errors.Is(err, ledger.ErrFenced) {
			stop()
		}
		return err
	}
	subjects, err := bus.SubjectsFor(o.Game)
	if err != nil {
		return err
	}
	// The engine never holds the chain: the keeper releases each round's
	// seed once the round is recorded open, and the client checks it
	// against the commitment.
	seeds := keeper.NewClient(nc, subjects.Seed, keeper.ClientOptions{
		Token: token, Holder: o.Holder, Commitment: game.Commitment, OnFenced: stop,
	})
	log.Info("game ready; seeds come from the keeper", "game", o.Game, "rounds", game.Length, "commitment", game.Commitment.String(), "first_round", first)

	eng, err := engine.New(engine.Config{
		Round:         o.Round,
		BettingWindow: o.BettingWindow,
		FirstRound:    first,
		OpenRound:     openRound,
		Halt:          halt,
		Logger:        log,
	}, seeds, wal, pub) // payouts are applied by the ledger writer
	if err != nil {
		return err
	}
	srv, err := bus.Serve(nc, o.Game, eng, pub, bus.ServerConfig{Logger: log})
	if err != nil {
		return err
	}
	log.Info("engine running", "game", o.Game, "instance", pub.Instance())
	runErr := eng.Run(ctx)

	halted := errors.Is(runErr, engine.ErrHalted)
	if halted {
		// Nothing this engine has not yet recorded may be confirmed now:
		// its successor voids the round.
		pub.Abandon()
	}
	srv.Close()
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pub.Close(closeCtx); err != nil && !halted {
		log.Error("events still unacknowledged at shutdown", "err", err)
	}
	if errors.Is(runErr, context.Canceled) {
		return nil
	}
	return runErr
}

// waitForGame loads the game's public fields, waiting while the keeper has
// not created the game yet.
func waitForGame(ctx context.Context, o EngineOptions) (ledger.Game, error) {
	for i := 0; ; i++ {
		g, err := ledger.JoinGame(ctx, o.DB, o.Game, string(o.Round.Salt))
		if !errors.Is(err, ledger.ErrNoGame) {
			return g, err
		}
		if i%30 == 0 {
			o.Logger.Warn("waiting for the keeper to create the game", "game", o.Game)
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ledger.Game{}, ctx.Err()
		}
	}
}

// runMemoryEngine runs without a database: dev mode.
func runMemoryEngine(ctx context.Context, nc *nats.Conn, o EngineOptions) error {
	log := o.Logger
	log.Warn("no database: balances and the hash chain live in memory and are lost on restart; run only one engine")
	mem := wallet.NewFaucet(o.Grant)
	mem.OnChange = ledger.PublishBalances(nc, log)
	subs, err := serveMemoryBalances(nc, mem)
	if err != nil {
		return err
	}
	defer func() {
		for _, s := range subs {
			_ = s.Unsubscribe()
		}
	}()
	pub, err := bus.NewPublisher(nc, o.Game, log)
	if err != nil {
		return err
	}
	chain := fair.NewChain(o.ChainLength)
	log.Info("hash chain ready", "game", o.Game, "rounds", chain.Len(), "commitment", chain.Commitment().String(), "first_round", 1)
	eng, err := engine.New(engine.Config{
		Round:         o.Round,
		BettingWindow: o.BettingWindow,
		Logger:        log,
	}, engine.LocalSeeds(chain), mem, engine.WalletSettler(mem, pub, log)) // payouts credited in-process
	if err != nil {
		return err
	}
	srv, err := bus.Serve(nc, o.Game, eng, pub, bus.ServerConfig{Logger: log})
	if err != nil {
		return err
	}
	defer srv.Close()
	log.Info("engine running", "game", o.Game, "instance", pub.Instance())
	err = eng.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// serveMemoryBalances answers balance and leaderboard requests in dev mode,
// where the engine's in-memory wallet is the only record. Asking for a
// player's balance, which the gateway does when they connect, gives them
// their starting grant.
func serveMemoryBalances(nc *nats.Conn, mem *wallet.Faucet) ([]*nats.Subscription, error) {
	balances, err := nc.Subscribe(bus.SubjectBalanceGet, func(m *nats.Msg) {
		var req bus.BalanceRequest
		if json.Unmarshal(m.Data, &req) != nil || req.UserID == "" {
			return
		}
		mem.Join(req.UserID)
		bal, ver := mem.BalanceVersion(req.UserID)
		b, _ := json.Marshal(bus.BalanceUpdate{UserID: req.UserID, Balance: bal, Version: ver})
		_ = m.Respond(b)
	})
	if err != nil {
		return nil, err
	}
	board, err := nc.Subscribe(bus.SubjectLeaderboardGet, func(m *nats.Msg) {
		var req bus.LeaderboardRequest
		if json.Unmarshal(m.Data, &req) != nil {
			return
		}
		b, _ := json.Marshal(bus.RankBalances(mem.Balances(), req))
		_ = m.Respond(b)
	})
	if err != nil {
		_ = balances.Unsubscribe()
		return nil, err
	}
	return []*nats.Subscription{balances, board}, nil
}

// RunKeeper runs a game's keeper until ctx is canceled: it holds the chain
// secret, sealed at rest by o.Sealer, and releases each round's seed to the
// game's leading engine. See package keeper.
func RunKeeper(ctx context.Context, nc *nats.Conn, o keeper.Options) error {
	err := keeper.Run(ctx, nc, o)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// LedgerOptions configures RunLedger.
type LedgerOptions struct {
	Stream bus.StreamConfig
	// OrphanAge is how old an unplaced stake must be before it is reported.
	// Default 5 minutes.
	OrphanAge time.Duration
	// AdoptStream: see ledger.WriterOptions.
	AdoptStream bool
	// Grant, if positive, is play money every player gets when they first
	// connect (development and play-money games only). Use the engine's
	// Grant too, so a player who bets before connecting gets the same.
	Grant  int64
	Logger *slog.Logger
}

// RunLedger applies the event log to the database and answers balance
// requests, until ctx is canceled. Running two is safe: they take turns.
func RunLedger(ctx context.Context, nc *nats.Conn, db *pgxpool.Pool, o LedgerOptions) error {
	log := o.Logger
	if o.OrphanAge <= 0 {
		o.OrphanAge = 5 * time.Minute
	}
	if err := ledger.Migrate(ctx, db); err != nil {
		return err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	stream, err := bus.EnsureStream(ctx, js, o.Stream)
	if err != nil {
		return fmt.Errorf("event stream: %w", err)
	}
	notify := ledger.PublishBalances(nc, log)
	sub, err := ledger.ServeBalances(nc, db, o.Grant, log)
	if err != nil {
		return err
	}
	defer sub.Unsubscribe()
	boardSub, err := ledger.ServeLeaderboard(nc, db, log)
	if err != nil {
		return err
	}
	defer boardSub.Unsubscribe()
	adminSub, err := ledger.ServeAdmin(nc, db, ledger.AdminOptions{
		StreamLast: func(ctx context.Context) (uint64, error) {
			info, err := stream.Info(ctx)
			if err != nil {
				return 0, err
			}
			return info.State.LastSeq, nil
		},
		Logger: log,
	})
	if err != nil {
		return err
	}
	defer adminSub.Unsubscribe()

	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				refunds, err := ledger.RefundOrphans(ctx, db, o.OrphanAge)
				if err != nil {
					log.Warn("refunding unplaced stakes failed", "err", err)
				}
				for _, r := range refunds {
					if r.Status == "ok" {
						log.Warn("refunded a stake that was debited but never placed", "user", r.UserID, "bet", r.BetID, "amount", r.Amount)
						notify(wallet.Change{UserID: r.UserID, Balance: r.Balance, Version: r.Version})
					}
				}
				orphans, err := ledger.Orphans(ctx, db, o.OrphanAge)
				if err != nil {
					log.Warn("orphan check failed", "err", err)
				} else if len(orphans) > 0 {
					log.Error("stakes debited but never placed, and not yet provably so; is the ledger writer behind?",
						"count", len(orphans), "first_key", orphans[0].Key)
				}
			}
		}
	}()

	w := ledger.NewWriter(db, stream, ledger.WriterOptions{OnChange: notify, AdoptStream: o.AdoptStream, Logger: log})
	log.Info("ledger running")
	return w.Run(ctx)
}

// GatewayOptions configures RunGateway.
type GatewayOptions struct {
	Game   string
	Addr   string
	Auth   gateway.Authenticator
	Origin []string     // extra allowed browser origins
	Extra  http.Handler // optional, served at / (the game page)
	// Tuning holds the gateway's limits and intervals; zero values take
	// gateway defaults. Its Auth, Logger and (if Origin is set)
	// OriginPatterns are replaced by the fields here.
	Tuning   gateway.Config
	// AdminToken, if set, serves the admin dashboard's API under
	// /admin/api/ to requests bearing it. RoundLossCap is the game's
	// per-round loss cap, shown against the live exposure.
	AdminToken   string
	RoundLossCap int64
	Listener net.Listener // optional; otherwise listen on Addr
	Logger   *slog.Logger
}

// RunGateway serves WebSocket clients on Addr until ctx is canceled.
// Routes: /ws (the game), /healthz, and / if Extra is set.
func RunGateway(ctx context.Context, nc *nats.Conn, o GatewayOptions) error {
	client, err := bus.NewClient(nc, o.Game, 0)
	if err != nil {
		return err
	}
	gc := o.Tuning
	gc.Auth, gc.Logger = o.Auth, o.Logger
	if len(o.Origin) > 0 {
		gc.OriginPatterns = o.Origin
	}
	gw, err := gateway.New(gc, client)
	if err != nil {
		return err
	}
	sub, err := client.Subscribe(gw.HandleEnvelope)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Unsubscribe() }()
	bsub, err := client.SubscribeBalances(gw.HandleBalance)
	if err != nil {
		return err
	}
	defer func() { _ = bsub.Unsubscribe() }()

	mux := http.NewServeMux()
	mux.Handle("/ws", gw)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": nc.IsConnected(), "connections": gw.Connections()})
	})
	if o.AdminToken != "" {
		mux.Handle("/admin/api/", gw.AdminHandler(gateway.AdminOptions{
			Token:        o.AdminToken,
			RoundLossCap: o.RoundLossCap,
			Stats: func(ctx context.Context, req bus.AdminStatsRequest) (bus.AdminStats, error) {
				req.Game = o.Game
				return client.AdminStats(ctx, req)
			},
		}))
		mux.Handle("GET /admin", http.RedirectHandler("/admin.html", http.StatusFound))
	}
	if o.Extra != nil {
		mux.Handle("/", o.Extra)
	}
	hs := &http.Server{Addr: o.Addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	hubCtx, stopHub := context.WithCancel(context.Background())
	hubDone := make(chan struct{})
	go func() { defer close(hubDone); _ = gw.Run(hubCtx) }()

	errc := make(chan error, 1)
	if o.Listener != nil {
		go func() { errc <- hs.Serve(o.Listener) }()
	} else {
		go func() { errc <- hs.ListenAndServe() }()
	}
	o.Logger.Info("gateway listening", "addr", o.Addr, "game", o.Game)

	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	// Close clients first (the hub sends them a going-away close), then the server.
	stopHub()
	<-hubDone
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if serr := hs.Shutdown(shutdownCtx); serr != nil && err == nil {
		err = serr
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	return nil
}
