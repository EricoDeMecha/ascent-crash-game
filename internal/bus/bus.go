// Package bus connects the engine and the gateways over NATS.
//
// Subjects for game G:
//
//	crash.G.events         engine → gateways   Envelope, one per engine event
//	crash.G.cmd.bet        request/reply       engine.BetRequest → Reply
//	crash.G.cmd.cashout    request/reply       CashoutRequest    → Reply
//	crash.G.cmd.snapshot   request/reply       (empty)           → SnapshotReply
//	crash.G.keeper.seed    engine → keeper     keeper.SeedRequest → keeper.SeedReply
//
// Events go out on core NATS, which is at-most-once. Every envelope carries
// the engine instance and a sequence number, so a gateway that misses one sees
// the gap and resyncs from a snapshot. Durability for money lives in the
// ledger, which reads the JetStream stream bound to the events subject.
//
// Messages are JSON for now; the envelope's Type keeps the format
// self-describing, so moving to protobuf later is local to this package.
package bus

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"crashgame/internal/engine"
	"crashgame/internal/wallet"
)

// Subjects are the NATS subjects of one game.
type Subjects struct {
	Events   string
	Bet      string
	Cashout  string
	Snapshot string
	Seed     string // the keeper's: a round's seed, for the game's engine only
}

var validGame = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// SubjectsFor returns the subjects of game, which must be a plain token
// (letters, digits, '-' and '_').
func SubjectsFor(game string) (Subjects, error) {
	if !validGame.MatchString(game) {
		return Subjects{}, fmt.Errorf("bus: invalid game name %q", game)
	}
	p := "crash." + game
	return Subjects{
		Events:   p + ".events",
		Bet:      p + ".cmd.bet",
		Cashout:  p + ".cmd.cashout",
		Snapshot: p + ".cmd.snapshot",
		Seed:     p + ".keeper.seed",
	}, nil
}

// Envelope wraps one engine event on the events subject.
type Envelope struct {
	Instance string `json:"instance"` // changes when the engine restarts
	// Epoch is the fencing token of the engine that sent the event (0 when
	// running without leases). A new leader has a larger one, so a gateway
	// can ignore an engine that has been replaced but has not noticed yet.
	Epoch uint64          `json:"epoch,omitempty"`
	Seq   uint64          `json:"seq"` // 1, 2, 3… per instance
	Type  string          `json:"type"`
	Data  json.RawMessage `json:"data"`
}

// Event type names on the wire.
const (
	TypeRoundOpened  = "round_opened"
	TypeBetPlaced    = "bet_placed"
	TypeRoundStarted = "round_started"
	TypeCashedOut    = "cashed_out"
	TypeRoundEnded   = "round_ended"
	TypeRoundAborted = "round_aborted"
)

func eventType(ev engine.Event) (string, error) {
	switch ev.(type) {
	case engine.RoundOpened:
		return TypeRoundOpened, nil
	case engine.BetPlaced:
		return TypeBetPlaced, nil
	case engine.RoundStarted:
		return TypeRoundStarted, nil
	case engine.CashedOut:
		return TypeCashedOut, nil
	case engine.RoundEnded:
		return TypeRoundEnded, nil
	case engine.RoundAborted:
		return TypeRoundAborted, nil
	}
	return "", fmt.Errorf("bus: unknown event type %T", ev)
}

// Encode wraps ev in an envelope.
func Encode(instance string, seq uint64, ev engine.Event) (Envelope, error) {
	typ, err := eventType(ev)
	if err != nil {
		return Envelope{}, err
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return Envelope{}, fmt.Errorf("bus: encode %s: %w", typ, err)
	}
	return Envelope{Instance: instance, Seq: seq, Type: typ, Data: data}, nil
}

// Event decodes the envelope's payload.
func (e Envelope) Event() (engine.Event, error) {
	var (
		ev  engine.Event
		err error
	)
	switch e.Type {
	case TypeRoundOpened:
		ev, err = decode[engine.RoundOpened](e.Data)
	case TypeBetPlaced:
		ev, err = decode[engine.BetPlaced](e.Data)
	case TypeRoundStarted:
		ev, err = decode[engine.RoundStarted](e.Data)
	case TypeCashedOut:
		ev, err = decode[engine.CashedOut](e.Data)
	case TypeRoundEnded:
		ev, err = decode[engine.RoundEnded](e.Data)
	case TypeRoundAborted:
		ev, err = decode[engine.RoundAborted](e.Data)
	default:
		return nil, fmt.Errorf("bus: unknown event type %q", e.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("bus: decode %s: %w", e.Type, err)
	}
	return ev, nil
}

func decode[T engine.Event](data []byte) (engine.Event, error) {
	var v T
	err := json.Unmarshal(data, &v)
	return v, err
}

// CashoutRequest asks to cash out one bet in the running round.
type CashoutRequest struct {
	UserID string `json:"user"`
	BetID  string `json:"bet"`
}

// Reply answers a bet or cash-out request. Bet may be set alongside Error,
// for example a cash-out that lost the race to an auto cash-out.
type Reply struct {
	Bet   *engine.Bet `json:"bet,omitempty"`
	Error *Error      `json:"error,omitempty"`
}

// SnapshotReply is the engine's state plus the instance it belongs to.
type SnapshotReply struct {
	Instance string          `json:"instance"`
	Epoch    uint64          `json:"epoch,omitempty"`
	Snapshot engine.Snapshot `json:"snapshot"`
}

// Error codes, stable across the wire to gateways and on to clients.
const (
	CodeInvalidBet        = "invalid_bet"
	CodeBettingClosed     = "betting_closed"
	CodeAlreadyBet        = "already_bet"
	CodeBetIDConflict     = "bet_id_conflict"
	CodeNoSuchBet         = "no_such_bet"
	CodeRoundNotRunning   = "round_not_running"
	CodeBetNotActive      = "bet_not_active"
	CodeDuplicateRequest  = "duplicate_request"
	CodeInsufficientFunds = "insufficient_funds"
	CodeUnavailable       = "unavailable" // no engine answering, or it is overloaded
	CodeTimeout           = "timeout"     // outcome unknown: retry with the same bet id
	CodeInternal          = "internal"
)

var codes = []struct {
	err  error
	code string
}{
	{engine.ErrInvalidBet, CodeInvalidBet},
	{engine.ErrBettingClosed, CodeBettingClosed},
	{engine.ErrAlreadyBet, CodeAlreadyBet},
	{engine.ErrBetIDConflict, CodeBetIDConflict},
	{engine.ErrNoSuchBet, CodeNoSuchBet},
	{engine.ErrRoundNotRunning, CodeRoundNotRunning},
	{engine.ErrBetNotActive, CodeBetNotActive},
	{engine.ErrDuplicateRequest, CodeDuplicateRequest},
	{wallet.ErrInsufficientFunds, CodeInsufficientFunds},
	{wallet.ErrInvalidAmount, CodeInvalidBet},
	{engine.ErrStopped, CodeUnavailable},
}

// Error is an engine error as carried over the bus. errors.Is matches it
// against the engine and wallet sentinel errors it stands for.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Is reports whether target is the sentinel error for e's code.
func (e *Error) Is(target error) bool {
	for _, c := range codes {
		if c.code == e.Code && c.err == target {
			return true
		}
	}
	return false
}

// ToError converts an engine-side error for the wire. Unknown errors become
// CodeInternal with a generic message, so internals never reach clients.
func ToError(err error) *Error {
	if err == nil {
		return nil
	}
	var be *Error
	if errors.As(err, &be) {
		return be
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return &Error{Code: c.code, Message: err.Error()}
		}
	}
	return &Error{Code: CodeInternal, Message: "internal error"}
}
