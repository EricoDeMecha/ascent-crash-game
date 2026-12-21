// Command demo runs the live Engine on the real clock with a few bots, on a
// sped-up curve, and checks each revealed seed against the hash chain.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"time"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/wallet"
)

var bots = []string{"ana", "ben", "chen", "dara", "eli", "fern"}

const startingBalance = 100_00 // $100 each

func main() {
	rounds := flag.Int("rounds", 4, "rounds to play")
	flag.Parse()

	cfg := engine.DefaultRoundConfig()
	cfg.Curve = engine.Curve{K: 0.0004} // 2x at ~1.7s, 10x at ~5.8s
	cfg.MaxMultiplier = 50 * fair.One
	cfg.Salt = []byte("demo-public-salt")

	chain := fair.NewChain(1000)
	w := wallet.NewMemory()
	for _, b := range bots {
		w.Deposit(b, startingBalance)
	}

	control := make(chan engine.Event, 64)
	var out sync.Mutex
	say := func(format string, a ...any) {
		out.Lock()
		defer out.Unlock()
		fmt.Printf(format+"\n", a...)
	}
	// The sink runs on the engine's actor goroutine, one event at a time, so
	// its state needs no lock. main reads it only after Run has returned.
	var (
		prevLink = chain.Commitment()
		house    int64
		inPlay   []string
	)
	printer := engine.SinkFunc(func(_ uint64, ev engine.Event) {
		switch e := ev.(type) {
		case engine.RoundOpened:
			say("\n── round %d ── betting open for %s (seed hash %.12s…)", e.Round, e.BettingEnds.Sub(e.At).Round(time.Millisecond), e.SeedHash)
			inPlay = inPlay[:0]
		case engine.BetPlaced:
			target := "cash out by hand"
			if e.Bet.AutoCashout != 0 {
				target = "auto " + engine.FormatX(e.Bet.AutoCashout)
			}
			say("   bet      %-5s %7s  %s", e.Bet.UserID, money(e.Bet.Amount), target)
			inPlay = append(inPlay, e.Bet.UserID)
		case engine.RoundStarted:
			say("   ▲ multiplier climbing")
		case engine.CashedOut:
			say("   cash-out %-5s %7s  at %s (%s)", e.Bet.UserID, money(e.Bet.Payout), engine.FormatX(e.Bet.CashoutX100), e.Bet.Reason)
			inPlay = slices.DeleteFunc(inPlay, func(u string) bool { return u == e.Bet.UserID })
		case engine.RoundEnded:
			say("   ✖ CRASH at %s   wagered %s, paid %s, lost: %v", engine.FormatX(e.CrashX100), money(e.Wagered), money(e.Paid), inPlay)
			// Anyone can run these checks once the seed is revealed.
			say("   seed %.12s… hashes to the previous link: %v; recomputed crash matches: %v",
				e.Seed, fair.Verify(e.Seed, prevLink), fair.CrashPoint(e.Seed, cfg.Salt, cfg.EdgeBP) == e.CrashX100)
			prevLink = e.Seed
			house += e.Wagered - e.Paid
		case engine.RoundAborted:
			say("   round %d aborted on shutdown, %d bet(s) refunded", e.Round, len(e.Refunded))
		}
		switch ev.(type) {
		case engine.RoundOpened, engine.RoundStarted, engine.RoundEnded:
			control <- ev
		}
	})

	eng, err := engine.New(engine.Config{Round: cfg, BettingWindow: 1500 * time.Millisecond},
		engine.LocalSeeds(chain), w, engine.WalletSettler(w, printer, nil))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Printf("Published before round 1, the chain commitment: %s\n", chain.Commitment())
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- eng.Run(ctx) }()

	var (
		wg             sync.WaitGroup
		started, ended chan struct{}
	)
	for done := 0; done < *rounds; {
		switch e := (<-control).(type) {
		case engine.RoundOpened:
			started, ended = make(chan struct{}), make(chan struct{})
			s, en := started, ended
			for i, name := range bots {
				wg.Go(func() { playBot(ctx, eng, cfg.Curve, e.Round, name, i, s, en, say) })
			}
		case engine.RoundStarted:
			close(started)
		case engine.RoundEnded:
			close(ended)
			done++
		}
	}
	cancel()
	wg.Wait()
	if err := <-runErr; !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "engine:", err)
	}

	fmt.Println("\nBalances:")
	for _, b := range bots {
		fmt.Printf("   %-5s %8s\n", b, money(w.Balance(b)))
	}
	start := int64(len(bots) * startingBalance)
	fmt.Printf("House result %s; money conserved: %v\n", money(house), start-w.Total() == house)
}

// playBot places one bet per round: half the bots use an auto target, the
// rest pick a target in their head and press cash out when they see it.
func playBot(ctx context.Context, eng *engine.Engine, curve engine.Curve, round uint64, name string, i int,
	started, ended <-chan struct{}, say func(string, ...any)) {
	r := rand.New(rand.NewPCG(round, uint64(i)))
	target := 120 + r.Uint64N(280) // 1.20x–4.00x
	req := engine.BetRequest{
		ID:     fmt.Sprintf("r%d-%s", round, name),
		UserID: name,
		Amount: 100 * (1 + r.Int64N(10)), // $1–$10
	}
	manual := i%2 == 1
	if !manual {
		req.AutoCashout = target
	}
	if _, err := eng.PlaceBet(ctx, req); err != nil {
		if !errors.Is(err, engine.ErrStopped) && !errors.Is(err, context.Canceled) {
			say("   bet      %-5s rejected: %v", name, err)
		}
		return
	}
	if !manual {
		return
	}
	select {
	case <-started:
	case <-ctx.Done():
		return
	}
	// "Watch" the curve and press at the target, unless the crash comes first.
	select {
	case <-time.After(curve.TimeTo(target)):
		_, _ = eng.Cashout(ctx, name, req.ID) // losing a race with the crash shows up as "lost"
	case <-ended:
	case <-ctx.Done():
	}
}

func money(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s$%d.%02d", sign, cents/100, cents%100)
}
