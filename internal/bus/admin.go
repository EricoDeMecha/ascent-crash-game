package bus

import (
	"context"
	"time"
)

// SubjectAdminStats answers AdminStatsRequest with AdminStats: the house's
// figures from the ledger, for the admin dashboard. Only the ledger serves
// it; without a database there are no responders.
const SubjectAdminStats = "crash.admin.stats"

// AdminStatsRequest asks for one game's figures.
type AdminStatsRequest struct {
	Game   string `json:"game"`
	Rounds int    `json:"rounds"`  // recent rounds to list, newest first
	MinBet int64  `json:"min_bet"` // players below it count as broke
}

// AdminTotals sums ended rounds. The house's result is Wagered − Paid.
type AdminTotals struct {
	Rounds  int64 `json:"rounds"`
	Aborted int64 `json:"aborted"`
	Bets    int64 `json:"bets"`
	Wagered int64 `json:"wagered"`
	Paid    int64 `json:"paid"`
}

// AdminRound is one round as the ledger booked it.
type AdminRound struct {
	Round   uint64    `json:"round"`
	EndedAt time.Time `json:"ended_at,omitzero"`
	Status  string    `json:"status"` // ended or aborted
	Crash   uint64    `json:"crash"`
	Bets    int64     `json:"bets"`
	Wagered int64     `json:"wagered"`
	Paid    int64     `json:"paid"`
}

// AdminPlayer is a player's balance against what they were granted.
type AdminPlayer struct {
	User      string `json:"user"`
	Balance   int64  `json:"balance"`
	Deposited int64  `json:"deposited"`
}

// AdminWin is one cash-out: the stake and what it paid, stake included.
type AdminWin struct {
	User   string `json:"user"`
	Round  uint64 `json:"round"`
	Stake  int64  `json:"stake"`
	Payout int64  `json:"payout"`
}

// AdminPlayers summarizes every player account.
type AdminPlayers struct {
	Total     int64 `json:"total"`
	Broke     int64 `json:"broke"`
	Balances  int64 `json:"balances"`
	Deposited int64 `json:"deposited"`
}

// AdminHealth is how well the ledger keeps up.
type AdminHealth struct {
	LedgerSeq   uint64 `json:"ledger_seq"`   // events applied
	StreamSeq   uint64 `json:"stream_seq"`   // events in the stream
	EngineToken int64  `json:"engine_token"` // fencing token of the current leader: the lease revision it took over at; rises with every takeover
	Unplaced    int64  `json:"unplaced"`     // stakes debited over a minute ago, not yet placed
}

// AdminAudit cross-checks the books. It is recomputed about once a minute,
// because it sums every entry.
type AdminAudit struct {
	At           time.Time `json:"at"`
	HouseAccount int64     `json:"house_account"` // the house's ledger account
	BooksSum     int64     `json:"books_sum"`     // all entries; 0 when the books balance
}

// AdminStats is the reply to AdminStatsRequest. Money is cents.
type AdminStats struct {
	At      time.Time     `json:"at"`
	All     AdminTotals   `json:"all"`
	Day     AdminTotals   `json:"day"` // rounds ended in the last 24 hours
	Rounds  []AdminRound  `json:"rounds"`
	Players AdminPlayers  `json:"players"`
	Winners []AdminPlayer `json:"winners"`  // most up on their deposits
	Losers  []AdminPlayer `json:"losers"`   // most down
	BigWins []AdminWin    `json:"big_wins"` // largest profits in recent rounds
	Health  AdminHealth   `json:"health"`
	Audit   AdminAudit    `json:"audit"`
}

// AdminStats fetches the house's figures from the ledger.
func (c *Client) AdminStats(ctx context.Context, req AdminStatsRequest) (AdminStats, error) {
	var s AdminStats
	err := c.request(ctx, SubjectAdminStats, req, &s)
	return s, err
}
