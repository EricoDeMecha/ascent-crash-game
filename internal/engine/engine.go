package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"crashgame/internal/fair"
	"crashgame/internal/wallet"
)

// Sink receives every event in order, numbered 1, 2, 3… for the life of the
// Engine. Consumers use the numbers to detect missed events and then resync
// from a Snapshot. It is called from the engine's actor goroutine, so it must
// not block for long. In production it appends to a durable log (JetStream)
// and returns once the append is acknowledged.
type Sink interface {
	Publish(seq uint64, ev Event)
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(seq uint64, ev Event)

// Publish implements Sink.
func (f SinkFunc) Publish(seq uint64, ev Event) { f(seq, ev) }

// historyLen is how many past rounds a Snapshot carries.
const historyLen = 20

// Snapshot is the engine's state at one point in the event stream: applying
// events Seq+1, Seq+2… to it reproduces the live state.
type Snapshot struct {
	Seq         uint64       `json:"seq"`
	Round       uint64       `json:"round"`
	Phase       Phase        `json:"phase"`
	SeedHash    fair.Seed    `json:"seed_hash"`
	BettingEnds time.Time    `json:"betting_ends"`
	StartedAt   time.Time    `json:"started_at,omitzero"`
	K           float64      `json:"k"`
	Bets        []Bet        `json:"bets"`
	History     []RoundEnded `json:"history"` // oldest first
	Limits      Limits       `json:"limits"`
}

// SeedSource yields each round's chain seed. The engine asks for a round's
// seed once the round is recorded open (Config.OpenRound), just before it
// opens it. In production the source is the keeper (internal/keeper), which
// releases one round at a time; LocalSeeds serves a chain held in memory.
//
// An error that wraps ErrSeedUnavailable is retried every second, and the
// game waits between rounds until the seed arrives. Any other error stops
// Run: the engine never plays a round without its seed.
type SeedSource interface {
	Seed(ctx context.Context, round uint64) (fair.Seed, error)
}

// ErrSeedUnavailable marks a SeedSource error worth retrying, such as the
// keeper being unreachable.
var ErrSeedUnavailable = errors.New("engine: seed unavailable")

// LocalSeeds serves seeds from a chain held in memory, for development
// without a database, tests and the simulator.
func LocalSeeds(c *fair.Chain) SeedSource { return localSeeds{c} }

type localSeeds struct{ c *fair.Chain }

func (l localSeeds) Seed(_ context.Context, round uint64) (fair.Seed, error) { return l.c.Seed(round) }

// Config configures an Engine.
type Config struct {
	Round         RoundConfig
	BettingWindow time.Duration
	FirstRound    uint64 // default 1; set it when resuming
	// OpenRound, if set, records that a round is about to open, before any
	// of its events exist. A restarted engine resumes after the last
	// recorded round, so a round's seed is never used twice. Failures are
	// retried every second; the engine waits rather than play unrecorded.
	Now       func() time.Time // default time.Now
	OpenRound func(ctx context.Context, round uint64) error
	// Halt, if set, stops the engine the moment it is closed: mid-round,
	// without finishing or aborting the round and without publishing
	// anything more. It is for an engine that has lost its lease, whose
	// round now belongs to its successor, which voids it and refunds the
	// stakes. Run then returns ErrHalted.
	Halt   <-chan struct{}
	Logger *slog.Logger // default slog.Default()
}

// ErrHalted is returned by Run after Config.Halt closes.
var ErrHalted = errors.New("engine: halted: no longer the game's engine")

// Engine runs one game's rounds back to back. Exactly one goroutine, the one
// inside Run, touches round state. PlaceBet and Cashout send it commands, so
// every decision is made in a single order with no locks.
//
// In production exactly one Engine per game runs at a time, holding a lease
// (internal/lease). A standby takes over at the next round, after the last
// one recorded, and the ledger voids the round its predecessor left open.
type Engine struct {
	cfg     Config
	seeds   SeedSource
	wallet  wallet.Wallet
	sink    Sink
	log     *slog.Logger
	cmds    chan any
	done    chan struct{}
	started atomic.Bool

	// Owned by the actor goroutine.
	seq         uint64
	bettingEnds time.Time
	history     []RoundEnded
}

// New validates cfg and returns an Engine. Call Run to start it.
func New(cfg Config, seeds SeedSource, w wallet.Wallet, sink Sink) (*Engine, error) {
	if err := cfg.Round.Validate(); err != nil {
		return nil, err
	}
	if cfg.BettingWindow <= 0 {
		return nil, errors.New("engine: betting window must be positive")
	}
	if seeds == nil || w == nil || sink == nil {
		return nil, errors.New("engine: seeds, wallet and sink are required")
	}
	if cfg.FirstRound == 0 {
		cfg.FirstRound = 1
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Engine{
		cfg:    cfg,
		seeds:  seeds,
		wallet: w,
		sink:   sink,
		log:    cfg.Logger,
		cmds:   make(chan any), // unbuffered: a successful send means the actor has the command
		done:   make(chan struct{}),
	}, nil
}

// Idempotency keys for wallet operations. A bet id is single-use per user.
func DebitKey(userID, betID string) string  { return "bet:" + userID + ":" + betID }
func RefundKey(userID, betID string) string { return "refund:" + userID + ":" + betID }
func PayoutKey(round uint64, betID string) string {
	return "payout:" + strconv.FormatUint(round, 10) + ":" + betID
}

type placeCmd struct {
	req    BetRequest
	replay bool // the debit was already applied by an earlier attempt
	reply  chan placeReply
}

type placeReply struct {
	bet Bet
	err error
}

type cashoutCmd struct {
	userID, betID string
	reply         chan cashoutReply
}

type cashoutReply struct {
	bet Bet
	err error
}

type snapshotCmd struct {
	reply chan Snapshot
}

// PlaceBet debits the stake and enters the bet into the round now taking
// bets. The debit happens here, outside the actor, so the actor never waits
// on the database. If the round rejects the bet, the stake is refunded.
//
// Retrying with the same request is safe: it returns the original bet if that
// was accepted, and ErrDuplicateRequest if it was not. It never debits twice.
func (e *Engine) PlaceBet(ctx context.Context, req BetRequest) (Bet, error) {
	if err := e.cfg.Round.checkBet(req); err != nil {
		return Bet{}, err
	}
	replay := false
	debit := wallet.Transfer{Key: DebitKey(req.UserID, req.ID), Kind: wallet.KindBet, UserID: req.UserID, Amount: req.Amount, BetID: req.ID}
	switch err := e.wallet.Debit(ctx, debit); {
	case errors.Is(err, wallet.ErrDuplicate):
		replay = true
	case err != nil:
		return Bet{}, err
	}
	reply := make(chan placeReply, 1)
	if err := e.send(ctx, placeCmd{req: req, replay: replay, reply: reply}); err != nil {
		if !replay {
			err = errors.Join(err, e.refund(req.UserID, req.ID, req.Amount, 0))
		}
		return Bet{}, err
	}
	r := <-reply // the actor always replies once it has the command
	if r.err != nil && !replay {
		return Bet{}, errors.Join(r.err, e.refund(req.UserID, req.ID, req.Amount, 0))
	}
	return r.bet, r.err
}

// Cashout cashes out the caller's bet in the running round, at the curve's
// value when the actor receives the request. If an auto cash-out already paid
// the bet, it returns the bet with ErrBetNotActive.
func (e *Engine) Cashout(ctx context.Context, userID, betID string) (Bet, error) {
	reply := make(chan cashoutReply, 1)
	if err := e.send(ctx, cashoutCmd{userID: userID, betID: betID, reply: reply}); err != nil {
		return Bet{}, err
	}
	r := <-reply
	return r.bet, r.err
}

// Snapshot returns the current round's state and recent history, consistent
// with the event stream up to Snapshot.Seq.
func (e *Engine) Snapshot(ctx context.Context) (Snapshot, error) {
	reply := make(chan Snapshot, 1)
	if err := e.send(ctx, snapshotCmd{reply: reply}); err != nil {
		return Snapshot{}, err
	}
	return <-reply, nil
}

func (e *Engine) send(ctx context.Context, cmd any) error {
	select {
	case e.cmds <- cmd:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-e.done:
		return ErrStopped
	}
}

// Run plays rounds until ctx is canceled or the seed chain runs out. When ctx
// is canceled during betting, the round is aborted and every bet refunded.
// When it is canceled during a running round, that round plays to its end
// first, because aborting would let players exit a round they could lose.
func (e *Engine) Run(ctx context.Context) error {
	if !e.started.CompareAndSwap(false, true) {
		return errors.New("engine: Run called twice")
	}
	defer close(e.done)
	for id := e.cfg.FirstRound; ; id++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.halted() {
			return ErrHalted
		}
		if err := e.openRound(ctx, id); err != nil {
			return err
		}
		seed, err := e.seed(ctx, id)
		if err != nil {
			return err
		}
		if err := e.runRound(ctx, NewRound(id, seed, e.cfg.Round)); err != nil {
			return err
		}
	}
}

// seed fetches round id's seed, retrying while the source is unavailable.
func (e *Engine) seed(ctx context.Context, id uint64) (fair.Seed, error) {
	for {
		seed, err := e.seeds.Seed(ctx, id)
		if err == nil {
			return seed, nil
		}
		if e.halted() {
			return fair.Seed{}, ErrHalted
		}
		if ctx.Err() != nil {
			return fair.Seed{}, ctx.Err()
		}
		if !errors.Is(err, ErrSeedUnavailable) {
			return fair.Seed{}, fmt.Errorf("engine: round %d: %w", id, err)
		}
		e.log.Error("the round's seed is unavailable; the game waits and retries", "round", id, "err", err)
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return fair.Seed{}, ctx.Err()
		case <-e.cfg.Halt:
			return fair.Seed{}, ErrHalted
		}
	}
}

func (e *Engine) openRound(ctx context.Context, id uint64) error {
	if e.cfg.OpenRound == nil {
		return nil
	}
	for {
		err := e.cfg.OpenRound(ctx, id)
		if err == nil {
			return nil
		}
		e.log.Error("recording round open failed; retrying", "round", id, "err", err)
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		case <-e.cfg.Halt:
			return ErrHalted
		}
	}
}

func (e *Engine) runRound(ctx context.Context, r *Round) error {
	now := e.cfg.Now()
	bettingEnds := now.Add(e.cfg.BettingWindow)
	e.bettingEnds = bettingEnds
	e.publish(RoundOpened{Round: r.ID(), At: now, BettingEnds: bettingEnds, SeedHash: r.seed.Hash()})

	stop := ctx.Done()
	for r.Phase() != PhaseEnded {
		if e.halted() { // before select, which would pick at random among ready cases
			e.log.Warn("halted mid-round; the next engine voids it", "round", r.ID(), "phase", r.Phase())
			return ErrHalted
		}
		deadline := bettingEnds
		if r.Phase() == PhaseRunning {
			deadline = r.nextDeadline()
		}
		timer := time.NewTimer(deadline.Sub(e.cfg.Now()))
		select {
		case <-e.cfg.Halt:
			timer.Stop()
			e.log.Warn("halted mid-round; the next engine voids it", "round", r.ID(), "phase", r.Phase())
			return ErrHalted
		case <-stop:
			if r.Phase() == PhaseBetting {
				timer.Stop()
				e.abort(r)
				return ctx.Err()
			}
			stop = nil // let the running round finish
		case cmd := <-e.cmds:
			e.handle(r, cmd)
		case <-timer.C:
			if r.Phase() == PhaseBetting {
				e.publish(r.Start(e.cfg.Now())...)
			} else {
				e.publish(r.Advance(e.cfg.Now())...)
			}
		}
		timer.Stop()
	}
	return nil
}

func (e *Engine) halted() bool {
	select {
	case <-e.cfg.Halt:
		return true
	default:
		return false
	}
}

func (e *Engine) handle(r *Round, cmd any) {
	now := e.cfg.Now()
	switch c := cmd.(type) {
	case placeCmd:
		if c.replay {
			// The stake was debited by an earlier attempt. Only report the bet
			// if that attempt was accepted; never accept a bet on a replay,
			// because the first attempt may have been refunded.
			b, ok := r.Bet(c.req.ID)
			if !ok || b.UserID != c.req.UserID {
				c.reply <- placeReply{err: ErrDuplicateRequest}
				return
			}
			c.reply <- placeReply{bet: b}
			return
		}
		b, evs, err := r.PlaceBet(c.req, now)
		e.publish(evs...)
		c.reply <- placeReply{bet: b, err: err}
	case cashoutCmd:
		b, evs, err := r.Cashout(c.userID, c.betID, now)
		e.publish(evs...)
		c.reply <- cashoutReply{bet: b, err: err}
	case snapshotCmd:
		c.reply <- Snapshot{
			Seq:         e.seq,
			Round:       r.ID(),
			Phase:       r.Phase(),
			SeedHash:    r.seed.Hash(),
			BettingEnds: e.bettingEnds,
			StartedAt:   r.StartedAt(),
			K:           e.cfg.Round.Curve.K,
			Bets:        r.Bets(),
			History:     slices.Clone(e.history),
			Limits:      e.cfg.Round.Limits(),
		}
	default:
		panic(fmt.Sprintf("engine: unknown command %T", cmd))
	}
}

func (e *Engine) abort(r *Round) {
	refunded, ev := r.Abort(e.cfg.Now())
	e.publish(ev)
	for _, b := range refunded {
		_ = e.refund(b.UserID, b.ID, b.Amount, b.Round) // refund logs failures
	}
}

// refund returns a stake. It ignores the caller's context: a refund must not
// be skipped because the player's request was canceled.
func (e *Engine) refund(userID, betID string, amount int64, round uint64) error {
	err := e.wallet.Credit(context.Background(), wallet.Transfer{
		Key: RefundKey(userID, betID), Kind: wallet.KindRefund, UserID: userID, Amount: amount, Round: round, BetID: betID,
	})
	if err == nil || errors.Is(err, wallet.ErrDuplicate) {
		return nil
	}
	e.log.Error("refund failed; needs reconciliation", "user", userID, "bet", betID, "amount", amount, "err", err)
	return fmt.Errorf("engine: refund failed: %w", err)
}

func (e *Engine) publish(evs ...Event) {
	for _, ev := range evs {
		if end, ok := ev.(RoundEnded); ok {
			e.history = append(e.history, end)
			if len(e.history) > historyLen {
				e.history = slices.Delete(e.history, 0, len(e.history)-historyLen)
			}
		}
		e.seq++
		e.sink.Publish(e.seq, ev)
	}
}

// WalletSettler returns a Sink that credits each payout to w and then passes
// every event to next (which may be nil). This is the in-process stand-in for
// the ledger writer, which in production consumes the durable event log.
func WalletSettler(w wallet.Wallet, next Sink, log *slog.Logger) Sink {
	if log == nil {
		log = slog.Default()
	}
	return SinkFunc(func(seq uint64, ev Event) {
		if c, ok := ev.(CashedOut); ok {
			err := w.Credit(context.Background(), wallet.Transfer{
				Key: PayoutKey(c.Round, c.Bet.ID), Kind: wallet.KindPayout, UserID: c.Bet.UserID,
				Amount: c.Bet.Payout, Round: c.Round, BetID: c.Bet.ID,
			})
			if err != nil && !errors.Is(err, wallet.ErrDuplicate) {
				log.Error("payout credit failed; needs reconciliation", "round", c.Round, "bet", c.Bet.ID, "err", err)
			}
		}
		if next != nil {
			next.Publish(seq, ev)
		}
	})
}
