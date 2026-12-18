package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"

	"crashgame/internal/engine"
)

// Client is the gateway's side of the bus.
type Client struct {
	nc      *nats.Conn
	subj    Subjects
	timeout time.Duration
}

// NewClient returns a client for game. timeout bounds each request when the
// caller's context has no earlier deadline; 0 means 3s.
func NewClient(nc *nats.Conn, game string, timeout time.Duration) (*Client, error) {
	subj, err := SubjectsFor(game)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Client{nc: nc, subj: subj, timeout: timeout}, nil
}

// PlaceBet sends a bet to the engine. Engine refusals come back as *Error. A
// CodeTimeout error means the outcome is unknown: retrying with the same bet
// id is safe and returns the original result.
func (c *Client) PlaceBet(ctx context.Context, req engine.BetRequest) (engine.Bet, error) {
	var r Reply
	if err := c.request(ctx, c.subj.Bet, req, &r); err != nil {
		return engine.Bet{}, err
	}
	return r.result()
}

// Cashout asks the engine to cash out a bet now.
func (c *Client) Cashout(ctx context.Context, userID, betID string) (engine.Bet, error) {
	var r Reply
	if err := c.request(ctx, c.subj.Cashout, CashoutRequest{UserID: userID, BetID: betID}, &r); err != nil {
		return engine.Bet{}, err
	}
	return r.result()
}

// Snapshot fetches the engine's current state.
func (c *Client) Snapshot(ctx context.Context) (SnapshotReply, error) {
	var raw json.RawMessage
	if err := c.request(ctx, c.subj.Snapshot, struct{}{}, &raw); err != nil {
		return SnapshotReply{}, err
	}
	var r Reply // an engine error comes back as a Reply
	if json.Unmarshal(raw, &r) == nil && r.Error != nil {
		return SnapshotReply{}, r.Error
	}
	var s SnapshotReply
	if err := json.Unmarshal(raw, &s); err != nil {
		return SnapshotReply{}, fmt.Errorf("bus: decode snapshot: %w", err)
	}
	return s, nil
}

// Subscribe calls fn with every event envelope, in arrival order, on one
// goroutine. Malformed messages are skipped; the sequence gap they leave
// makes the consumer resync.
func (c *Client) Subscribe(fn func(Envelope)) (*nats.Subscription, error) {
	sub, err := c.nc.Subscribe(c.subj.Events, func(m *nats.Msg) {
		var env Envelope
		if json.Unmarshal(m.Data, &env) == nil {
			fn(env)
		}
	})
	if err != nil {
		return nil, err
	}
	return sub, c.nc.Flush()
}

// Balance fetches a player's balance from the ledger.
func (c *Client) Balance(ctx context.Context, userID string) (BalanceUpdate, error) {
	var b BalanceUpdate
	err := c.request(ctx, SubjectBalanceGet, BalanceRequest{UserID: userID}, &b)
	return b, err
}

// Leaderboard fetches the standings.
func (c *Client) Leaderboard(ctx context.Context, req LeaderboardRequest) (Leaderboard, error) {
	var lb Leaderboard
	err := c.request(ctx, SubjectLeaderboardGet, req, &lb)
	return lb, err
}

// SubscribeBalances calls fn with every balance change, for all players.
func (c *Client) SubscribeBalances(fn func(BalanceUpdate)) (*nats.Subscription, error) {
	sub, err := c.nc.Subscribe(SubjectBalance, func(m *nats.Msg) {
		var b BalanceUpdate
		if json.Unmarshal(m.Data, &b) == nil {
			fn(b)
		}
	})
	if err != nil {
		return nil, err
	}
	return sub, c.nc.Flush()
}

func (c *Client) request(ctx context.Context, subject string, req, resp any) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	m, err := c.nc.RequestWithContext(ctx, subject, b)
	switch {
	case errors.Is(err, nats.ErrNoResponders):
		return &Error{Code: CodeUnavailable, Message: "no engine is serving this game"}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, nats.ErrTimeout):
		return &Error{Code: CodeTimeout, Message: "engine did not answer in time; retry with the same bet id"}
	case err != nil:
		return &Error{Code: CodeUnavailable, Message: err.Error()}
	}
	if err := json.Unmarshal(m.Data, resp); err != nil {
		return fmt.Errorf("bus: decode reply: %w", err)
	}
	return nil
}

func (r Reply) result() (engine.Bet, error) {
	var bet engine.Bet
	if r.Bet != nil {
		bet = *r.Bet
	}
	if r.Error != nil {
		return bet, r.Error
	}
	return bet, nil
}
