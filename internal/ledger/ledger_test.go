package ledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/ledger"
	"crashgame/internal/wallet"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// testDB returns a pool on a fresh, migrated database. It needs a Postgres
// server: set CRASH_TEST_DATABASE_URL to a URL whose user may create
// databases, for example postgres://postgres:test@127.0.0.1:5432/postgres.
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
	if err := ledger.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

// testJetStream runs an in-process NATS server with JetStream.
func testJetStream(t *testing.T) (*nats.Conn, jetstream.JetStream, jetstream.Stream) {
	t.Helper()
	opts := natstest.DefaultTestOptions
	opts.Port = -1
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	ns := natstest.RunServer(&opts)
	t.Cleanup(ns.Shutdown)
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := bus.EnsureStream(context.Background(), js, bus.StreamConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return nc, js, stream
}

// mustGame creates a game as the keeper would, and joins it as an engine.
func mustGame(t *testing.T, db *pgxpool.Pool, game string) {
	t.Helper()
	ctx := context.Background()
	chain := fair.NewChain(100)
	err := ledger.CreateGame(ctx, db, ledger.Game{Name: game, Salt: "salt", Length: 100, Commitment: chain.Commitment(), Sealed: "test:sealed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.JoinGame(ctx, db, game, "salt"); err != nil {
		t.Fatal(err)
	}
}

func balance(t *testing.T, db *pgxpool.Pool, user string) int64 {
	t.Helper()
	b, _, err := ledger.Balance(context.Background(), db, user)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkBooks(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	if err := ledger.CheckInvariants(context.Background(), db); err != nil {
		t.Fatal(err)
	}
}

func bet(user, id string, amount int64) wallet.Transfer {
	return wallet.Transfer{Key: engine.DebitKey(user, id), Kind: wallet.KindBet, UserID: user, Amount: amount, BetID: id}
}

// ------------------------------------------------------------------ wallet

func TestWallet(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	var changes []wallet.Change
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{OnChange: func(c wallet.Change) { changes = append(changes, c) }})

	if err := w.Debit(ctx, bet("alice", "b0", 100)); !errors.Is(err, wallet.ErrInsufficientFunds) {
		t.Fatalf("bet with no money: %v", err)
	}
	if err := w.Deposit(ctx, "alice", 1000, "dep-1"); err != nil {
		t.Fatal(err)
	}
	if err := w.Deposit(ctx, "alice", 1000, "dep-1"); !errors.Is(err, wallet.ErrDuplicate) {
		t.Fatalf("repeated deposit: %v", err)
	}
	if err := w.Debit(ctx, bet("alice", "b1", 300)); err != nil {
		t.Fatal(err)
	}
	if err := w.Debit(ctx, bet("alice", "b1", 300)); !errors.Is(err, wallet.ErrDuplicate) {
		t.Fatalf("repeated bet: %v", err)
	}
	if err := w.Debit(ctx, bet("alice", "b2", 800)); !errors.Is(err, wallet.ErrInsufficientFunds) {
		t.Fatalf("overdraw: %v", err)
	}
	refund := wallet.Transfer{Key: engine.RefundKey("alice", "b1"), Kind: wallet.KindRefund, UserID: "alice", Amount: 300, BetID: "b1"}
	if err := w.Credit(ctx, refund); err != nil {
		t.Fatal(err)
	}
	payout := wallet.Transfer{Key: "payout:g:1:b1", Kind: wallet.KindPayout, UserID: "alice", Amount: 600, BetID: "b1"}
	if err := w.Credit(ctx, payout); !errors.Is(err, wallet.ErrDuplicate) {
		t.Fatalf("payout of a refunded bet must be refused: %v", err)
	}

	if got := balance(t, db, "alice"); got != 1000 {
		t.Errorf("balance %d, want 1000", got)
	}
	if len(changes) != 3 || changes[2].Balance != 1000 || changes[2].Version <= changes[1].Version {
		t.Errorf("balance changes: %+v", changes)
	}
	checkBooks(t, db)
}

func TestConcurrentBetsNeverOverdraw(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{})
	if err := w.Deposit(ctx, "bob", 1000, "dep"); err != nil {
		t.Fatal(err)
	}
	var ok, broke atomic.Int64
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			switch err := w.Debit(ctx, bet("bob", fmt.Sprint("b", i), 70)); {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, wallet.ErrInsufficientFunds):
				broke.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 14 || broke.Load() != 36 { // 14 × 70 = 980
		t.Errorf("%d bets went through and %d were refused; want 14 and 36", ok.Load(), broke.Load())
	}
	if got := balance(t, db, "bob"); got != 20 {
		t.Errorf("balance %d, want 20", got)
	}
	checkBooks(t, db)
}

func TestGameIsCreatedOnce(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	if _, err := ledger.JoinGame(ctx, db, "g", "salt"); !errors.Is(err, ledger.ErrNoGame) {
		t.Fatalf("join before the keeper created it: %v, want ErrNoGame", err)
	}
	a, b := fair.NewChain(50), fair.NewChain(999)
	for _, g := range []ledger.Game{
		{Name: "g", Salt: "salt", Length: 50, Commitment: a.Commitment(), Sealed: "first"},
		{Name: "g", Salt: "salt", Length: 999, Commitment: b.Commitment(), Sealed: "second"},
	} {
		if err := ledger.CreateGame(ctx, db, g); err != nil {
			t.Fatal(err)
		}
	}
	g, err := ledger.LoadGame(ctx, db, "g")
	if err != nil {
		t.Fatal(err)
	}
	if g.Commitment != a.Commitment() || g.Length != 50 || g.Sealed != "first" || g.Plain != nil {
		t.Errorf("a second create must change nothing: %+v", g)
	}
	joined, err := ledger.JoinGame(ctx, db, "g", "salt")
	if err != nil || joined.Sealed != "" || joined.Commitment != a.Commitment() {
		t.Errorf("join: %+v %v; the engine gets the public fields only", joined, err)
	}
	if _, err := ledger.JoinGame(ctx, db, "g", "other-salt"); err == nil {
		t.Error("changing the salt must be refused")
	}
	if err := ledger.CreateGame(ctx, db, ledger.Game{Name: "h", Salt: "s", Length: 5, Commitment: a.Commitment()}); err == nil {
		t.Error("a game without a sealed secret must be refused")
	}
	if n, _ := ledger.NextRound(ctx, db, "g"); n != 1 {
		t.Errorf("next round %d, want 1", n)
	}
	_ = ledger.OpenRound(ctx, db, "g", 1, 0)
	_ = ledger.OpenRound(ctx, db, "g", 2, 0)
	if n, _ := ledger.NextRound(ctx, db, "g"); n != 3 {
		t.Errorf("next round %d, want 3", n)
	}
}

func TestSealLegacyGame(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	chain := fair.NewChain(10)
	secret, _ := chain.Seed(10)
	_, err := db.Exec(ctx, `INSERT INTO games (game, chain_secret, chain_length, commitment, salt) VALUES ('g', $1, 10, $2, 'salt')`,
		secret.String(), chain.Commitment().String())
	if err != nil {
		t.Fatal(err)
	}
	g, err := ledger.LoadGame(ctx, db, "g")
	if err != nil || g.Plain == nil || *g.Plain != secret || g.Sealed != "" {
		t.Fatalf("legacy row: %+v %v", g, err)
	}
	if ok, err := ledger.SealGame(ctx, db, "g", secret, "sealed"); !ok || err != nil {
		t.Fatalf("seal: %v %v", ok, err)
	}
	if ok, _ := ledger.SealGame(ctx, db, "g", secret, "again"); ok {
		t.Error("a second seal must find nothing to seal")
	}
	var plain *string
	_ = db.QueryRow(ctx, `SELECT chain_secret FROM games WHERE game = 'g'`).Scan(&plain)
	if g, _ := ledger.LoadGame(ctx, db, "g"); plain != nil || g.Plain != nil || g.Sealed != "sealed" {
		t.Errorf("after sealing: plain %v, game %+v", plain, g)
	}
}

func TestReleaseSeed(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	release := func(round, token uint64) string {
		t.Helper()
		s, err := ledger.ReleaseSeed(ctx, db, "g", round, token, "test")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := ledger.ClaimGame(ctx, db, "g", 5); err != nil {
		t.Fatal(err)
	}
	if s := release(1, 5); s != "not_open" {
		t.Errorf("before round 1 opened: %s", s)
	}
	if err := ledger.OpenRound(ctx, db, "g", 1, 5); err != nil {
		t.Fatal(err)
	}
	if s := release(1, 4); s != "fenced" {
		t.Errorf("an older engine: %s", s)
	}
	if s := release(2, 5); s != "not_open" {
		t.Errorf("a round not yet opened: %s", s)
	}
	if s := release(1, 5); s != "ok" {
		t.Errorf("the open round: %s", s)
	}
	if s := release(1, 5); s != "ok" {
		t.Errorf("a retry: %s", s)
	}
	// A new engine claims the game. It may not take the round its
	// predecessor was given, and once it opens the next one, the old round
	// is no longer the newest.
	if err := ledger.ClaimGame(ctx, db, "g", 6); err != nil {
		t.Fatal(err)
	}
	if s := release(1, 5); s != "fenced" {
		t.Errorf("the replaced engine: %s", s)
	}
	if s := release(1, 6); s != "released" {
		t.Errorf("a round given to another engine: %s", s)
	}
	if err := ledger.OpenRound(ctx, db, "g", 2, 6); err != nil {
		t.Fatal(err)
	}
	if s := release(1, 6); s != "not_open" {
		t.Errorf("an older round: %s", s)
	}
	if s := release(2, 6); s != "ok" {
		t.Errorf("the new engine's round: %s", s)
	}
	if _, err := db.Exec(ctx, `UPDATE rounds SET status = 'ended' WHERE game = 'g' AND round = 2`); err != nil {
		t.Fatal(err)
	}
	if s := release(2, 6); s != "not_open" {
		t.Errorf("an ended round: %s", s)
	}
	var n int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM seed_releases WHERE game = 'g'`).Scan(&n)
	if n != 2 {
		t.Errorf("%d releases recorded, want 2", n)
	}
}

// ------------------------------------------------------------------ writer

// publish puts engine events on the stream as a given engine instance would.
func publish(t *testing.T, js jetstream.JetStream, instance string, seq *uint64, evs ...engine.Event) {
	t.Helper()
	for _, ev := range evs {
		*seq++
		env, err := bus.Encode(instance, *seq, ev)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(env)
		if _, err := js.Publish(context.Background(), "crash.g.events", b); err != nil {
			t.Fatal(err)
		}
	}
}

func startWriter(t *testing.T, db *pgxpool.Pool, stream jetstream.Stream) *ledger.Writer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := ledger.NewWriter(db, stream, ledger.WriterOptions{MaxWait: 50 * time.Millisecond, Logger: quiet})
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

func waitPosition(t *testing.T, w *ledger.Writer, stream jetstream.Stream) {
	t.Helper()
	info, err := stream.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := info.State.LastSeq
	deadline := time.Now().Add(5 * time.Second)
	for {
		pos, err := w.Position(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if pos >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("writer at %d, stream at %d", pos, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func placed(round uint64, user, id string, amount int64) engine.BetPlaced {
	return engine.BetPlaced{Round: round, Bet: engine.Bet{ID: id, Round: round, UserID: user, Amount: amount}}
}

func cashed(round uint64, user, id string, amount int64, x uint64) engine.CashedOut {
	return engine.CashedOut{Round: round, Bet: engine.Bet{ID: id, Round: round, UserID: user, Amount: amount,
		Status: engine.BetCashedOut, CashoutX100: x, Payout: amount * int64(x) / 100}}
}

func TestWriterAppliesEachEventOnce(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	_, js, stream := testJetStream(t)
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{})
	for _, u := range []string{"ann", "ben"} {
		if err := w.Deposit(ctx, u, 1000, "dep-"+u); err != nil {
			t.Fatal(err)
		}
	}
	// The engine debits stakes through the wallet, then publishes.
	_ = w.Debit(ctx, bet("ann", "a1", 100))
	_ = w.Debit(ctx, bet("ben", "b1", 200))
	_ = ledger.OpenRound(ctx, db, "g", 1, 0)

	var seq uint64
	publish(t, js, "inst-1", &seq,
		engine.RoundOpened{Round: 1},
		placed(1, "ann", "a1", 100),
		placed(1, "ben", "b1", 200),
		engine.RoundStarted{Round: 1},
		cashed(1, "ann", "a1", 100, 250),
		engine.RoundEnded{Round: 1, CrashX100: 300, Seed: fair.Seed{7}, Bets: 2, Wagered: 300, Paid: 250,
			Scheme: fair.SchemeClientSeeds, ClientSeeds: []fair.ClientSeed{{Player: "ann", Seed: "s1"}, {Player: "ben", Seed: "s2"}}},
	)
	writer := startWriter(t, db, stream)
	waitPosition(t, writer, stream)

	if got := balance(t, db, "ann"); got != 1150 {
		t.Errorf("ann %d, want 1150", got)
	}
	if got := balance(t, db, "ben"); got != 800 {
		t.Errorf("ben %d, want 800", got)
	}

	// The same payout event again (a republish that slipped past dedup),
	// plus a second writer racing the first: still paid once.
	publish(t, js, "inst-1", &seq, cashed(1, "ann", "a1", 100, 250))
	second := startWriter(t, db, stream)
	waitPosition(t, writer, stream)
	waitPosition(t, second, stream)
	if got := balance(t, db, "ann"); got != 1150 {
		t.Errorf("ann %d after duplicate event, want 1150", got)
	}

	var status, scheme string
	var crash int64
	var seeds []fair.ClientSeed
	err := db.QueryRow(ctx, `SELECT status, crash, scheme, client_seeds FROM rounds WHERE game='g' AND round=1`).Scan(&status, &crash, &scheme, &seeds)
	if err != nil {
		t.Fatal(err)
	}
	if status != "ended" || crash != 300 || scheme != fair.SchemeClientSeeds || len(seeds) != 2 || seeds[1] != (fair.ClientSeed{Player: "ben", Seed: "s2"}) {
		t.Errorf("round 1: %s at %d, scheme %q, seeds %v", status, crash, scheme, seeds)
	}
	checkBooks(t, db)
}

func TestInterruptedRoundIsVoided(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	_, js, stream := testJetStream(t)
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{})
	for _, u := range []string{"ann", "ben", "cat"} {
		_ = w.Deposit(ctx, u, 1000, "dep-"+u)
	}
	_ = w.Debit(ctx, bet("ann", "a1", 100))
	_ = w.Debit(ctx, bet("ben", "b1", 100))
	_ = w.Debit(ctx, bet("cat", "c1", 100)) // debited, but the engine died before placing it
	_ = ledger.OpenRound(ctx, db, "g", 1, 0)

	var seq uint64
	publish(t, js, "old", &seq,
		engine.RoundOpened{Round: 1},
		placed(1, "ann", "a1", 100),
		placed(1, "ben", "b1", 100),
		engine.RoundStarted{Round: 1},
		cashed(1, "ann", "a1", 100, 180),
		// The engine crashes here: no RoundEnded for round 1.
	)
	// A new engine instance resumes at round 2.
	_ = ledger.OpenRound(ctx, db, "g", 2, 0)
	seq = 0
	publish(t, js, "new", &seq, engine.RoundOpened{Round: 2})

	writer := startWriter(t, db, stream)
	waitPosition(t, writer, stream)

	if got := balance(t, db, "ann"); got != 1080 {
		t.Errorf("ann cashed out before the crash: %d, want 1080", got)
	}
	if got := balance(t, db, "ben"); got != 1000 {
		t.Errorf("ben's bet in the voided round should be refunded: %d, want 1000", got)
	}
	var status string
	_ = db.QueryRow(ctx, `SELECT status FROM rounds WHERE game='g' AND round=1`).Scan(&status)
	if status != "void" {
		t.Errorf("round 1 is %q, want void", status)
	}

	orphans, err := ledger.Orphans(ctx, db, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0].UserID != "cat" {
		t.Errorf("orphans: %+v, want cat's unplaced stake", orphans)
	}
	checkBooks(t, db)
}

func TestJetStreamPublisherSync(t *testing.T) {
	_, js, stream := testJetStream(t)
	pub, err := bus.NewJetStreamPublisher(js, "g", 0, quiet)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		pub.Publish(uint64(i+1), engine.RoundStarted{Round: uint64(i + 1)})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pub.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	info, _ := stream.Info(ctx)
	if info.State.Msgs != 200 {
		t.Errorf("stream has %d events after Sync, want 200", info.State.Msgs)
	}
	if err := pub.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// Money only comes back for a stake that went in, in the same game: a stray
// payout or refund (say, old events replayed into a new database) is refused.
func TestNoPayoutWithoutAStake(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	mustGame(t, db, "other")
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{})
	elsewhere := ledger.NewWallet(db, "other", ledger.WalletOptions{})
	if err := w.Deposit(ctx, "dan", 1000, "dep-dan"); err != nil {
		t.Fatal(err)
	}
	if err := w.Debit(ctx, bet("dan", "d1", 100)); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		w *ledger.Wallet
		t wallet.Transfer
	}{
		"payout of a bet never placed": {w, wallet.Transfer{Key: "payout:g:1:d9", Kind: wallet.KindPayout, UserID: "dan", Amount: 500, BetID: "d9"}},
		"payout of another's bet":      {w, wallet.Transfer{Key: "payout:g:1:d1-eve", Kind: wallet.KindPayout, UserID: "eve", Amount: 500, BetID: "d1"}},
		"payout in another game":       {elsewhere, wallet.Transfer{Key: "payout:other:1:d1", Kind: wallet.KindPayout, UserID: "dan", Amount: 500, BetID: "d1"}},
		"refund above the stake":       {w, wallet.Transfer{Key: engine.RefundKey("dan", "d1"), Kind: wallet.KindRefund, UserID: "dan", Amount: 200, BetID: "d1"}},
	} {
		if err := tc.w.Credit(ctx, tc.t); err == nil || errors.Is(err, wallet.ErrDuplicate) {
			t.Errorf("%s: got %v, want a refusal", name, err)
		}
	}
	if got := balance(t, db, "dan"); got != 900 {
		t.Errorf("dan %d, want 900", got)
	}
	// The real payout still goes through, once.
	if err := w.Credit(ctx, wallet.Transfer{Key: "payout:g:1:d1", Kind: wallet.KindPayout, UserID: "dan", Amount: 250, BetID: "d1"}); err != nil {
		t.Fatal(err)
	}
	if got := balance(t, db, "dan"); got != 1150 {
		t.Errorf("dan %d, want 1150", got)
	}
	checkBooks(t, db)
}
