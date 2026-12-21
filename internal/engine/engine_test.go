package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"crashgame/internal/fair"
	"crashgame/internal/wallet"
)

// Engine tests run on the real clock with a fast curve: 2x at ~69ms.
func fastConfig() RoundConfig {
	c := DefaultRoundConfig()
	c.Curve = Curve{K: 0.01}
	c.MaxMultiplier = 2000
	c.Salt = []byte("engine-test")
	return c
}

// chainWhere finds a deterministic chain whose round 1 crash point satisfies ok.
func chainWhere(t *testing.T, cfg RoundConfig, ok func(crash uint64) bool) (*fair.Chain, uint64) {
	t.Helper()
	for i := range 100_000 {
		ch := fair.ChainFrom(fair.Seed{byte(i), byte(i >> 8), byte(i >> 16)}, 5)
		seed, _ := ch.Seed(1)
		if c := fair.CrashPoint(seed, cfg.Salt, cfg.EdgeBP); ok(c) {
			return ch, c
		}
	}
	t.Fatal("no suitable chain found")
	return nil, 0
}

type harness struct {
	eng    *Engine
	wallet *wallet.Memory
	events chan Event
	cancel context.CancelFunc
	runErr chan error
}

func startEngine(t *testing.T, chain *fair.Chain, users ...string) *harness {
	t.Helper()
	w := wallet.NewMemory()
	for _, u := range users {
		w.Deposit(u, 10_000)
	}
	events := make(chan Event, 1024)
	sink := WalletSettler(w, SinkFunc(func(_ uint64, e Event) { events <- e }), nil)
	eng, err := New(Config{Round: fastConfig(), BettingWindow: 150 * time.Millisecond}, LocalSeeds(chain), w, sink)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{eng: eng, wallet: w, events: events, cancel: cancel, runErr: make(chan error, 1)}
	go func() { h.runErr <- eng.Run(ctx) }()
	t.Cleanup(func() { h.stop(t) })
	return h
}

func (h *harness) stop(t *testing.T) error {
	t.Helper()
	h.cancel()
	select {
	case err, ok := <-h.runErr:
		if ok {
			close(h.runErr)
		}
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not stop")
		return nil
	}
}

func waitFor[T Event](t *testing.T, ch <-chan Event, match func(T) bool) T {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if e, ok := ev.(T); ok && (match == nil || match(e)) {
				return e
			}
		case <-timeout:
			var zero T
			t.Fatalf("timed out waiting for %T", zero)
			return zero
		}
	}
}

func round1[T Event](e T) bool { return e.RoundID() == 1 }

func TestEngineSettlesARound(t *testing.T) {
	ctx := context.Background()
	chain, crash := chainWhere(t, fastConfig(), func(c uint64) bool { return c >= 350 && c < 2000 })
	h := startEngine(t, chain, "auto15", "auto3", "manual", "rider")

	for _, q := range []BetRequest{
		{ID: "b1", UserID: "auto15", Amount: 1000, AutoCashout: 150},
		{ID: "b2", UserID: "auto3", Amount: 1000, AutoCashout: 300},
		{ID: "b3", UserID: "manual", Amount: 1000},
		{ID: "b4", UserID: "rider", Amount: 1000},
	} {
		if _, err := h.eng.PlaceBet(ctx, q); err != nil {
			t.Fatalf("place %s: %v", q.ID, err)
		}
	}

	waitFor(t, h.events, round1[RoundStarted])
	manual, err := h.eng.Cashout(ctx, "manual", "b3")
	if err != nil {
		t.Fatalf("manual cash-out: %v", err)
	}
	if manual.CashoutX100 < 100 || manual.CashoutX100 >= crash {
		t.Errorf("manual cash-out at %s with crash %s", FormatX(manual.CashoutX100), FormatX(crash))
	}

	end := waitFor(t, h.events, round1[RoundEnded])
	if end.CrashX100 != crash {
		t.Errorf("crashed at %d, chain says %d", end.CrashX100, crash)
	}
	if !fair.Verify(end.Seed, chain.Commitment()) {
		t.Error("revealed seed does not verify against the commitment")
	}
	if err := h.stop(t); !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v", err)
	}

	want := map[string]int64{
		"auto15": 10_500,
		"auto3":  12_000,
		"manual": 9_000 + manual.Payout,
		"rider":  9_000,
	}
	for u, bal := range want {
		if got := h.wallet.Balance(u); got != bal {
			t.Errorf("%s: balance %d, want %d", u, got, bal)
		}
	}
	if house := 40_000 - h.wallet.Total(); house != end.Wagered-end.Paid {
		t.Errorf("money not conserved: house %d, round says %d", house, end.Wagered-end.Paid)
	}
}

func TestLateBetIsRefunded(t *testing.T) {
	ctx := context.Background()
	chain, _ := chainWhere(t, fastConfig(), func(c uint64) bool { return c >= 500 })
	h := startEngine(t, chain, "u")

	waitFor(t, h.events, round1[RoundStarted])
	_, err := h.eng.PlaceBet(ctx, BetRequest{ID: "late", UserID: "u", Amount: 1000})
	if !errors.Is(err, ErrBettingClosed) {
		t.Fatalf("got %v, want ErrBettingClosed", err)
	}
	if got := h.wallet.Balance("u"); got != 10_000 {
		t.Errorf("balance %d after rejected bet, want 10000", got)
	}
}

func TestRetriedBetIsDebitedOnce(t *testing.T) {
	ctx := context.Background()
	chain, _ := chainWhere(t, fastConfig(), func(c uint64) bool { return c >= 200 })
	h := startEngine(t, chain, "u")

	req := BetRequest{ID: "b", UserID: "u", Amount: 1000, AutoCashout: 150}
	a, err1 := h.eng.PlaceBet(ctx, req)
	b, err2 := h.eng.PlaceBet(ctx, req)
	if err1 != nil || err2 != nil || a != b {
		t.Fatalf("retry: %v %v, %+v vs %+v", err1, err2, a, b)
	}
	if got := h.wallet.Balance("u"); got != 9_000 {
		t.Errorf("balance %d, want 9000", got)
	}

	// A second, different bet in the same round is rejected and refunded,
	// and retrying that rejected request never sneaks it in.
	other := BetRequest{ID: "b2", UserID: "u", Amount: 500}
	if _, err := h.eng.PlaceBet(ctx, other); !errors.Is(err, ErrAlreadyBet) {
		t.Errorf("second bet: %v", err)
	}
	if _, err := h.eng.PlaceBet(ctx, other); !errors.Is(err, ErrDuplicateRequest) {
		t.Errorf("retried rejected bet: %v", err)
	}
	if got := h.wallet.Balance("u"); got != 9_000 {
		t.Errorf("balance %d after rejected bets, want 9000", got)
	}
}

func TestInsufficientFunds(t *testing.T) {
	chain, _ := chainWhere(t, fastConfig(), func(uint64) bool { return true })
	h := startEngine(t, chain, "u")
	_, err := h.eng.PlaceBet(context.Background(), BetRequest{ID: "b", UserID: "broke", Amount: 1000})
	if !errors.Is(err, wallet.ErrInsufficientFunds) {
		t.Fatalf("got %v", err)
	}
}

func TestShutdownDuringBettingRefunds(t *testing.T) {
	chain, _ := chainWhere(t, fastConfig(), func(uint64) bool { return true })
	h := startEngine(t, chain, "u")
	if _, err := h.eng.PlaceBet(context.Background(), BetRequest{ID: "b", UserID: "u", Amount: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := h.stop(t); !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v", err)
	}
	waitFor(t, h.events, round1[RoundAborted])
	if got := h.wallet.Balance("u"); got != 10_000 {
		t.Errorf("balance %d after abort, want 10000", got)
	}
	if _, err := h.eng.Cashout(context.Background(), "u", "b"); !errors.Is(err, ErrStopped) {
		t.Errorf("command after stop: %v", err)
	}
}

func TestEventsAreNumberedAndSnapshotsLineUp(t *testing.T) {
	ctx := context.Background()
	chain, _ := chainWhere(t, fastConfig(), func(c uint64) bool { return c >= 300 })
	w := wallet.NewMemory()
	w.Deposit("u", 10_000)
	type numbered struct {
		seq uint64
		ev  Event
	}
	events := make(chan numbered, 1024)
	eng, err := New(Config{Round: fastConfig(), BettingWindow: 150 * time.Millisecond}, LocalSeeds(chain), w,
		SinkFunc(func(seq uint64, ev Event) { events <- numbered{seq, ev} }))
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- eng.Run(runCtx) }()
	defer func() { cancel(); <-done }()

	if _, err := eng.PlaceBet(ctx, BetRequest{ID: "b", UserID: "u", Amount: 1000, AutoCashout: 150}); err != nil {
		t.Fatal(err)
	}
	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Round != 1 || snap.Phase != PhaseBetting || len(snap.Bets) != 1 || snap.Bets[0].Round != 1 {
		t.Fatalf("snapshot: %+v", snap)
	}
	if want := chain.Commitment(); snap.SeedHash != want {
		t.Error("round 1's seed hash should be the chain commitment")
	}

	// Numbers run 1, 2, 3… and the snapshot sits exactly after event Seq.
	for want := uint64(1); ; want++ {
		n := <-events
		if n.seq != want {
			t.Fatalf("event %T numbered %d, want %d", n.ev, n.seq, want)
		}
		if n.seq == snap.Seq {
			if _, ok := n.ev.(BetPlaced); !ok {
				t.Fatalf("snapshot taken after %T, want after the BetPlaced", n.ev)
			}
		}
		if _, ok := n.ev.(RoundEnded); ok {
			break
		}
	}
	for n := range events {
		if e, ok := n.ev.(RoundOpened); ok && e.Round == 2 {
			break
		}
	}
	snap, err = eng.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.History) != 1 || snap.History[0].Round != 1 || !fair.Verify(snap.History[0].Seed, chain.Commitment()) {
		t.Errorf("history after round 1: %+v", snap.History)
	}
}

// A halted engine stops mid-round at once: it neither finishes nor aborts
// the round, publishes nothing more and refunds nothing (its successor voids
// the round), and takes no more commands.
func TestHaltStopsMidRound(t *testing.T) {
	for _, phase := range []Phase{PhaseBetting, PhaseRunning} {
		t.Run(phase.String(), func(t *testing.T) {
			cfg := fastConfig()
			chain, _ := chainWhere(t, cfg, func(c uint64) bool { return c >= 1000 }) // runs ~230ms
			w := wallet.NewMemory()
			w.Deposit("u", 10_000)
			events := make(chan Event, 1024)
			halt := make(chan struct{})
			eng, err := New(Config{Round: cfg, BettingWindow: 150 * time.Millisecond, Halt: halt}, LocalSeeds(chain), w,
				SinkFunc(func(_ uint64, e Event) { events <- e }))
			if err != nil {
				t.Fatal(err)
			}
			runErr := make(chan error, 1)
			go func() { runErr <- eng.Run(context.Background()) }()

			if _, err := eng.PlaceBet(context.Background(), BetRequest{ID: "b", UserID: "u", Amount: 1000}); err != nil {
				t.Fatal(err)
			}
			if phase == PhaseRunning {
				waitFor(t, events, round1[RoundStarted])
			}
			close(halt)
			select {
			case err := <-runErr:
				if !errors.Is(err, ErrHalted) {
					t.Fatalf("Run returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("engine did not halt")
			}
			for len(events) > 0 {
				switch ev := (<-events).(type) {
				case RoundEnded, RoundAborted, CashedOut:
					t.Errorf("published %T after halting", ev)
				}
			}
			if got := w.Balance("u"); got != 9_000 {
				t.Errorf("balance %d; the stake stays debited for the successor to refund", got)
			}
			if _, err := eng.Cashout(context.Background(), "u", "b"); !errors.Is(err, ErrStopped) {
				t.Errorf("command after halt: %v", err)
			}
		})
	}
}

// flakySeeds fails the first n requests with err, then serves chain.
type flakySeeds struct {
	chain *fair.Chain
	err   error
	n     int
	calls int
}

func (f *flakySeeds) Seed(ctx context.Context, round uint64) (fair.Seed, error) {
	f.calls++ // only Run's goroutine calls it
	if f.calls <= f.n {
		return fair.Seed{}, f.err
	}
	return f.chain.Seed(round)
}

func TestEngineWaitsForAnUnavailableSeed(t *testing.T) {
	chain, _ := chainWhere(t, fastConfig(), func(uint64) bool { return true })
	seeds := &flakySeeds{chain: chain, err: fmt.Errorf("keeper down: %w", ErrSeedUnavailable), n: 1}
	events := make(chan Event, 1024)
	eng, err := New(Config{Round: fastConfig(), BettingWindow: 150 * time.Millisecond},
		seeds, wallet.NewMemory(), SinkFunc(func(_ uint64, e Event) { events <- e }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go func() { _ = eng.Run(ctx) }()
	opened := waitFor(t, events, round1[RoundOpened])
	if took := time.Since(start); took < 900*time.Millisecond {
		t.Errorf("round 1 opened after %v, before the retry", took)
	}
	want, _ := chain.Seed(1)
	if opened.SeedHash != want.Hash() {
		t.Error("round 1 opened with the wrong seed")
	}
}

func TestEngineStopsOnABadSeedSource(t *testing.T) {
	chain, _ := chainWhere(t, fastConfig(), func(uint64) bool { return true })
	bad := errors.New("the seed does not chain to the commitment")
	eng, err := New(Config{Round: fastConfig(), BettingWindow: 150 * time.Millisecond},
		&flakySeeds{chain: chain, err: bad, n: 1}, wallet.NewMemory(), SinkFunc(func(uint64, Event) {
			t.Error("an event was published without a seed")
		}))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- eng.Run(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, bad) {
			t.Errorf("Run: %v, want the source's error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run kept going after a permanent seed error")
	}
}
