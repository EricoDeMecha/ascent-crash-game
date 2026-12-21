package main

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// A style is how a bot plays: what share of its balance it stakes, what
// multiplier it aims for, and how often it presses cash out by hand rather
// than setting an auto target.
type style struct {
	name       string
	weight     float64    // share of the bot population
	stake      [2]float64 // fraction of the current balance, min and max
	target     func(*rand.Rand) uint64
	manual     float64 // chance of cashing out by hand
	sitOut     float64 // chance of skipping a round
	reactionMs [2]int  // extra delay when pressing by hand
}

func uniform(lo, hi float64) func(*rand.Rand) uint64 {
	return func(r *rand.Rand) uint64 { return uint64(100 * (lo + r.Float64()*(hi-lo))) }
}

func logUniform(lo, hi float64) func(*rand.Rand) uint64 {
	return func(r *rand.Rand) uint64 {
		return uint64(100 * math.Exp(math.Log(lo)+r.Float64()*(math.Log(hi)-math.Log(lo))))
	}
}

var styles = []style{
	{name: "cautious", weight: 0.30, stake: [2]float64{0.01, 0.03}, target: uniform(1.10, 1.60), manual: 0.2, sitOut: 0.15, reactionMs: [2]int{80, 300}},
	{name: "steady", weight: 0.30, stake: [2]float64{0.02, 0.04}, target: uniform(1.5, 3.0), manual: 0.4, sitOut: 0.20, reactionMs: [2]int{100, 400}},
	{name: "hunter", weight: 0.20, stake: [2]float64{0.005, 0.02}, target: logUniform(3, 30), manual: 0.1, sitOut: 0.25, reactionMs: [2]int{100, 500}},
	{name: "gambler", weight: 0.15, stake: [2]float64{0.05, 0.15}, target: uniform(1.2, 2.5), manual: 0.6, sitOut: 0.10, reactionMs: [2]int{150, 600}},
	{name: "whale", weight: 0.05, stake: [2]float64{0.10, 0.25}, target: uniform(1.05, 1.5), manual: 0.2, sitOut: 0.50, reactionMs: [2]int{80, 250}},
}

func pickStyle(rng *rand.Rand) style {
	x := rng.Float64()
	for _, s := range styles {
		if x < s.weight {
			return s
		}
		x -= s.weight
	}
	return styles[0]
}

const minBet = 10 // cents; the engine's default MinBet

var (
	nameAdj  = []string{"quiet", "lucky", "brave", "swift", "cosmic", "neon", "lazy", "frosty", "silver", "crimson", "wild", "sleepy", "golden", "hidden", "mellow", "rapid", "solar", "lunar", "noisy", "salty", "velvet", "rusty", "jolly", "stormy", "electric", "polar", "misty", "sunny", "shadow", "turbo", "atomic", "gentle", "spicy", "chill", "rogue", "pixel", "zen", "mighty", "humble", "fuzzy"}
	nameNoun = []string{"otter", "falcon", "tiger", "panda", "comet", "river", "fox", "orca", "maple", "raven", "wolf", "koala", "nova", "lynx", "cobra", "badger", "heron", "mango", "yeti", "bison", "gecko", "pebble", "walrus", "hawk", "cactus", "dingo", "llama", "moose", "puffin", "quokka", "rhino", "salmon", "tapir", "viper", "wombat", "zebra", "acorn", "beetle", "cricket", "dolphin"}
)

// botName gives each bot a distinct handle, such as "lucky_falcon" or
// "neonOtter42". (n mod 40, n div 40) picks the pair, so names are unique
// for the first 1600 bots; past that a number keeps them unique.
func botName(n int) string {
	a := nameAdj[n%len(nameAdj)]
	w := nameNoun[(n/len(nameAdj)+n*7)%len(nameNoun)]
	var name string
	switch n % 4 {
	case 0:
		name = a + "_" + w
	case 1:
		name = a + strings.ToUpper(w[:1]) + w[1:] + fmt.Sprint(n%97)
	case 2:
		name = w + "-" + a
	default:
		name = strings.ToUpper(a[:1]) + a[1:] + strings.ToUpper(w[:1]) + w[1:]
	}
	if n >= len(nameAdj)*len(nameNoun) {
		name += fmt.Sprint(n)
	}
	return name
}

// runBot plays over the public WebSocket protocol like any client, with the
// same starting balance as everyone else, reconnecting if it is dropped.
func runBot(ctx context.Context, url string, n int, log *slog.Logger) {
	name := botName(n)
	rng := rand.New(rand.NewPCG(uint64(n), uint64(time.Now().UnixNano())))
	// Like a browser, each bot makes its own client seed: 20 hex digits
	// from the OS's randomness, which the house cannot predict either.
	seed := make([]byte, 10)
	_, _ = cryptorand.Read(seed)
	clientSeed := hex.EncodeToString(seed)
	st := pickStyle(rng)
	// Stagger the first connection so hundreds of bots do not arrive at once.
	select {
	case <-time.After(time.Duration(n) * 5 * time.Millisecond):
	case <-ctx.Done():
		return
	}
	for ctx.Err() == nil {
		if err := playSession(ctx, url+"?user="+name, st, rng, clientSeed); err != nil && ctx.Err() == nil {
			log.Debug("bot disconnected", "bot", name, "err", err)
		}
		select {
		case <-time.After(time.Second + time.Duration(rng.Int64N(int64(time.Second)))):
		case <-ctx.Done():
		}
	}
}

type botMsg struct {
	Type        string  `json:"type"`
	Round       uint64  `json:"round"`
	Phase       string  `json:"phase"`
	Synced      bool    `json:"synced"`
	K           float64 `json:"k"`
	StartedAt   int64   `json:"started_at"`
	BettingEnds int64   `json:"betting_ends"`
	Server      int64   `json:"server_time"`
	Balance     int64   `json:"balance"`
	Version     int64   `json:"version"`
}

func playSession(ctx context.Context, url string, st style, rng *rand.Rand, clientSeed string) error {
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_ = conn.Write(ctx, websocket.MessageText, b) // websocket.Conn allows concurrent writes
	}

	var (
		balance  int64  = -1
		version  int64  = -1
		target   uint64 // this round's target in hundredths; 0 = not betting
		manual   bool
		betID    string
		offset   time.Duration // server clock minus ours
		betTimer *time.Timer
		cashTmr  *time.Timer
	)
	stopTimers := func() {
		if betTimer != nil {
			betTimer.Stop()
		}
		if cashTmr != nil {
			cashTmr.Stop()
		}
	}
	defer stopTimers()

	// plan decides this round's bet and places it at a random moment in the
	// betting window, like people trickling in.
	plan := func(round uint64, bettingEnds int64) {
		stopTimers()
		target, betID = 0, ""
		if balance < minBet || rng.Float64() < st.sitOut {
			return
		}
		frac := st.stake[0] + rng.Float64()*(st.stake[1]-st.stake[0])
		amount := max(minBet, int64(float64(balance)*frac)/10*10)
		amount = min(amount, balance)
		target = max(101, st.target(rng))
		manual = rng.Float64() < st.manual
		betID = fmt.Sprintf("r%d", round)
		req := map[string]any{"type": "bet", "id": betID, "amount": amount, "client_seed": clientSeed}
		if !manual {
			req["auto_cashout"] = target
		}
		window := time.Until(time.UnixMilli(bettingEnds).Add(-offset)) - 400*time.Millisecond
		delay := 150 * time.Millisecond
		if window > delay {
			delay += time.Duration(rng.Int64N(int64(window - delay)))
		}
		betTimer = time.AfterFunc(delay, func() { send(req) })
	}

	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var m botMsg
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		switch m.Type {
		case "hello", "state":
			offset = time.Until(time.UnixMilli(m.Server)) // rough; good enough for a bot
			if m.Synced && m.Phase == "betting" {
				plan(m.Round, m.BettingEnds)
			}
		case "balance":
			if m.Version >= version {
				balance, version = m.Balance, m.Version
			}
		case "round_opened":
			plan(m.Round, m.BettingEnds)
		case "round_started":
			if target == 0 || !manual {
				continue
			}
			// Press when our view of the curve reaches the target, plus a
			// human-ish reaction delay. The server decides what we get.
			at := time.UnixMilli(m.StartedAt).Add(-offset).
				Add(time.Duration(math.Log(float64(target)/100) / m.K * float64(time.Millisecond))).
				Add(time.Duration(st.reactionMs[0]+rng.IntN(st.reactionMs[1]-st.reactionMs[0])) * time.Millisecond)
			id := betID
			cashTmr = time.AfterFunc(time.Until(at), func() {
				send(map[string]any{"type": "cashout", "id": "c-" + id, "bet": id})
			})
		case "round_ended", "round_aborted":
			stopTimers()
		}
	}
}
