package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"crashgame/internal/app"
	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/gateway"
	"crashgame/internal/keeper"
	"crashgame/internal/ledger"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func fastConfig() engine.RoundConfig {
	c := engine.DefaultRoundConfig()
	c.Curve = engine.Curve{K: 0.01} // 2x at ~69ms
	c.MaxMultiplier = 2000
	c.Salt = []byte("app-test")
	return c
}

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	admin := os.Getenv("CRASH_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("CRASH_TEST_DATABASE_URL not set; see README for running the Postgres tests")
	}
	ctx := context.Background()
	root, err := pgxpool.New(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("crashtest_%d", rand.Uint64())
	if _, err := root.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	db, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		root.Close()
	})
	return db
}

// seedGame stores a chain whose round 1 crashes between 3.5x and 20x, so the
// test knows what to expect.
func seedGame(t *testing.T, db *pgxpool.Pool) (*fair.Chain, uint64) {
	t.Helper()
	ctx := context.Background()
	if err := ledger.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg := fastConfig()
	for i := range 100_000 {
		secret := fair.Seed{byte(i), byte(i >> 8), 0xa9}
		chain := fair.ChainFrom(secret, 100)
		s1, _ := chain.Seed(1)
		if c := fair.CrashPoint(s1, cfg.Salt, cfg.EdgeBP); c >= 350 && c < 2000 {
			_, err := db.Exec(ctx, `INSERT INTO games (game, chain_secret, chain_length, commitment, salt) VALUES ('main', $1, 100, $2, $3)`,
				secret.String(), chain.Commitment().String(), string(cfg.Salt))
			if err != nil {
				t.Fatal(err)
			}
			return chain, c
		}
	}
	t.Fatal("no suitable chain")
	return nil, 0
}

// startKeeper runs the game's keeper. seedGame's row keeps the secret in
// plain text, as games did before the keeper, so the keeper seals it first.
func startKeeper(t *testing.T, ctx context.Context, nc *nats.Conn, db *pgxpool.Pool) {
	t.Helper()
	sealer, err := keeper.NewLocalSealer([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		err := app.RunKeeper(ctx, nc, keeper.Options{
			Game: "main", Salt: string(fastConfig().Salt), ChainLength: 100, DB: db, Sealer: sealer, Logger: quiet,
		})
		if err != nil {
			t.Errorf("keeper: %v", err)
		}
	}()
}

type client struct {
	t    *testing.T
	conn *websocket.Conn
	in   chan map[string]any

	mu      sync.Mutex
	balance int64 // newest balance message, by version
	version int64
}

// waitBalanceMsg waits until the newest balance pushed to the client is want.
func (c *client) waitBalanceMsg(want int64) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		got := c.balance
		c.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("client balance %d, want %d", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func dial(t *testing.T, addr, user string) *client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+addr+"/ws?user="+user, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, conn: conn, in: make(chan map[string]any, 4096), version: -1}
	go func() {
		defer close(c.in)
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			if m["type"] == "balance" {
				c.mu.Lock()
				if v := num(m, "version"); v >= c.version {
					c.balance, c.version = num(m, "balance"), v
				}
				c.mu.Unlock()
			}
			c.in <- m
		}
	}()
	t.Cleanup(func() { _ = conn.CloseNow() })
	return c
}

func (c *client) send(v any) {
	b, _ := json.Marshal(v)
	if err := c.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) waitFor(match func(m map[string]any) bool, what string) map[string]any {
	c.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				c.t.Fatalf("connection closed waiting for %s", what)
			}
			if match(m) {
				return m
			}
		case <-timeout:
			c.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func typ(t string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["type"] == t }
}

func num(m map[string]any, k string) int64 { f, _ := m[k].(float64); return int64(f) }

// waitBalance waits until the ledger shows want for user.
func waitBalance(t *testing.T, db *pgxpool.Pool, user string, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, _, err := ledger.Balance(context.Background(), db, user)
		if err != nil {
			t.Fatal(err)
		}
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: ledger balance %d, want %d", user, got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLedgerEndToEnd runs the deployed shape in-process: NATS with JetStream,
// the engine on the Postgres wallet, the ledger writer and a gateway, with
// players over WebSockets. Then it restarts the engine.
func TestLedgerEndToEnd(t *testing.T) {
	db := testDB(t)
	chain, crash := seedGame(t, db)

	opts := natstest.DefaultTestOptions
	opts.Port = -1
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	ns := natstest.RunServer(&opts)
	t.Cleanup(ns.Shutdown)
	connect := func(name string) *nats.Conn {
		nc, err := app.ConnectNATS(ns.ClientURL(), name, quiet)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		return nc
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ledgerDone := make(chan error, 1)
	go func() {
		ledgerDone <- app.RunLedger(ctx, connect("ledger"), db, app.LedgerOptions{Grant: 10_000, Logger: quiet})
	}()

	startKeeper(t, ctx, connect("keeper"), db)
	engineOpts := app.EngineOptions{
		Game: "main", Round: fastConfig(), BettingWindow: 500 * time.Millisecond, ChainLength: 100,
		Grant: 10_000, DB: db, Logger: quiet,
	}
	engCtx, stopEngine := context.WithCancel(ctx)
	engineDone := make(chan error, 1)
	go func() { engineDone <- app.RunEngine(engCtx, connect("engine-1"), engineOpts) }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gwDone := make(chan error, 1)
	go func() {
		gwDone <- app.RunGateway(ctx, connect("gateway"), app.GatewayOptions{
			Game: "main", Addr: ln.Addr().String(), Auth: gateway.DevAuth, Listener: ln, Logger: quiet,
			AdminToken: "s3cret",
		})
	}()
	addr := ln.Addr().String()

	alice, bob := dial(t, addr, "alice"), dial(t, addr, "bob")
	for _, c := range []*client{alice, bob} {
		c.waitFor(func(m map[string]any) bool {
			return (m["type"] == "round_opened" && num(m, "round") == 1) ||
				((m["type"] == "hello" || m["type"] == "state") && m["synced"] == true && num(m, "round") == 1 && m["phase"] == "betting")
		}, "round 1 betting")
	}

	alice.send(map[string]any{"type": "bet", "id": "a1", "amount": 1000, "auto_cashout": 150})
	if r := alice.waitFor(typ("result"), "alice's result"); r["ok"] != true {
		t.Fatalf("alice bet: %v", r)
	}
	bob.send(map[string]any{"type": "bet", "id": "b1", "amount": 2000})
	if r := bob.waitFor(typ("result"), "bob's result"); r["ok"] != true {
		t.Fatalf("bob bet: %v", r)
	}
	// The stake is in Postgres before the reply: 10,000 granted − 1,000.
	waitBalance(t, db, "alice", 9_000)
	alice.waitBalanceMsg(9_000)

	bob.waitFor(typ("round_started"), "round 1 start")
	bob.send(map[string]any{"type": "cashout", "id": "c1", "bet": "b1"})
	r := bob.waitFor(typ("result"), "bob's cash-out")
	if r["ok"] != true {
		t.Fatalf("bob cash-out: %v", r)
	}
	bobPayout := num(r["bet"].(map[string]any), "payout")

	end := alice.waitFor(typ("round_ended"), "round 1 end")
	if num(end, "crash") != int64(crash) {
		t.Errorf("crash %d, want %d", num(end, "crash"), crash)
	}

	// Payouts arrive through JetStream and the ledger writer.
	waitBalance(t, db, "alice", 9_000+1_500)
	waitBalance(t, db, "bob", 8_000+bobPayout)
	alice.waitBalanceMsg(10_500)

	// A player who only watches gets the same starting balance on connecting,
	// and everyone gets the standings.
	carol := dial(t, addr, "carol")
	carol.waitBalanceMsg(10_000)
	board := carol.waitFor(typ("leaderboard"), "the standings")
	you, _ := board["you"].(map[string]any)
	top, _ := board["top"].([]any)
	if num(board, "players") != 3 || you["user"] != "carol" || len(top) != 3 {
		t.Errorf("standings: %v", board)
	} else if first := top[0].(map[string]any); first["user"] != "alice" || num(first, "balance") != 10_500 || num(first, "rank") != 1 {
		t.Errorf("leader: %v", first)
	}

	var status string
	var stored int64
	waitRound := time.Now().Add(5 * time.Second)
	for status != "ended" && time.Now().Before(waitRound) {
		_ = db.QueryRow(context.Background(), `SELECT status, crash FROM rounds WHERE game='main' AND round=1`).Scan(&status, &stored)
		time.Sleep(20 * time.Millisecond)
	}
	if status != "ended" || stored != int64(crash) {
		t.Errorf("round 1 in the ledger: %q at %d", status, stored)
	}

	// The house dashboard's figures, from the ledger through the gateway.
	stats := adminStats(t, addr, "s3cret")
	paid := 1_500 + bobPayout
	// Empty rounds keep ending meanwhile; only round 1 had bets.
	if stats.All.Rounds < 1 || stats.All.Bets != 2 || stats.All.Wagered != 3_000 || stats.All.Paid != paid || stats.Day != stats.All {
		t.Errorf("totals: all %+v day %+v, want 2 bets, 3000 wagered, %d paid", stats.All, stats.Day, paid)
	}
	if n := len(stats.Rounds); n == 0 || int64(n) != stats.All.Rounds || stats.Rounds[n-1].Round != 1 ||
		stats.Rounds[n-1].Crash != crash || stats.Rounds[n-1].Wagered != 3_000 {
		t.Errorf("rounds: %+v", stats.Rounds)
	}
	if p := stats.Players; p.Total != 3 || p.Deposited != 30_000 || p.Balances != 30_000-3_000+paid {
		t.Errorf("players: %+v", p)
	}
	if len(stats.Winners) == 0 || stats.Winners[0].User != "alice" || stats.Winners[0].Balance-stats.Winners[0].Deposited != 500 {
		t.Errorf("winners: %+v", stats.Winners)
	}
	if len(stats.BigWins) == 0 || stats.BigWins[0].Round != 1 {
		t.Errorf("big wins: %+v", stats.BigWins)
	}
	if stats.Audit.BooksSum != 0 || stats.Audit.HouseAccount != 3_000-paid {
		t.Errorf("audit: %+v, want books 0 and house %d", stats.Audit, 3_000-paid)
	}
	if stats.Health.LedgerSeq == 0 || stats.Health.StreamSeq < stats.Health.LedgerSeq || stats.Health.EngineToken == 0 {
		t.Errorf("health: %+v", stats.Health)
	}

	// Restart the engine. It must continue the same chain after the last
	// round it opened, never replaying a seed.
	alice.waitFor(typ("round_opened"), "round 2")
	stopEngine()
	if err := <-engineDone; err != nil {
		t.Fatalf("engine: %v", err)
	}
	var lastOpened int64
	_ = db.QueryRow(context.Background(), `SELECT MAX(round) FROM rounds WHERE game='main'`).Scan(&lastOpened)

	engineDone2 := make(chan error, 1)
	eng2Ctx, stopEngine2 := context.WithCancel(ctx)
	go func() { engineDone2 <- app.RunEngine(eng2Ctx, connect("engine-2"), engineOpts) }()
	resumed := alice.waitFor(func(m map[string]any) bool {
		return (m["type"] == "round_opened" || m["type"] == "state" && m["synced"] == true) && num(m, "round") > lastOpened
	}, "a round from the restarted engine")
	if got := num(resumed, "round"); got != lastOpened+1 {
		t.Errorf("restarted engine opened round %d, want %d", got, lastOpened+1)
	}
	if seed, ok := resumed["seed_hash"].(string); ok {
		want, _ := chain.Seed(uint64(lastOpened))
		if seed != want.String() {
			t.Error("restarted engine is not continuing the stored chain")
		}
	}

	stopEngine2()
	if err := <-engineDone2; err != nil {
		t.Fatalf("engine 2: %v", err)
	}
	cancel()
	for _, ch := range []chan error{ledgerDone, gwDone} {
		if err := <-ch; err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}
	if err := ledger.CheckInvariants(context.Background(), db); err != nil {
		t.Error(err)
	}

	// The keeper sealed the plain-text secret, and handed out one seed per
	// round the engines opened: never one ahead.
	var plain, sealed *string
	_ = db.QueryRow(context.Background(), `SELECT chain_secret, chain_sealed FROM games WHERE game = 'main'`).Scan(&plain, &sealed)
	if plain != nil || sealed == nil || !strings.HasPrefix(*sealed, "local:v1:") {
		t.Errorf("chain secret: plain %v, sealed %v", plain, sealed)
	}
	var releases, opened, ahead int
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM seed_releases WHERE game = 'main'`).Scan(&releases)
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM rounds WHERE game = 'main'`).Scan(&opened)
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM seed_releases s WHERE NOT EXISTS
		(SELECT 1 FROM rounds r WHERE r.game = s.game AND r.round = s.round)`).Scan(&ahead)
	if releases == 0 || releases > opened || ahead != 0 {
		t.Errorf("%d seeds released for %d rounds opened, %d for rounds never opened", releases, opened, ahead)
	}
}

func adminStats(t *testing.T, addr, token string) bus.AdminStats {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+addr+"/admin/api/stats", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin stats: status %d", resp.StatusCode)
	}
	var s bus.AdminStats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s
}
