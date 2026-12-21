package engine

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"time"

	"crashgame/internal/fair"
)

// Round is one round's state machine: betting → running → ended.
//
// It has no goroutines, timers or I/O. Callers pass the current time to every
// method, so the live Engine drives it from the wall clock and the simulator
// drives it with virtual time, through identical code. It is not safe for
// concurrent use; the Engine's single actor goroutine owns it.
//
// Settlement rules, all decided by the server's clock:
//   - An auto cash-out at target T wins iff T ≤ crash point, and pays exactly T.
//   - A manual cash-out wins iff the server receives it before the crash
//     instant, and pays the curve's value at that moment (rounded down).
//   - Bets still active at the crash lose their stake.
//   - If MaxRoundLoss is set, at the multiplier where paying everyone still
//     in would make the house's loss on the round reach it, everyone still
//     in is cashed out at that multiplier.
type Round struct {
	id    uint64
	seed  fair.Seed
	cfg   RoundConfig
	crash uint64        // the provably fair crash point
	end   uint64        // where the round stops: min(crash, MaxMultiplier)
	endAt time.Duration // time from start to end on the curve

	// With cfg.ClientSeeds the crash point is unknown until betting closes:
	// it comes from the seed and the first three bettors' client seeds.
	clientSeeded bool
	clientSeeds  []fair.ClientSeed

	phase     Phase
	aborted   bool
	startedAt time.Time

	bets   map[string]*Bet // by bet id
	byUser map[string]*Bet
	order  []*Bet // placement order
	queue  []*Bet // bets sorted by LimitX100, built at start
	next   int    // first queue entry that may still be active

	wagered, paid int64
	active        int64 // stakes still riding, while running
}

// NewRound creates round id from its chain seed, in the betting phase. With
// cfg.ClientSeeds its crash point is fixed only when betting closes (Start).
func NewRound(id uint64, seed fair.Seed, cfg RoundConfig) *Round {
	if cfg.ClientSeeds {
		r := newRound(id, seed, 0, cfg)
		r.clientSeeded = true
		return r
	}
	return newRound(id, seed, fair.CrashPoint(seed, cfg.Salt, cfg.EdgeBP), cfg)
}

func newRound(id uint64, seed fair.Seed, crash uint64, cfg RoundConfig) *Round {
	r := &Round{
		id:     id,
		seed:   seed,
		cfg:    cfg,
		bets:   map[string]*Bet{},
		byUser: map[string]*Bet{},
	}
	r.setCrash(crash)
	return r
}

func (r *Round) setCrash(crash uint64) {
	r.crash = crash
	r.end = min(crash, r.cfg.MaxMultiplier)
	r.endAt = r.cfg.Curve.TimeTo(r.end)
}

// ID is the round number.
func (r *Round) ID() uint64 { return r.id }

// Phase is the current phase.
func (r *Round) Phase() Phase { return r.phase }

// StartedAt is when the running phase began; zero before that.
func (r *Round) StartedAt() time.Time { return r.startedAt }

// RevealedSeed returns the seed once the round has crashed. It stays secret
// before that, and after an abort.
func (r *Round) RevealedSeed() (fair.Seed, bool) {
	if r.phase != PhaseEnded || r.aborted {
		return fair.Seed{}, false
	}
	return r.seed, true
}

// Bet returns a copy of one bet.
func (r *Round) Bet(id string) (Bet, bool) {
	b, ok := r.bets[id]
	if !ok {
		return Bet{}, false
	}
	return *b, true
}

// Bets returns copies of all bets in placement order.
func (r *Round) Bets() []Bet {
	out := make([]Bet, len(r.order))
	for i, b := range r.order {
		out[i] = *b
	}
	return out
}

// PlaceBet adds a bet during the betting phase. Repeating an accepted request
// with the same id and details returns the existing bet and no events.
func (r *Round) PlaceBet(req BetRequest, now time.Time) (Bet, []Event, error) {
	if r.phase != PhaseBetting {
		return Bet{}, nil, ErrBettingClosed
	}
	if err := r.cfg.checkBet(req); err != nil {
		return Bet{}, nil, err
	}
	if b, ok := r.bets[req.ID]; ok {
		if b.UserID != req.UserID || b.Amount != req.Amount || b.AutoCashout != req.AutoCashout {
			return Bet{}, nil, ErrBetIDConflict
		}
		return *b, nil, nil
	}
	if _, ok := r.byUser[req.UserID]; ok {
		return Bet{}, nil, ErrAlreadyBet
	}
	b := &Bet{
		ID:          req.ID,
		Round:       r.id,
		UserID:      req.UserID,
		Amount:      req.Amount,
		AutoCashout: req.AutoCashout,
		LimitX100:   r.cfg.limitFor(req.Amount, req.AutoCashout),
		Status:      BetActive,
	}
	r.bets[b.ID] = b
	r.byUser[b.UserID] = b
	r.order = append(r.order, b)
	// The first bets to arrive with a seed make the crash point. A placed
	// bet cannot be withdrawn, so its seed cannot be either.
	if r.clientSeeded && req.ClientSeed != "" && len(r.clientSeeds) < fair.ClientSeedCount {
		r.clientSeeds = append(r.clientSeeds, fair.ClientSeed{Player: req.UserID, Seed: req.ClientSeed})
	}
	r.wagered += b.Amount
	return *b, []Event{BetPlaced{Round: r.id, At: now, Bet: *b}}, nil
}

// Start closes betting and starts the multiplier at now. A round whose crash
// point is 1.00x ends immediately, and its events are included.
func (r *Round) Start(now time.Time) []Event {
	if r.phase != PhaseBetting {
		return nil
	}
	r.phase = PhaseRunning
	r.startedAt = now
	if r.clientSeeded {
		r.setCrash(fair.ClientSeedsCrash(r.seed, r.clientSeeds, r.cfg.EdgeBP))
	}
	r.active = r.wagered
	r.queue = slices.Clone(r.order)
	slices.SortStableFunc(r.queue, func(a, b *Bet) int { return cmp.Compare(a.LimitX100, b.LimitX100) })
	evs := []Event{RoundStarted{Round: r.id, At: now, K: r.cfg.Curve.K}}
	return append(evs, r.Advance(now)...)
}

// Advance moves the round to now: it pays every auto cash-out the curve has
// reached, in order, and ends the round if the crash instant has passed.
func (r *Round) Advance(now time.Time) []Event {
	if r.phase != PhaseRunning {
		return nil
	}
	elapsed := now.Sub(r.startedAt)
	var evs []Event
	for {
		// The next settlement due is the lowest auto cash-out or the loss
		// cap; on a tie the auto cash-out goes first.
		b := r.peekAuto()
		capX := r.lossCapX()
		if b != nil && b.LimitX100 <= capX {
			at := r.cfg.Curve.TimeTo(b.LimitX100)
			if at > elapsed {
				break
			}
			evs = append(evs, r.settle(b, b.LimitX100, b.autoReason(), r.startedAt.Add(at)))
			continue
		}
		if capX > r.end {
			break // the round ends before the cap
		}
		at := r.cfg.Curve.TimeTo(capX)
		if at > elapsed {
			break
		}
		for _, b := range r.order {
			if b.Status == BetActive {
				evs = append(evs, r.settle(b, capX, ReasonLimit, r.startedAt.Add(at)))
			}
		}
	}
	if elapsed >= r.endAt {
		for _, b := range r.order {
			if b.Status == BetActive {
				b.Status = BetLost
			}
		}
		r.phase = PhaseEnded
		evs = append(evs, RoundEnded{
			Round:       r.id,
			At:          r.startedAt.Add(r.endAt),
			CrashX100:   r.crash,
			EndX100:     r.end,
			Seed:        r.seed,
			Scheme:      r.cfg.Scheme(),
			ClientSeeds: r.clientSeeds,
			Bets:        len(r.order),
			Wagered:     r.wagered,
			Paid:        r.paid,
		})
	}
	return evs
}

// Cashout cashes a bet out by hand at now. Any auto cash-outs or crash due by
// now are processed first, and their events come before this one.
func (r *Round) Cashout(userID, betID string, now time.Time) (Bet, []Event, error) {
	evs := r.Advance(now)
	b, ok := r.bets[betID]
	if !ok || b.UserID != userID {
		return Bet{}, evs, ErrNoSuchBet
	}
	if r.phase == PhaseBetting {
		return *b, evs, ErrRoundNotRunning
	}
	if b.Status != BetActive {
		return *b, evs, ErrBetNotActive // auto-cashed already, or lost
	}
	// The round is running and now is before the crash instant (Advance above
	// would have ended it otherwise), so the curve is still below the end.
	m := min(r.cfg.Curve.At(now.Sub(r.startedAt)), b.LimitX100, r.end, r.lossCapX())
	ev := r.settle(b, m, ReasonManual, now)
	return *b, append(evs, ev), nil
}

// Abort ends a round that has not started and refunds every bet. It returns
// the refunded bets and the event to publish; the caller credits the money.
func (r *Round) Abort(now time.Time) ([]Bet, Event) {
	if r.phase != PhaseBetting {
		return nil, nil
	}
	r.phase = PhaseEnded
	r.aborted = true
	refunded := make([]Bet, len(r.order))
	for i, b := range r.order {
		b.Status = BetRefunded
		refunded[i] = *b
	}
	return refunded, RoundAborted{Round: r.id, At: now, Refunded: refunded}
}

// nextDeadline is when the round next needs attention without any input: the
// next auto cash-out or the crash, whichever is first. Running phase only.
func (r *Round) nextDeadline() time.Time {
	d := r.endAt
	if b := r.peekAuto(); b != nil {
		d = min(d, r.cfg.Curve.TimeTo(b.LimitX100))
	}
	if capX := r.lossCapX(); capX <= r.end {
		d = min(d, r.cfg.Curve.TimeTo(capX))
	}
	return r.startedAt.Add(d)
}

// lossCapX is the multiplier at which the house's loss on the round, if
// everyone still in cashed out there, would reach MaxRoundLoss:
//
//	paid + active·m/100 − wagered = MaxRoundLoss
//
// rounded down, so the loss never exceeds the cap. It is math.MaxUint64 when
// there is no cap or nothing is riding. Cash-outs only ever raise it.
func (r *Round) lossCapX() uint64 {
	if r.cfg.MaxRoundLoss == 0 || r.active == 0 {
		return math.MaxUint64
	}
	// paid ≤ wagered + MaxRoundLoss always holds, so room ≥ 0.
	room := uint64(r.cfg.MaxRoundLoss + r.wagered - r.paid)
	hi, lo := bits.Mul64(room, 100)
	if hi >= uint64(r.active) {
		return math.MaxUint64
	}
	x, _ := bits.Div64(hi, lo, uint64(r.active))
	return max(x, fair.One)
}

// peekAuto returns the active bet with the lowest limit that the round will
// reach, or nil if no remaining limit is reachable.
func (r *Round) peekAuto() *Bet {
	for r.next < len(r.queue) {
		b := r.queue[r.next]
		if b.Status != BetActive {
			r.next++
			continue
		}
		if b.LimitX100 > r.end {
			return nil
		}
		return b
	}
	return nil
}

func (r *Round) settle(b *Bet, x100 uint64, reason CashoutReason, at time.Time) Event {
	b.Status = BetCashedOut
	b.CashoutX100 = x100
	b.Payout = b.Amount * int64(x100) / 100 // Validate guarantees no overflow
	b.Reason = reason
	r.paid += b.Payout
	r.active -= b.Amount
	return CashedOut{Round: r.id, At: at, Bet: *b}
}
