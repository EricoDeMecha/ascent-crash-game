// Command sim checks the game's math by Monte Carlo.
//
//	-mode=math    samples crash points straight from the provably fair
//	              derivation and compares the distribution and the return to
//	              player (RTP) for fixed targets against theory.
//	-mode=engine  plays full rounds through the real engine.Round state
//	              machine on virtual time, with bots using different auto and
//	              manual strategies, and reports RTP per strategy and the
//	              house's round-by-round risk.
package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
)

var salt = []byte("simulation-salt")

func main() {
	mode := flag.String("mode", "all", "math | engine | all")
	rounds := flag.Int("rounds", 0, "rounds to simulate (default 5,000,000 for math, 50,000 for engine)")
	players := flag.Int("players", 100, "bettors per round (engine mode)")
	edge := flag.Uint("edge", uint(engine.DefaultRoundConfig().EdgeBP), "house edge in basis points (100 = 1%)")
	workers := flag.Int("workers", runtime.NumCPU(), "parallel workers")
	seedHex := flag.String("seed", "", "64-char hex seed for a reproducible run (default random)")
	roundLoss := flag.Int64("max-round-loss", engine.DefaultRoundConfig().MaxRoundLoss, "per-round loss cap in cents (engine mode; 0 = none)")
	flag.Parse()

	if *edge >= 10000 {
		fail("edge must be below 10000 basis points")
	}
	base := fair.RandomSeed()
	if *seedHex != "" {
		s, err := fair.ParseSeed(*seedHex)
		if err != nil {
			fail(err.Error())
		}
		base = s
	}
	fmt.Printf("seed %s  (rerun with -seed to reproduce)\n\n", base)

	edgeBP := uint32(*edge)
	switch *mode {
	case "math":
		runMath(base, or(*rounds, 5_000_000), *workers, edgeBP)
	case "engine":
		runEngine(base, or(*rounds, 50_000), *players, *workers, edgeBP, *roundLoss)
	case "all":
		runMath(base, or(*rounds, 5_000_000), *workers, edgeBP)
		fmt.Println()
		runEngine(base, or(*rounds/100, 50_000), *players, *workers, edgeBP, *roundLoss)
	default:
		fail("unknown -mode " + *mode)
	}
}

// ---------------------------------------------------------------- math mode

var mathTargets = []uint64{101, 110, 150, 200, 300, 500, 1000, 10_000, 100_000}

type mathStats struct {
	n        int64
	instant  int64   // crash == 1.00x
	below2   int64   // crash < 2.00x
	atLeast  []int64 // crash ≥ target
	above    []int64 // crash > target
	maxCrash uint64
}

func (a *mathStats) merge(b mathStats) {
	a.n += b.n
	a.instant += b.instant
	a.below2 += b.below2
	for i := range a.atLeast {
		a.atLeast[i] += b.atLeast[i]
		a.above[i] += b.above[i]
	}
	a.maxCrash = max(a.maxCrash, b.maxCrash)
}

func newMathStats() mathStats {
	return mathStats{atLeast: make([]int64, len(mathTargets)), above: make([]int64, len(mathTargets))}
}

func runMath(base fair.Seed, rounds, workers int, edgeBP uint32) {
	start := time.Now()
	total := newMathStats()
	var mu sync.Mutex
	parallel(rounds, workers, func(w, n int) {
		st := newMathStats()
		s := workerSeed(base, "math", w)
		for range n {
			s = s.Hash()
			c := fair.CrashPoint(s, salt, edgeBP)
			st.n++
			if c == fair.One {
				st.instant++
			}
			if c < 200 {
				st.below2++
			}
			for i, x := range mathTargets {
				if c >= x {
					st.atLeast[i]++
				}
				if c > x {
					st.above[i]++
				}
			}
			st.maxCrash = max(st.maxCrash, c)
		}
		mu.Lock()
		total.merge(st)
		mu.Unlock()
	})

	e := float64(edgeBP) / 10000
	n := float64(total.n)
	fmt.Printf("CRASH-POINT DISTRIBUTION: %s rounds, house edge %.2f%%, %s\n",
		commas(total.n), e*100, time.Since(start).Round(time.Millisecond))
	fmt.Printf("  instant bust (1.00x)  %6.3f%%   theory %6.3f%%\n",
		100*float64(total.instant)/n, 100*(1-fair.TheoryAtLeast(engine.MinCashout, edgeBP)))
	fmt.Printf("  crash below 2.00x     %6.3f%%   theory %6.3f%%\n",
		100*float64(total.below2)/n, 100*(1-fair.TheoryAtLeast(200, edgeBP)))
	fmt.Printf("  highest crash         %s\n\n", engine.FormatX(total.maxCrash))

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "target\tP(crash ≥ T)\ttheory\tRTP, win if T ≤ crash\t±95%\ttheory\tRTP, win if T < crash\ttheory\t")
	for i, x := range mathTargets {
		mult := float64(x) / 100
		p := float64(total.atLeast[i]) / n
		pStrict := float64(total.above[i]) / n
		ci := 1.96 * mult * math.Sqrt(p*(1-p)/n)
		fmt.Fprintf(tw, "%s\t%.4f%%\t%.4f%%\t%.3f%%\t%.3f%%\t%.3f%%\t%.3f%%\t%.3f%%\t\n",
			engine.FormatX(x),
			100*p, 100*fair.TheoryAtLeast(x, edgeBP),
			100*mult*p, 100*ci, 100*(1-e),
			100*mult*pStrict, 100*mult*fair.TheoryAtLeast(x+1, edgeBP))
	}
	tw.Flush()
	fmt.Println("\n  Win-if-T≤crash is the rule the engine uses: every target returns exactly 1−edge.")
	fmt.Println("  The strict rule would quietly add 1/(T+1) of extra edge, almost 1% more at 1.01x.")
}

// -------------------------------------------------------------- engine mode

type strategy struct {
	name   string
	lo, hi uint64 // target range in hundredths, sampled log-uniformly
	manual bool   // press cash out by hand, late by a reaction delay
}

var strategies = []strategy{
	{name: "auto 1.01–1.50x", lo: 101, hi: 150},
	{name: "auto 1.50–5x", lo: 150, hi: 500},
	{name: "auto 5–100x", lo: 500, hi: 10_000},
	{name: "manual 1.2–10x, 80–400ms late", lo: 120, hi: 1000, manual: true},
}

// acc accumulates return to player with round-level sums for the CI. Bets in
// one round share a crash point, so they are not independent: the variance is
// estimated per round (a cluster-robust ratio estimator), not per bet.
type acc struct {
	bets          int64
	wagered, paid int64
	sww, swp, spp float64 // Σw², Σw·p, Σp² over rounds, w = wagered, p = paid
}

// addRound records one round's totals for this strategy.
func (a *acc) addRound(bets, wagered, paid int64) {
	a.bets += bets
	a.wagered += wagered
	a.paid += paid
	w, p := float64(wagered), float64(paid)
	a.sww += w * w
	a.swp += w * p
	a.spp += p * p
}

func (a *acc) merge(b acc) {
	a.bets += b.bets
	a.wagered += b.wagered
	a.paid += b.paid
	a.sww += b.sww
	a.swp += b.swp
	a.spp += b.spp
}

func (a acc) rtp() float64 { return float64(a.paid) / float64(a.wagered) }

// ci95 is the half-width of a 95% interval on the RTP: Σ(p − R·w)² / W².
func (a acc) ci95() float64 {
	R := a.rtp()
	v := max(0, a.spp-2*R*a.swp+R*R*a.sww)
	return 1.96 * math.Sqrt(v) / float64(a.wagered)
}

type engineStats struct {
	perStrategy   []acc
	all           acc // whole-round totals, clustered the same way
	rounds        int64
	losingRounds  int64 // rounds where the house paid out more than it took
	worstRound    int64 // most negative house result in one round
	instantRounds int64
}

func (s *engineStats) merge(b engineStats) {
	for i := range s.perStrategy {
		s.perStrategy[i].merge(b.perStrategy[i])
	}
	s.all.merge(b.all)
	s.rounds += b.rounds
	s.losingRounds += b.losingRounds
	s.worstRound = min(s.worstRound, b.worstRound)
	s.instantRounds += b.instantRounds
}

type manualReq struct {
	at   time.Duration
	user string
	bet  string
}

func runEngine(base fair.Seed, rounds, players, workers int, edgeBP uint32, roundLoss int64) {
	cfg := engine.DefaultRoundConfig()
	cfg.EdgeBP = edgeBP
	cfg.MaxRoundLoss = roundLoss
	cfg.Salt = salt
	if err := cfg.Validate(); err != nil {
		fail(err.Error())
	}
	// Advancing to here always ends a round: the curve reaches the cap by then.
	finish := cfg.Curve.TimeTo(cfg.MaxMultiplier) + time.Second

	start := time.Now()
	total := engineStats{perStrategy: make([]acc, len(strategies))}
	var mu sync.Mutex
	parallel(rounds, workers, func(w, n int) {
		st := engineStats{perStrategy: make([]acc, len(strategies))}
		s := workerSeed(base, "engine", w)
		rng := rand.New(rand.NewPCG(binary.LittleEndian.Uint64(s[:8]), binary.LittleEndian.Uint64(s[8:16])))
		users, betIDs := make([]string, players), make([]string, players)
		for p := range players {
			users[p], betIDs[p] = "u"+strconv.Itoa(p), "b"+strconv.Itoa(p)
		}
		t0 := time.Unix(0, 0)
		var manual []manualReq
		roundTotals := make([][3]int64, len(strategies)) // per strategy: bets, wagered, paid

		for i := range n {
			s = s.Hash()
			r := engine.NewRound(uint64(i+1), s, cfg)
			manual = manual[:0]
			for p := range players {
				strat := strategies[p%len(strategies)]
				target := logUniform(rng, strat.lo, strat.hi)
				req := engine.BetRequest{ID: betIDs[p], UserID: users[p], Amount: 100 + rng.Int64N(9_901)}
				if strat.manual {
					lag := 80*time.Millisecond + time.Duration(rng.Int64N(int64(320*time.Millisecond)))
					manual = append(manual, manualReq{at: cfg.Curve.TimeTo(target) + lag, user: users[p], bet: betIDs[p]})
				} else {
					req.AutoCashout = target
				}
				if _, _, err := r.PlaceBet(req, t0); err != nil {
					panic(err)
				}
			}
			slices.SortFunc(manual, func(a, b manualReq) int { return cmp.Compare(a.at, b.at) })

			r.Start(t0)
			for _, q := range manual {
				if r.Phase() == engine.PhaseEnded {
					break
				}
				_, _, _ = r.Cashout(q.user, q.bet, t0.Add(q.at)) // "too late" is an expected outcome
			}
			r.Advance(t0.Add(finish))

			var house int64
			instant := true
			for i := range roundTotals {
				roundTotals[i] = [3]int64{}
			}
			for p, b := range r.Bets() {
				t := &roundTotals[p%len(strategies)]
				t[0]++
				t[1] += b.Amount
				t[2] += b.Payout
				house += b.Amount - b.Payout
				if b.Status == engine.BetCashedOut {
					instant = false
				}
			}
			var round [3]int64
			for i, t := range roundTotals {
				st.perStrategy[i].addRound(t[0], t[1], t[2])
				round[0], round[1], round[2] = round[0]+t[0], round[1]+t[1], round[2]+t[2]
			}
			st.all.addRound(round[0], round[1], round[2])
			st.rounds++
			if house < 0 {
				st.losingRounds++
				st.worstRound = min(st.worstRound, house)
			}
			if instant {
				st.instantRounds++
			}
		}
		mu.Lock()
		total.merge(st)
		mu.Unlock()
	})

	all := total.all
	fmt.Printf("ENGINE SIMULATION: %s rounds × %d players = %s bets through engine.Round, %s\n",
		commas(total.rounds), players, commas(all.bets), time.Since(start).Round(time.Millisecond))
	roundCap := "none"
	if cfg.MaxRoundLoss > 0 {
		roundCap = money(cfg.MaxRoundLoss)
	}
	fmt.Printf("  bets $1–$100, house edge %.2f%%, caps: %s max, %s max profit per bet, %s max loss per round\n\n",
		float64(edgeBP)/100, engine.FormatX(cfg.MaxMultiplier), money(cfg.MaxProfit), roundCap)

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "strategy\tbets\twagered\tRTP\t±95%\thouse edge\t")
	for i, a := range total.perStrategy {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%.3f%%\t%.3f%%\t%.3f%%\t\n",
			strategies[i].name, commas(a.bets), money(a.wagered), 100*a.rtp(), 100*a.ci95(), 100*(1-a.rtp()))
	}
	fmt.Fprintf(tw, "all players\t%s\t%s\t%.3f%%\t%.3f%%\t%.3f%%\t\n",
		commas(all.bets), money(all.wagered), 100*all.rtp(), 100*all.ci95(), 100*(1-all.rtp()))
	tw.Flush()

	fmt.Printf("\n  House: %s profit on %s wagered.\n", money(all.wagered-all.paid), money(all.wagered))
	fmt.Printf("  The house lost money in %.1f%% of rounds; worst single round %s.\n",
		100*float64(total.losingRounds)/float64(total.rounds), money(total.worstRound))
	fmt.Printf("  %.2f%% of rounds paid nobody at all.\n",
		100*float64(total.instantRounds)/float64(total.rounds))
}

// ------------------------------------------------------------------ helpers

// parallel splits rounds across workers and waits for them.
func parallel(rounds, workers int, fn func(worker, n int)) {
	workers = max(1, min(workers, rounds))
	var wg sync.WaitGroup
	for w := range workers {
		n := rounds / workers
		if w < rounds%workers {
			n++
		}
		wg.Go(func() { fn(w, n) })
	}
	wg.Wait()
}

func workerSeed(base fair.Seed, mode string, w int) fair.Seed {
	return sha256.Sum256(fmt.Appendf(base[:], "/%s/%d", mode, w))
}

func logUniform(r *rand.Rand, lo, hi uint64) uint64 {
	x := float64(lo) * math.Exp(r.Float64()*math.Log(float64(hi)/float64(lo)))
	return min(max(uint64(x), lo), hi)
}

func money(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s$%s.%02d", sign, commas(cents/100), cents%100)
}

func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "sim:", msg)
	os.Exit(2)
}
