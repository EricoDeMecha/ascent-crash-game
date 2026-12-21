// Package engine runs crash rounds: the multiplier curve, the per-round state
// machine (Round), and the live actor (Engine) that owns one game's rounds.
//
// Conventions: multipliers are fixed-point hundredths (250 = 2.50x) and money
// is int64 minor units (cents). No floats touch balances.
package engine

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"crashgame/internal/fair"
)

// MinCashout is the lowest auto cash-out a player may set: 1.01x.
const MinCashout = fair.One + 1

// Phase is where a round is in its life cycle.
type Phase int

const (
	PhaseBetting Phase = iota // accepting bets
	PhaseRunning              // multiplier climbing, accepting cash-outs
	PhaseEnded                // crashed (or aborted); final
)

var phaseNames = []string{"betting", "running", "ended"}

// MarshalText encodes the phase as its name.
func (p Phase) MarshalText() ([]byte, error) {
	if int(p) < 0 || int(p) >= len(phaseNames) {
		return nil, fmt.Errorf("engine: unknown phase %d", int(p))
	}
	return []byte(phaseNames[p]), nil
}

// UnmarshalText decodes a phase name.
func (p *Phase) UnmarshalText(b []byte) error {
	i := slices.Index(phaseNames, string(b))
	if i < 0 {
		return fmt.Errorf("engine: unknown phase %q", b)
	}
	*p = Phase(i)
	return nil
}

func (p Phase) String() string {
	switch p {
	case PhaseBetting:
		return "betting"
	case PhaseRunning:
		return "running"
	case PhaseEnded:
		return "ended"
	}
	return fmt.Sprintf("Phase(%d)", int(p))
}

// BetStatus is the state of a single bet.
type BetStatus int

const (
	BetActive    BetStatus = iota // in play
	BetCashedOut                  // paid out at CashoutX100
	BetLost                       // still in play at the crash
	BetRefunded                   // round aborted before it started
)

var betStatusNames = []string{"active", "cashed_out", "lost", "refunded"}

// MarshalText encodes the status as its name.
func (s BetStatus) MarshalText() ([]byte, error) {
	if int(s) < 0 || int(s) >= len(betStatusNames) {
		return nil, fmt.Errorf("engine: unknown bet status %d", int(s))
	}
	return []byte(betStatusNames[s]), nil
}

// UnmarshalText decodes a status name.
func (s *BetStatus) UnmarshalText(b []byte) error {
	i := slices.Index(betStatusNames, string(b))
	if i < 0 {
		return fmt.Errorf("engine: unknown bet status %q", b)
	}
	*s = BetStatus(i)
	return nil
}

func (s BetStatus) String() string {
	switch s {
	case BetActive:
		return "active"
	case BetCashedOut:
		return "cashed out"
	case BetLost:
		return "lost"
	case BetRefunded:
		return "refunded"
	}
	return fmt.Sprintf("BetStatus(%d)", int(s))
}

// CashoutReason says what triggered a cash-out.
type CashoutReason string

const (
	ReasonManual CashoutReason = "manual" // the player pressed cash out
	ReasonAuto   CashoutReason = "auto"   // the player's auto cash-out target
	ReasonLimit  CashoutReason = "limit"  // the max-profit or max-multiplier cap
)

// BetRequest is what a player submits during the betting phase.
type BetRequest struct {
	ID          string `json:"id"` // unique per bet; the idempotency key
	UserID      string `json:"user"`
	Amount      int64  `json:"amount"`                 // minor units
	AutoCashout uint64 `json:"auto_cashout,omitempty"` // hundredths; 0 means cash out by hand
	// ClientSeed is the player's seed (fair.ValidClientSeed). With
	// RoundConfig.ClientSeeds, the first three bets that carry one make the
	// round's crash point.
	ClientSeed string `json:"client_seed,omitempty"`
}

// Bet is a bet's full state. Values handed out are copies.
type Bet struct {
	ID          string        `json:"id"`
	Round       uint64        `json:"round"`
	UserID      string        `json:"user"`
	Amount      int64         `json:"amount"`
	AutoCashout uint64        `json:"auto_cashout,omitempty"` // as requested; 0 = none
	LimitX100   uint64        `json:"limit"`                  // effective auto cash-out: min(AutoCashout, caps)
	Status      BetStatus     `json:"status"`
	CashoutX100 uint64        `json:"cashout,omitempty"` // set when cashed out
	Payout      int64         `json:"payout,omitempty"`  // set when cashed out; includes the stake
	Reason      CashoutReason `json:"reason,omitempty"`
}

func (b *Bet) autoReason() CashoutReason {
	if b.AutoCashout == b.LimitX100 {
		return ReasonAuto
	}
	return ReasonLimit
}

var (
	ErrInvalidBet      = errors.New("engine: invalid bet")
	ErrBettingClosed   = errors.New("engine: betting is closed for this round")
	ErrAlreadyBet      = errors.New("engine: user already has a bet in this round")
	ErrBetIDConflict   = errors.New("engine: bet id reused with different details")
	ErrNoSuchBet       = errors.New("engine: no such bet in the current round")
	ErrRoundNotRunning = errors.New("engine: round is not running")
	ErrBetNotActive    = errors.New("engine: bet is no longer active")
	// ErrDuplicateRequest is returned for a retried bet whose first attempt
	// was rejected and refunded (or is still in flight). It is never accepted.
	ErrDuplicateRequest = errors.New("engine: duplicate bet request was not accepted")
	ErrStopped          = errors.New("engine: stopped")
)

// RoundConfig holds the rules of every round. Changing it changes the game's
// published odds, so treat it as versioned, public configuration.
type RoundConfig struct {
	EdgeBP uint32 // house edge in basis points; 100 = 1%
	Salt   []byte // public salt committed before the chain is used
	// ClientSeeds selects Spribe's scheme (fair.SchemeClientSeeds): the crash
	// point is SHA-512 of the round's seed and the first three bettors'
	// client seeds, fixed when betting closes. Otherwise it is
	// HMAC-SHA256(seed, Salt), fixed before round 1 (fair.SchemeSalted).
	ClientSeeds   bool
	Curve         Curve
	MaxMultiplier uint64 // hundredths; the round stops here and pays everyone still in
	MinBet        int64
	MaxBet        int64
	MaxProfit     int64 // per bet; bets auto cash out where profit would exceed it
	// MaxRoundLoss bounds what the house can lose in one round: once paying
	// everyone still in at the current multiplier would make the round's
	// payouts exceed its stakes by this much, everyone still in is cashed out
	// there. 0 means no cap.
	MaxRoundLoss int64
}

// Limits are the rules a player needs to place a bet, as published to
// clients.
type Limits struct {
	MinBet        int64  `json:"min_bet"`
	MaxBet        int64  `json:"max_bet"`
	MaxMultiplier uint64 `json:"max_multiplier"`
	MaxProfit     int64  `json:"max_profit"`
	EdgeBP        uint32 `json:"edge_bp"`
	// Salt is the public salt, so players can recompute crash points.
	Salt string `json:"salt"`
	// Scheme is how crash points are made: fair.SchemeSalted or
	// fair.SchemeClientSeeds.
	Scheme string `json:"scheme"`
}

// Limits returns the rules clients see.
func (c RoundConfig) Limits() Limits {
	return Limits{MinBet: c.MinBet, MaxBet: c.MaxBet, MaxMultiplier: c.MaxMultiplier, MaxProfit: c.MaxProfit,
		EdgeBP: c.EdgeBP, Salt: string(c.Salt), Scheme: c.Scheme()}
}

// Scheme names how this config makes crash points.
func (c RoundConfig) Scheme() string {
	if c.ClientSeeds {
		return fair.SchemeClientSeeds
	}
	return fair.SchemeSalted
}

// DefaultRoundConfig is a 3% edge (players get back 97% on average), 2x at ~11.5s, 1,000,000x cap, bets of
// $0.10–$10,000 and at most $1,000,000 profit per bet.
func DefaultRoundConfig() RoundConfig {
	return RoundConfig{
		EdgeBP:        300,
		Curve:         Curve{K: 0.00006},
		MaxMultiplier: 1_000_000 * fair.One,
		MinBet:        10,
		MaxBet:        1_000_000,
		MaxProfit:     100_000_000,
		MaxRoundLoss:  1_000_000_000, // 10 × MaxProfit
	}
}

// Validate checks the config for values that would break the math or overflow.
func (c RoundConfig) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("engine: invalid round config: "+format, a...)
	}
	switch {
	case c.EdgeBP >= 10000:
		return bad("house edge %d bp must be below 10000", c.EdgeBP)
	case !(c.Curve.K > 0) || math.IsInf(c.Curve.K, 0):
		return bad("curve K must be a positive number")
	case c.MaxMultiplier < MinCashout:
		return bad("max multiplier must be at least 1.01x")
	case math.Log(float64(c.MaxMultiplier)/100)/c.Curve.K*float64(time.Millisecond) > math.MaxInt64/2:
		return bad("round to the max multiplier would last longer than time.Duration can hold")
	case c.MinBet <= 0 || c.MaxBet < c.MinBet:
		return bad("need 0 < MinBet ≤ MaxBet")
	case c.MaxProfit <= 0 || c.MaxProfit > math.MaxInt64/100:
		return bad("MaxProfit out of range")
	case c.MaxProfit*100 < c.MaxBet:
		return bad("MaxProfit must allow at least 1.01x on MaxBet")
	case uint64(c.MaxBet) > math.MaxInt64/c.MaxMultiplier:
		return bad("MaxBet × MaxMultiplier overflows int64")
	case c.MaxRoundLoss < 0 || c.MaxRoundLoss > math.MaxInt64/200:
		return bad("MaxRoundLoss out of range")
	}
	return nil
}

func (c RoundConfig) checkBet(req BetRequest) error {
	switch {
	case req.ID == "" || req.UserID == "":
		return fmt.Errorf("%w: bet id and user id are required", ErrInvalidBet)
	case req.Amount < c.MinBet || req.Amount > c.MaxBet:
		return fmt.Errorf("%w: amount %d outside [%d, %d]", ErrInvalidBet, req.Amount, c.MinBet, c.MaxBet)
	case req.AutoCashout != 0 && (req.AutoCashout < MinCashout || req.AutoCashout > c.MaxMultiplier):
		return fmt.Errorf("%w: auto cash-out %s outside [%s, %s]", ErrInvalidBet,
			FormatX(req.AutoCashout), FormatX(MinCashout), FormatX(c.MaxMultiplier))
	case req.ClientSeed != "" && !fair.ValidClientSeed(req.ClientSeed):
		return fmt.Errorf("%w: client seed must be 1–64 letters or digits", ErrInvalidBet)
	}
	return nil
}

// limitFor is the multiplier at which a bet is cashed out automatically: the
// player's target, the max multiplier, or the point where profit would exceed
// MaxProfit, whichever is lowest.
func (c RoundConfig) limitFor(amount int64, auto uint64) uint64 {
	limit := c.MaxMultiplier
	// floor((amount + MaxProfit) · 100 / amount), written to avoid overflow.
	if p := fair.One + uint64(c.MaxProfit)*100/uint64(amount); p < limit {
		limit = p
	}
	if auto != 0 && auto < limit {
		limit = auto
	}
	return limit
}

// FormatX renders hundredths as a multiplier, for example 250 → "2.50x".
func FormatX(x100 uint64) string { return fmt.Sprintf("%d.%02dx", x100/100, x100%100) }
