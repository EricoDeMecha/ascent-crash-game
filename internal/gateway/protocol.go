package gateway

import (
	"cmp"
	"strings"
	"time"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
)

// Client protocol: JSON text frames. Multipliers are hundredths (250 = 2.50x)
// and money is cents, as in the engine. Times are Unix milliseconds of the
// server clock; clients estimate their offset with "time" messages.
//
// Client → server:
//
//	{"type":"bet","id":"r42-a","amount":500,"auto_cashout":200,"client_seed":"f12450…"}
//	{"type":"cashout","id":"c1","bet":"r42-a"}
//	{"type":"time","t":<client ms>}
//
// The bet id is chosen by the client and is its idempotency key: resending a
// bet with the same id never bets twice. "id" on a cash-out only correlates
// the result. Every request is answered with a "result".
//
// Server → client: hello, state, round_opened, round_started, round_ended,
// round_aborted, bets, cashouts, bet_update, balance, result, time, error.

type inMsg struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	Amount      int64  `json:"amount"`
	AutoCashout uint64 `json:"auto_cashout"`
	Bet         string `json:"bet"`
	ClientSeed  string `json:"client_seed"`
	T           int64  `json:"t"`
}

// clientBet is a bet as its owner sees it.
type clientBet struct {
	ID          string `json:"id"`
	Round       uint64 `json:"round"`
	Amount      int64  `json:"amount"`
	AutoCashout uint64 `json:"auto_cashout,omitempty"`
	Status      string `json:"status"`
	Cashout     uint64 `json:"cashout,omitempty"`
	Payout      int64  `json:"payout,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func toClientBet(b engine.Bet) *clientBet {
	status, _ := b.Status.MarshalText()
	return &clientBet{
		ID:          clientBetID(b),
		Round:       b.Round,
		Amount:      b.Amount,
		AutoCashout: b.AutoCashout,
		Status:      string(status),
		Cashout:     b.CashoutX100,
		Payout:      b.Payout,
		Reason:      string(b.Reason),
	}
}

// Engine bet ids are "<user>/<client id>", so ids chosen by different users
// can never collide. Client ids may not contain '/'.
func engineBetID(user, id string) string { return user + "/" + id }
func clientBetID(b engine.Bet) string    { return strings.TrimPrefix(b.ID, b.UserID+"/") }

// roundResult is a finished round with what a player needs to verify it.
type roundResult struct {
	Round       uint64            `json:"round"`
	Crash       uint64            `json:"crash"`
	Seed        string            `json:"seed"`
	Scheme      string            `json:"scheme"`
	ClientSeeds []fair.ClientSeed `json:"client_seeds,omitempty"` // players masked
}

func toRoundResult(e engine.RoundEnded) roundResult {
	r := roundResult{Round: e.Round, Crash: e.CrashX100, Seed: e.Seed.String(), Scheme: cmp.Or(e.Scheme, fair.SchemeSalted)}
	for _, c := range e.ClientSeeds {
		r.ClientSeeds = append(r.ClientSeeds, fair.ClientSeed{Player: maskPlayer(c.Player), Seed: c.Seed})
	}
	return r
}

// maskPlayer shows a player's first and last characters only, as "a***z".
func maskPlayer(name string) string {
	r := []rune(name)
	if len(r) < 2 {
		return string(r) + "***"
	}
	return string(r[0]) + "***" + string(r[len(r)-1])
}

// stateMsg is a full picture of the game: "hello" on connect, "state" after
// the gateway resyncs. Clients replace whatever they had.
type stateMsg struct {
	Type        string        `json:"type"`
	User        string        `json:"user"`
	ServerTime  int64         `json:"server_time"`
	Synced      bool          `json:"synced"` // false until the gateway has the engine's state
	Round       uint64        `json:"round,omitempty"`
	Phase       string        `json:"phase,omitempty"`
	SeedHash    string        `json:"seed_hash,omitempty"`
	BettingEnds int64         `json:"betting_ends,omitempty"`
	StartedAt   int64         `json:"started_at,omitempty"`
	K           float64       `json:"k,omitempty"`
	Players     int           `json:"players"`
	Wagered     int64         `json:"wagered"`
	CashedOut   int           `json:"cashed_out"`
	Paid        int64         `json:"paid"`
	YourBet     *clientBet    `json:"your_bet,omitempty"`
	History     []roundResult `json:"history"` // oldest first
	// Limits are the game's bet rules; absent until synced.
	Limits *engine.Limits `json:"limits,omitempty"`
}

type roundOpenedMsg struct {
	Type        string `json:"type"`
	Round       uint64 `json:"round"`
	BettingEnds int64  `json:"betting_ends"`
	SeedHash    string `json:"seed_hash"`
}

type roundStartedMsg struct {
	Type      string  `json:"type"`
	Round     uint64  `json:"round"`
	StartedAt int64   `json:"started_at"`
	K         float64 `json:"k"`
}

type roundEndedMsg struct {
	Type string `json:"type"`
	roundResult
	End uint64 `json:"end"` // below crash only if the max multiplier stopped the round
}

type roundAbortedMsg struct {
	Type  string `json:"type"`
	Round uint64 `json:"round"`
}

// feedMsg summarizes bets or cash-outs since the last flush. Count and Total
// are running totals for the round, so a client that misses one still ends
// up right. Recent holds only the largest new entries, which keeps the
// message size flat when 20,000 players cash out at once.
type feedMsg struct {
	Type   string     `json:"type"` // "bets" or "cashouts"
	Round  uint64     `json:"round"`
	Count  int        `json:"count"`
	Total  int64      `json:"total"`
	Recent []feedItem `json:"recent"`
}

type feedItem struct {
	User    string `json:"user"`
	Amount  int64  `json:"amount"`
	Cashout uint64 `json:"cashout,omitempty"`
	Payout  int64  `json:"payout,omitempty"`
}

// betUpdateMsg goes only to the bet's owner, on every tab they have open.
type betUpdateMsg struct {
	Type string     `json:"type"`
	Bet  *clientBet `json:"bet"`
}

type resultMsg struct {
	Type  string     `json:"type"`
	ID    string     `json:"id"`
	OK    bool       `json:"ok"`
	Bet   *clientBet `json:"bet,omitempty"`
	Error *errorBody `json:"error,omitempty"`
}

// leaderboardMsg is the standings: the top players by balance and, if the
// player has a balance, their own place.
type leaderboardMsg struct {
	Type    string         `json:"type"`
	Players int            `json:"players"`
	Top     []bus.Standing `json:"top"`
	You     *bus.Standing  `json:"you,omitempty"`
}

// balanceMsg is the player's balance. It may arrive out of order: keep the
// highest version.
type balanceMsg struct {
	Type    string `json:"type"`
	Balance int64  `json:"balance"`
	Version int64  `json:"version"`
}

type timeMsg struct {
	Type   string `json:"type"`
	Client int64  `json:"client"`
	Server int64  `json:"server"`
}

type errorMsg struct {
	Type  string     `json:"type"`
	Error *errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Protocol-level error codes, in addition to the bus codes.
const (
	codeBadRequest      = "bad_request"
	codeRateLimited     = "rate_limited"
	codeTooManyRequests = "too_many_requests"
)

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
