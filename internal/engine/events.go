package engine

import (
	"time"

	"crashgame/internal/fair"
)

// Event is everything a round emits, in order. In production the sink is a
// durable log (JetStream): gateways fan events out to clients, and the ledger
// writer applies payouts from it.
type Event interface {
	RoundID() uint64
}

// RoundOpened starts the betting phase. SeedHash is SHA-256 of this round's
// seed, which is the previous round's revealed seed (or the chain commitment).
type RoundOpened struct {
	Round       uint64    `json:"round"`
	At          time.Time `json:"at"`
	BettingEnds time.Time `json:"betting_ends"`
	SeedHash    fair.Seed `json:"seed_hash"`
}

// BetPlaced is a newly accepted bet.
type BetPlaced struct {
	Round uint64    `json:"round"`
	At    time.Time `json:"at"`
	Bet   Bet       `json:"bet"`
}

// RoundStarted: the multiplier starts at 1.00x at At and follows e^(K·t).
type RoundStarted struct {
	Round uint64    `json:"round"`
	At    time.Time `json:"at"`
	K     float64   `json:"k"`
}

// CashedOut is one bet paid out. Bet carries the multiplier, payout and reason.
// At is the moment on the curve the cash-out happened.
type CashedOut struct {
	Round uint64    `json:"round"`
	At    time.Time `json:"at"`
	Bet   Bet       `json:"bet"`
}

// RoundEnded is the crash. Seed is revealed so anyone can recompute
// CrashX100. EndX100 is lower than CrashX100 only when the max multiplier cap
// stopped the round first, in which case every bet was paid at the cap.
type RoundEnded struct {
	Round     uint64    `json:"round"`
	At        time.Time `json:"at"`
	CrashX100 uint64    `json:"crash"`
	EndX100   uint64    `json:"end"`
	Seed      fair.Seed `json:"seed"`
	// Scheme is how the crash point was made; empty in events from before
	// schemes existed, which were all fair.SchemeSalted.
	Scheme string `json:"scheme,omitempty"`
	// ClientSeeds are the seeds that made a client-seeded round's crash
	// point, in bet order: up to three, none if nobody bet.
	ClientSeeds []fair.ClientSeed `json:"client_seeds,omitempty"`
	Bets        int               `json:"bets"`
	Wagered     int64             `json:"wagered"`
	Paid        int64             `json:"paid"`
}

// RoundAborted means the round was stopped during betting and every bet was
// refunded. Its seed is never revealed, and the round number is not reused.
type RoundAborted struct {
	Round    uint64    `json:"round"`
	At       time.Time `json:"at"`
	Refunded []Bet     `json:"refunded"`
}

func (e RoundOpened) RoundID() uint64  { return e.Round }
func (e BetPlaced) RoundID() uint64    { return e.Round }
func (e RoundStarted) RoundID() uint64 { return e.Round }
func (e CashedOut) RoundID() uint64    { return e.Round }
func (e RoundEnded) RoundID() uint64   { return e.Round }
func (e RoundAborted) RoundID() uint64 { return e.Round }
