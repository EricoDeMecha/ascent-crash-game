package bus

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/wallet"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	at := time.Unix(1_700_000_000, 123_000_000).UTC()
	bet := engine.Bet{ID: "u/1", Round: 7, UserID: "u", Amount: 500, AutoCashout: 200, LimitX100: 200,
		Status: engine.BetCashedOut, CashoutX100: 200, Payout: 1000, Reason: engine.ReasonAuto}
	events := []engine.Event{
		engine.RoundOpened{Round: 7, At: at, BettingEnds: at.Add(time.Second), SeedHash: fair.Seed{1}},
		engine.BetPlaced{Round: 7, At: at, Bet: bet},
		engine.RoundStarted{Round: 7, At: at, K: 0.00006},
		engine.CashedOut{Round: 7, At: at, Bet: bet},
		engine.RoundEnded{Round: 7, At: at, CrashX100: 250, EndX100: 250, Seed: fair.Seed{2}, Bets: 1, Wagered: 500, Paid: 1000},
		engine.RoundAborted{Round: 8, At: at, Refunded: []engine.Bet{bet}},
	}
	for i, ev := range events {
		env, err := Encode("inst", uint64(i+1), ev)
		if err != nil {
			t.Fatal(err)
		}
		got, err := env.Event()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, ev) {
			t.Errorf("%s: round trip changed the event\n got %#v\nwant %#v", env.Type, got, ev)
		}
	}
}

func TestErrorCodes(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{engine.ErrBettingClosed, CodeBettingClosed},
		{fmt.Errorf("%w: amount 5 outside [10, 100]", engine.ErrInvalidBet), CodeInvalidBet},
		{errors.Join(engine.ErrAlreadyBet, errors.New("refund failed")), CodeAlreadyBet},
		{wallet.ErrInsufficientFunds, CodeInsufficientFunds},
		{errors.New("database exploded at 10.0.0.3"), CodeInternal},
	}
	for _, c := range cases {
		e := ToError(c.err)
		if e.Code != c.code {
			t.Errorf("%v: code %q, want %q", c.err, e.Code, c.code)
		}
		// The wire error must still match the sentinel on the far side.
		if c.code != CodeInternal && !errors.Is(e, unwrapSentinel(c.err)) {
			t.Errorf("%v: errors.Is lost across the wire", c.err)
		}
	}
	if ToError(errors.New("secret")).Message != "internal error" {
		t.Error("internal error details leaked")
	}
	if !errors.Is(&Error{Code: CodeBetNotActive}, engine.ErrBetNotActive) {
		t.Error("errors.Is should match a wire error to its sentinel")
	}
}

func unwrapSentinel(err error) error {
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.err
		}
	}
	return nil
}

func TestSubjects(t *testing.T) {
	s, err := SubjectsFor("main")
	if err != nil || s.Events != "crash.main.events" || s.Bet != "crash.main.cmd.bet" {
		t.Errorf("got %+v, %v", s, err)
	}
	for _, bad := range []string{"", "a.b", "a*", "a b", ">"} {
		if _, err := SubjectsFor(bad); err == nil {
			t.Errorf("%q accepted as a game name", bad)
		}
	}
}

func TestRankBalancesSharesRanksOnTies(t *testing.T) {
	lb := RankBalances(map[string]int64{"a": 500, "b": 900, "c": 500, "d": 100, "me": 100},
		LeaderboardRequest{Top: 3, Users: []string{"me", "ghost"}})
	if lb.Players != 5 {
		t.Errorf("players %d", lb.Players)
	}
	want := []Standing{{"b", 900, 1}, {"a", 500, 2}, {"c", 500, 2}}
	if !slices.Equal(lb.Top, want) {
		t.Errorf("top %+v, want %+v", lb.Top, want)
	}
	if len(lb.Users) != 1 || lb.Users[0] != (Standing{"me", 100, 4}) {
		t.Errorf("users %+v", lb.Users)
	}
}
