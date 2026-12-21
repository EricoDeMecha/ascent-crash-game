package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"crashgame/internal/fair"
)

var t0 = time.Unix(1_000_000, 0)

func roundCfg() RoundConfig {
	c := DefaultRoundConfig()
	c.MaxBet = 100_000
	return c
}

// testRound builds a round with a chosen crash point instead of a seeded one.
func testRound(t *testing.T, crash uint64, cfg RoundConfig, reqs ...BetRequest) *Round {
	t.Helper()
	r := newRound(1, fair.Seed{}, crash, cfg)
	for _, q := range reqs {
		if _, _, err := r.PlaceBet(q, t0); err != nil {
			t.Fatalf("place %s: %v", q.ID, err)
		}
	}
	return r
}

func bet(id string, amount int64, auto uint64) BetRequest {
	return BetRequest{ID: id, UserID: "user-" + id, Amount: amount, AutoCashout: auto}
}

func mustBet(t *testing.T, r *Round, id string) Bet {
	t.Helper()
	b, ok := r.Bet(id)
	if !ok {
		t.Fatalf("no bet %s", id)
	}
	return b
}

func TestAutoCashoutWinsWhenTargetAtOrBelowCrash(t *testing.T) {
	r := testRound(t, 200, roundCfg(),
		bet("low", 1000, 150),
		bet("exact", 1000, 200),
		bet("over", 1000, 201),
	)
	r.Start(t0)
	evs := r.Advance(t0.Add(time.Hour))
	if r.Phase() != PhaseEnded {
		t.Fatal("round should have ended")
	}

	for id, want := range map[string]int64{"low": 1500, "exact": 2000, "over": 0} {
		b := mustBet(t, r, id)
		if b.Payout != want {
			t.Errorf("%s: payout %d, want %d (status %v)", id, b.Payout, want, b.Status)
		}
	}
	if b := mustBet(t, r, "exact"); b.Reason != ReasonAuto || b.CashoutX100 != 200 {
		t.Errorf("exact: got %+v", b)
	}
	if b := mustBet(t, r, "over"); b.Status != BetLost {
		t.Errorf("over: status %v, want lost", b.Status)
	}

	// Events: two cash-outs in ascending order, then the crash, last.
	if len(evs) != 3 {
		t.Fatalf("got %d events, want 3: %#v", len(evs), evs)
	}
	first, second := evs[0].(CashedOut), evs[1].(CashedOut)
	if first.Bet.ID != "low" || second.Bet.ID != "exact" || !first.At.Before(second.At) {
		t.Errorf("cash-outs out of order: %v then %v", first.Bet.ID, second.Bet.ID)
	}
	end := evs[2].(RoundEnded)
	if end.CrashX100 != 200 || end.Wagered != 3000 || end.Paid != 3500 {
		t.Errorf("bad RoundEnded: %+v", end)
	}
}

func TestManualCashoutUsesServerTime(t *testing.T) {
	cfg := roundCfg()
	r := testRound(t, 500, cfg, bet("a", 1000, 0), bet("b", 1000, 0))
	r.Start(t0)

	at := cfg.Curve.TimeTo(200) + time.Millisecond
	b, _, err := r.Cashout("user-a", "a", t0.Add(at))
	if err != nil {
		t.Fatal(err)
	}
	if b.CashoutX100 != cfg.Curve.At(at) || b.CashoutX100 < 200 || b.CashoutX100 > 201 {
		t.Errorf("cashed out at %s, want the curve's value just past 2.00x", FormatX(b.CashoutX100))
	}
	if b.Payout != 1000*int64(b.CashoutX100)/100 || b.Reason != ReasonManual {
		t.Errorf("bad settlement: %+v", b)
	}

	if _, _, err := r.Cashout("user-a", "a", t0.Add(at+time.Second)); !errors.Is(err, ErrBetNotActive) {
		t.Errorf("second cash-out: got %v, want ErrBetNotActive", err)
	}
	if _, _, err := r.Cashout("user-a", "b", t0.Add(at)); !errors.Is(err, ErrNoSuchBet) {
		t.Errorf("cash-out of another user's bet: got %v, want ErrNoSuchBet", err)
	}

	// A request that arrives exactly at the crash instant loses.
	b, evs, err := r.Cashout("user-b", "b", t0.Add(cfg.Curve.TimeTo(500)))
	if !errors.Is(err, ErrBetNotActive) || b.Status != BetLost {
		t.Errorf("cash-out at the crash: got %v %v, want lost", b.Status, err)
	}
	if _, ok := evs[len(evs)-1].(RoundEnded); !ok {
		t.Error("the late cash-out should have surfaced the crash event")
	}
}

func TestInstantBust(t *testing.T) {
	r := testRound(t, 100, roundCfg(), bet("a", 1000, MinCashout), bet("b", 1000, 0))
	evs := r.Start(t0)
	if r.Phase() != PhaseEnded {
		t.Fatal("a 1.00x round should end at its start")
	}
	if _, ok := evs[len(evs)-1].(RoundEnded); !ok {
		t.Fatal("Start should include the crash event")
	}
	for _, b := range r.Bets() {
		if b.Status != BetLost {
			t.Errorf("%s: %v, want lost", b.ID, b.Status)
		}
	}
	if _, _, err := r.Cashout("user-b", "b", t0); !errors.Is(err, ErrBetNotActive) {
		t.Errorf("got %v, want ErrBetNotActive", err)
	}
}

func TestMaxMultiplierCapPaysEveryoneStillIn(t *testing.T) {
	cfg := roundCfg()
	cfg.MaxMultiplier = 1000 // 10x
	r := testRound(t, 5000, cfg, bet("ride", 1000, 0), bet("early", 1000, 300))
	r.Start(t0)
	evs := r.Advance(t0.Add(time.Hour))

	if b := mustBet(t, r, "ride"); b.CashoutX100 != 1000 || b.Reason != ReasonLimit || b.Payout != 10_000 {
		t.Errorf("ride: %+v", b)
	}
	if b := mustBet(t, r, "early"); b.CashoutX100 != 300 || b.Reason != ReasonAuto {
		t.Errorf("early: %+v", b)
	}
	end := evs[len(evs)-1].(RoundEnded)
	if end.CrashX100 != 5000 || end.EndX100 != 1000 {
		t.Errorf("end event: crash %d, end %d", end.CrashX100, end.EndX100)
	}
}

func TestMaxProfitCap(t *testing.T) {
	cfg := roundCfg()
	cfg.MaxProfit = 1000 // a 1000 bet may profit at most 1000, so 2.00x
	r := testRound(t, 300, cfg, bet("a", 1000, 500))
	if b := mustBet(t, r, "a"); b.LimitX100 != 200 {
		t.Fatalf("limit %s, want 2.00x", FormatX(b.LimitX100))
	}
	r.Start(t0)
	r.Advance(t0.Add(time.Hour))
	if b := mustBet(t, r, "a"); b.Payout != 2000 || b.Reason != ReasonLimit {
		t.Errorf("got %+v", b)
	}
}

func TestBettingRules(t *testing.T) {
	r := testRound(t, 500, roundCfg(), bet("a", 1000, 200))

	b, evs, err := r.PlaceBet(bet("a", 1000, 200), t0)
	if err != nil || b.ID != "a" || len(evs) != 0 {
		t.Errorf("identical replay: %v %v %v", b, evs, err)
	}
	if _, _, err := r.PlaceBet(bet("a", 9999, 200), t0); !errors.Is(err, ErrBetIDConflict) {
		t.Errorf("changed replay: got %v", err)
	}
	if _, _, err := r.PlaceBet(BetRequest{ID: "a2", UserID: "user-a", Amount: 1000}, t0); !errors.Is(err, ErrAlreadyBet) {
		t.Errorf("second bet: got %v", err)
	}
	for _, q := range []BetRequest{bet("x", 1000, 100), bet("y", 1, 0), bet("z", 10_000_000, 0), {ID: "", UserID: "u", Amount: 100}} {
		if _, _, err := r.PlaceBet(q, t0); !errors.Is(err, ErrInvalidBet) {
			t.Errorf("%+v: got %v, want ErrInvalidBet", q, err)
		}
	}
	if _, _, err := r.Cashout("user-a", "a", t0); !errors.Is(err, ErrRoundNotRunning) {
		t.Errorf("cash-out during betting: got %v", err)
	}

	r.Start(t0)
	if _, _, err := r.PlaceBet(bet("late", 1000, 0), t0); !errors.Is(err, ErrBettingClosed) {
		t.Errorf("late bet: got %v", err)
	}
	if _, ok := r.RevealedSeed(); ok {
		t.Error("seed revealed before the crash")
	}
}

func TestAbortRefundsAndKeepsSeedSecret(t *testing.T) {
	r := testRound(t, 500, roundCfg(), bet("a", 1000, 0))
	refunded, ev := r.Abort(t0)
	if len(refunded) != 1 || refunded[0].Status != BetRefunded {
		t.Fatalf("refunded: %+v", refunded)
	}
	if _, ok := ev.(RoundAborted); !ok {
		t.Fatalf("event %T", ev)
	}
	if _, ok := r.RevealedSeed(); ok {
		t.Error("an aborted round must not reveal its seed")
	}
}

func TestCurveRoundTrip(t *testing.T) {
	c := Curve{K: 0.00006}
	for _, x := range []uint64{101, 150, 200, 1000, 123456, 100_000_000} {
		d := c.TimeTo(x)
		if got := c.At(d - time.Microsecond); got >= x {
			t.Errorf("At just before TimeTo(%d) = %d, want < %d", x, got, x)
		}
		if got := c.At(d + time.Millisecond); got < x {
			t.Errorf("At just after TimeTo(%d) = %d, want ≥ %d", x, got, x)
		}
	}
}

func capCfg(loss int64) RoundConfig {
	c := roundCfg()
	c.MaxRoundLoss = loss
	return c
}

func TestRoundLossCapCashesEveryoneOut(t *testing.T) {
	// 3,000 riding with room for 2,000 of loss: the cap is at
	// 100·(2000+3000)/3000 = 166 (1.66x), well before the 5x crash.
	r := testRound(t, 500, capCfg(2000), bet("a", 1000, 0), bet("b", 1000, 0), bet("c", 1000, 300))
	r.Start(t0)
	evs := r.Advance(t0.Add(time.Hour))
	for _, id := range []string{"a", "b", "c"} {
		b := mustBet(t, r, id)
		if b.Status != BetCashedOut || b.CashoutX100 != 166 || b.Reason != ReasonLimit || b.Payout != 1660 {
			t.Errorf("%s: %+v", id, b)
		}
	}
	end := evs[len(evs)-1].(RoundEnded)
	if end.CrashX100 != 500 || end.Paid-end.Wagered != 1980 {
		t.Errorf("round end %+v: loss %d", end, end.Paid-end.Wagered)
	}
}

func TestEarlierCashoutsRaiseTheCap(t *testing.T) {
	// The cap starts at 133. a's auto cash-out at 1.20x leaves 2,000 riding
	// with 2,800 of room: 140. b cashes out by hand at 1.25x, leaving 1,000
	// riding with 1,550 of room: 155, where the loss is exactly the cap.
	r := testRound(t, 1000, capCfg(1000), bet("a", 1000, 120), bet("b", 1000, 0), bet("c", 1000, 0))
	r.Start(t0)
	at125 := t0.Add(r.cfg.Curve.TimeTo(125) + time.Millisecond)
	if _, _, err := r.Cashout("user-b", "b", at125); err != nil {
		t.Fatal(err)
	}
	if b := mustBet(t, r, "b"); b.CashoutX100 != 125 || b.Reason != ReasonManual {
		t.Fatalf("b: %+v", b)
	}
	r.Advance(t0.Add(time.Hour))
	if c := mustBet(t, r, "c"); c.CashoutX100 != 155 || c.Reason != ReasonLimit {
		t.Errorf("c: %+v", c)
	}
	if loss := r.paid - r.wagered; loss != 1000 {
		t.Errorf("loss %d, want exactly the cap", loss)
	}
}

func TestCrashBeforeTheCapChangesNothing(t *testing.T) {
	r := testRound(t, 150, capCfg(2000), bet("a", 1000, 0), bet("b", 1000, 0), bet("c", 1000, 0))
	r.Start(t0)
	r.Advance(t0.Add(time.Hour))
	for _, id := range []string{"a", "b", "c"} {
		if b := mustBet(t, r, id); b.Status != BetLost {
			t.Errorf("%s: %+v", id, b)
		}
	}
}

// Whatever players do, a round never loses more than the cap.
func TestRoundLossNeverExceedsTheCap(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	cfg := capCfg(50_000)
	for i := range 3000 {
		crash := uint64(100 + rng.IntN(5000))
		r := newRound(uint64(i), fair.Seed{}, crash, cfg)
		for j := range 1 + rng.IntN(40) {
			auto := uint64(0)
			if rng.IntN(2) == 0 {
				auto = uint64(101 + rng.IntN(3000))
			}
			id := fmt.Sprint(j)
			if _, _, err := r.PlaceBet(BetRequest{ID: id, UserID: id, Amount: int64(10 + rng.IntN(20_000)), AutoCashout: auto}, t0); err != nil {
				t.Fatal(err)
			}
		}
		r.Start(t0)
		for now := t0; r.Phase() != PhaseEnded; now = now.Add(time.Duration(1+rng.IntN(400)) * time.Millisecond) {
			r.Advance(now)
			if rng.IntN(4) == 0 && r.Phase() == PhaseRunning {
				id := fmt.Sprint(rng.IntN(40))
				_, _, _ = r.Cashout(id, id, now)
			}
			if loss := r.paid - r.wagered; loss > cfg.MaxRoundLoss {
				t.Fatalf("round %d: loss %d over the cap %d", i, loss, cfg.MaxRoundLoss)
			}
		}
	}
}

// endOf plays a started round to its end and returns the RoundEnded event.
func endOf(t *testing.T, r *Round, evs []Event, start time.Time) RoundEnded {
	t.Helper()
	evs = append(evs, r.Advance(start.Add(time.Hour))...)
	for _, ev := range evs {
		if e, ok := ev.(RoundEnded); ok {
			return e
		}
	}
	t.Fatal("the round did not end")
	return RoundEnded{}
}

func TestClientSeededRound(t *testing.T) {
	cfg := fastConfig()
	cfg.ClientSeeds = true
	seed := fair.Seed{9, 9}
	start := time.Unix(1_700_000_000, 0)
	r := NewRound(1, seed, cfg)
	for _, b := range []struct{ user, seed string }{
		{"a", "s1"}, {"b", ""}, {"c", "s3"}, {"d", "s4"}, {"e", "s5"},
	} {
		if _, _, err := r.PlaceBet(BetRequest{ID: b.user, UserID: b.user, Amount: 100, ClientSeed: b.seed}, start); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.PlaceBet(BetRequest{ID: "x", UserID: "x", Amount: 100, ClientSeed: "not a seed"}, start); !errors.Is(err, ErrInvalidBet) {
		t.Errorf("a malformed client seed: %v, want ErrInvalidBet", err)
	}
	// A retry of an accepted bet changes nothing, whatever seed it carries.
	if _, evs, err := r.PlaceBet(BetRequest{ID: "e", UserID: "e", Amount: 100, ClientSeed: "other"}, start); err != nil || evs != nil {
		t.Errorf("retry: %v %v", evs, err)
	}

	end := endOf(t, r, r.Start(start), start)
	want := []fair.ClientSeed{{Player: "a", Seed: "s1"}, {Player: "c", Seed: "s3"}, {Player: "d", Seed: "s4"}}
	if !slices.Equal(end.ClientSeeds, want) || end.Scheme != fair.SchemeClientSeeds {
		t.Errorf("seeds %v, scheme %q", end.ClientSeeds, end.Scheme)
	}
	if crash := fair.ClientSeedsCrash(seed, want, cfg.EdgeBP); end.CrashX100 != crash {
		t.Errorf("crash %d, want %d from the server seed and the first three client seeds", end.CrashX100, crash)
	}

	// Nobody bets: the server seed alone makes the crash point.
	empty := NewRound(2, seed, cfg)
	e := endOf(t, empty, empty.Start(start), start)
	if e.ClientSeeds != nil || e.CrashX100 != fair.ClientSeedsCrash(seed, nil, cfg.EdgeBP) {
		t.Errorf("empty round: %+v", e)
	}

	// The salted scheme is unchanged.
	cfg.ClientSeeds = false
	salted := NewRound(3, seed, cfg)
	s := endOf(t, salted, salted.Start(start), start)
	if s.Scheme != fair.SchemeSalted || s.CrashX100 != fair.CrashPoint(seed, cfg.Salt, cfg.EdgeBP) {
		t.Errorf("salted round: %+v", s)
	}
}
