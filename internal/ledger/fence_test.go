package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/ledger"
	"crashgame/internal/wallet"
)

// Once a newer engine claims the game, the old one can neither take stakes
// nor open rounds, and cannot claim the game back.
func TestReplacedEngineIsFenced(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	if err := ledger.ClaimGame(ctx, db, "g", 5); err != nil {
		t.Fatal(err)
	}
	fenced := 0
	old := ledger.NewWallet(db, "g", ledger.WalletOptions{Token: 5, OnFenced: func() { fenced++ }})
	if err := old.Deposit(ctx, "ann", 1000, "dep-ann"); err != nil {
		t.Fatal(err)
	}
	if err := old.Debit(ctx, bet("ann", "a1", 100)); err != nil {
		t.Fatalf("stake from the current engine: %v", err)
	}
	if err := ledger.OpenRound(ctx, db, "g", 1, 5); err != nil {
		t.Fatal(err)
	}

	if err := ledger.ClaimGame(ctx, db, "g", 9); err != nil {
		t.Fatal(err)
	}
	err := old.Debit(ctx, bet("ann", "a2", 100))
	if !errors.Is(err, ledger.ErrFenced) || !errors.Is(err, engine.ErrStopped) || fenced != 1 {
		t.Errorf("stake from the replaced engine: %v (OnFenced called %d times)", err, fenced)
	}
	if err := ledger.OpenRound(ctx, db, "g", 2, 5); !errors.Is(err, ledger.ErrFenced) {
		t.Errorf("round opened by the replaced engine: %v", err)
	}
	if err := ledger.ClaimGame(ctx, db, "g", 7); !errors.Is(err, ledger.ErrFenced) {
		t.Errorf("claim with an older token: %v", err)
	}
	if got := balance(t, db, "ann"); got != 900 {
		t.Errorf("ann %d, want 900", got)
	}

	current := ledger.NewWallet(db, "g", ledger.WalletOptions{Token: 9})
	if err := current.Debit(ctx, bet("ann", "a3", 100)); err != nil {
		t.Errorf("stake from the new engine: %v", err)
	}
	if err := ledger.OpenRound(ctx, db, "g", 2, 9); err != nil {
		t.Errorf("round opened by the new engine: %v", err)
	}
	checkBooks(t, db)
}

// A claim waits for a stake that is past its check, so no stake from the
// old engine can land after the claim returns.
func TestClaimWaitsForAStakeInFlight(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	if err := ledger.ClaimGame(ctx, db, "g", 5); err != nil {
		t.Fatal(err)
	}
	// The old engine's debit, paused right after its check.
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var holds bool
	if err := tx.QueryRow(ctx, `SELECT ledger_engine_holds('g', 5)`).Scan(&holds); err != nil || !holds {
		t.Fatalf("check: %v %v", holds, err)
	}
	claimed := make(chan error, 1)
	go func() { claimed <- ledger.ClaimGame(ctx, db, "g", 9) }()
	select {
	case err := <-claimed:
		t.Fatalf("claim returned (%v) while a stake was in flight", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-claimed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("claim still waiting after the stake finished")
	}
}

// Events a replaced engine gets into the log after its successor took over
// must not move money wrongly: its late bet is refunded, its late cash-out
// cannot pay a refunded stake, and its round stays void.
func TestLateEventsFromAReplacedEngine(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	_, js, stream := testJetStream(t)

	// The old engine (token 5) opens round 1 and takes ann's stake.
	if err := ledger.ClaimGame(ctx, db, "g", 5); err != nil {
		t.Fatal(err)
	}
	old := ledger.NewWallet(db, "g", ledger.WalletOptions{Token: 5})
	_ = old.Deposit(ctx, "ann", 1000, "dep-ann")
	if err := ledger.OpenRound(ctx, db, "g", 1, 5); err != nil {
		t.Fatal(err)
	}
	if err := old.Debit(ctx, bet("ann", "a1", 100)); err != nil {
		t.Fatal(err)
	}

	// It stalls before publishing BetPlaced. The new engine (token 9) takes
	// over and opens round 2, which voids round 1.
	if err := ledger.ClaimGame(ctx, db, "g", 9); err != nil {
		t.Fatal(err)
	}
	if err := ledger.OpenRound(ctx, db, "g", 2, 9); err != nil {
		t.Fatal(err)
	}
	var oldSeq, newSeq uint64
	publish(t, js, "old", &oldSeq, engine.RoundOpened{Round: 1})
	publish(t, js, "new", &newSeq, engine.RoundOpened{Round: 2})

	// The old engine wakes up and carries on with round 1.
	publish(t, js, "old", &oldSeq,
		placed(1, "ann", "a1", 100),
		engine.RoundStarted{Round: 1},
		cashed(1, "ann", "a1", 100, 500),
		engine.RoundEnded{Round: 1, CrashX100: 900, Seed: fair.Seed{3}, Bets: 1, Wagered: 100, Paid: 500},
	)
	w := startWriter(t, db, stream)
	waitPosition(t, w, stream)

	if got := balance(t, db, "ann"); got != 1000 {
		t.Errorf("ann %d, want 1000: the stake refunded, the late cash-out not paid", got)
	}
	var status string
	if err := db.QueryRow(ctx, `SELECT status FROM rounds WHERE game = 'g' AND round = 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "void" {
		t.Errorf("round 1 is %s, want void", status)
	}
	checkBooks(t, db)
}

// A stake with no round is refunded only once the ledger can prove it will
// never be placed: a round opened well after the debit has been closed.
func TestOrphanedStakesAreRefundedOnlyWhenProvable(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{})
	for _, u := range []string{"ann", "ben", "cat"} {
		_ = w.Deposit(ctx, u, 1000, "dep-"+u)
	}
	for _, s := range []struct{ user, bet string }{{"ann", "a1"}, {"ben", "b1"}, {"cat", "c1"}} {
		if err := w.Debit(ctx, bet(s.user, s.bet, 100)); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// ann's and ben's stakes are 10 minutes old; ben's was placed in round 1.
	// cat's is recent.
	exec(`UPDATE transfers SET created_at = now() - interval '10 minutes' WHERE key IN ('bet:ann:a1', 'bet:ben:b1')`)
	exec(`INSERT INTO rounds (game, round, opened_at) VALUES ('g', 1, now() - interval '10 minutes')`)
	exec(`UPDATE transfers SET round = 1 WHERE key = 'bet:ben:b1'`)

	refund := func() []ledger.Refund {
		t.Helper()
		r, err := ledger.RefundOrphans(ctx, db, 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Round 2 opened 30s after the debits: too soon to prove anything.
	exec(`INSERT INTO rounds (game, round, opened_at, status) VALUES ('g', 2, now() - interval '9 minutes 30 seconds', 'ended')`)
	if r := refund(); len(r) != 0 {
		t.Fatalf("refunded on a round opened within the margin: %+v", r)
	}
	// Round 3 opened well after, but the writer has not closed it.
	exec(`INSERT INTO rounds (game, round, opened_at) VALUES ('g', 3, now() - interval '8 minutes')`)
	if r := refund(); len(r) != 0 {
		t.Fatalf("refunded before the writer closed a later round: %+v", r)
	}
	if o, _ := ledger.Orphans(ctx, db, 5*time.Minute); len(o) != 1 || o[0].UserID != "ann" {
		t.Fatalf("orphan report: %+v", o)
	}
	// Once it has, ann's stake is provably orphaned. ben's was placed and
	// cat's is too recent.
	exec(`UPDATE rounds SET status = 'ended' WHERE game = 'g' AND round = 3`)
	r := refund()
	if len(r) != 1 || r[0].UserID != "ann" || r[0].Status != "ok" || r[0].Balance != 1000 {
		t.Fatalf("refunds: %+v", r)
	}
	if r := refund(); len(r) != 0 {
		t.Fatalf("refunded twice: %+v", r)
	}
	if o, _ := ledger.Orphans(ctx, db, 5*time.Minute); len(o) != 0 {
		t.Errorf("still reported: %+v", o)
	}
	// If the engine that took the stake turns up after all, its refund is
	// a no-op.
	if err := w.Credit(ctx, wallet.Transfer{Key: engine.RefundKey("ann", "a1"), Kind: wallet.KindRefund, UserID: "ann", Amount: 100, BetID: "a1"}); !errors.Is(err, wallet.ErrDuplicate) {
		t.Errorf("engine's own refund after the automatic one: %v", err)
	}
	for user, want := range map[string]int64{"ann": 1000, "ben": 900, "cat": 900} {
		if got := balance(t, db, user); got != want {
			t.Errorf("%s %d, want %d", user, got, want)
		}
	}
	checkBooks(t, db)
}

// Every player gets the same starting grant exactly once, whether their
// first contact is connecting (a balance request) or betting.
func TestStartingGrantAndLeaderboard(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	nc, _, _ := testJetStream(t)
	sub, err := ledger.ServeBalances(nc, db, 5000, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	client, err := bus.NewClient(nc, "g", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 { // connecting again grants nothing more
		b, err := client.Balance(ctx, "zed")
		if err != nil || b.Balance != 5000 {
			t.Fatalf("zed on connect: %+v %v", b, err)
		}
	}
	// A player who bets before ever connecting gets the same, once.
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{Grant: 5000})
	if err := w.Debit(ctx, bet("yan", "y1", 1000)); err != nil {
		t.Fatal(err)
	}
	if b, _ := client.Balance(ctx, "yan"); b.Balance != 4000 {
		t.Errorf("yan %d, want 4000", b.Balance)
	}
	if err := w.Debit(ctx, bet("zed", "z1", 500)); err != nil {
		t.Fatal(err)
	}
	if got := balance(t, db, "zed"); got != 4500 {
		t.Errorf("zed %d, want 4500", got)
	}
	_, _ = client.Balance(ctx, "xia") // 5000, top of the table

	// The SQL ranking agrees with the in-memory one.
	req := bus.LeaderboardRequest{Top: 2, Users: []string{"yan", "nobody"}}
	got, err := ledger.Leaderboard(ctx, db, req)
	if err != nil {
		t.Fatal(err)
	}
	want := bus.RankBalances(map[string]int64{"xia": 5000, "zed": 4500, "yan": 4000}, req)
	if gb, wb := fmt.Sprint(got), fmt.Sprint(want); gb != wb {
		t.Errorf("leaderboard %s, want %s", gb, wb)
	}
	checkBooks(t, db)
}
