package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/ledger"
)

// ClientOptions configures a Client.
type ClientOptions struct {
	Token      uint64    // the engine's fencing token
	Holder     string    // the engine's name, recorded with each release
	Commitment fair.Seed // the game's published commitment
	// OnFenced is called when the keeper says another engine has taken
	// over, so the engine can halt.
	OnFenced func()
	Timeout  time.Duration // per request; default 5s
}

// Client is the engine's engine.SeedSource: it fetches each round's seed
// from the keeper and verifies it before the engine plays it. A seed that
// does not chain to the published commitment is refused, so a keeper that
// is wrong or has been tampered with stops the game instead of playing
// rounds players would then fail to verify.
type Client struct {
	nc      *nats.Conn
	subject string
	o       ClientOptions

	mu          sync.Mutex
	anchorRound uint64    // the newest verified round: 0 is the commitment
	anchor      fair.Seed // its seed
}

// NewClient returns a client for game's keeper.
func NewClient(nc *nats.Conn, subject string, o ClientOptions) *Client {
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Second
	}
	return &Client{nc: nc, subject: subject, o: o, anchor: o.Commitment}
}

// ErrBadSeed means the keeper returned a seed that is not the round's link
// of the committed chain.
var ErrBadSeed = errors.New("keeper: the seed does not chain to the game's commitment")

// Seed implements engine.SeedSource.
func (c *Client) Seed(ctx context.Context, round uint64) (fair.Seed, error) {
	b, _ := json.Marshal(SeedRequest{Round: round, Token: c.o.Token, Holder: c.o.Holder})
	rctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	msg, err := c.nc.RequestWithContext(rctx, c.subject, b)
	if err != nil {
		if ctx.Err() != nil {
			return fair.Seed{}, ctx.Err()
		}
		return fair.Seed{}, fmt.Errorf("%w: keeper: %w", engine.ErrSeedUnavailable, err)
	}
	var r SeedReply
	if err := json.Unmarshal(msg.Data, &r); err != nil {
		return fair.Seed{}, fmt.Errorf("keeper: malformed reply: %w", err)
	}
	if e := r.Error; e != nil {
		switch e.Code {
		case CodeFenced:
			if c.o.OnFenced != nil {
				c.o.OnFenced()
			}
			return fair.Seed{}, ledger.ErrFenced
		case CodeUnavailable:
			return fair.Seed{}, fmt.Errorf("%w: keeper: %s", engine.ErrSeedUnavailable, e.Message)
		case CodeExhausted:
			return fair.Seed{}, fmt.Errorf("%w: keeper: %s", fair.ErrChainExhausted, e.Message)
		}
		return fair.Seed{}, fmt.Errorf("keeper refused round %d: %s: %s", round, e.Code, e.Message)
	}
	if r.Seed == nil {
		return fair.Seed{}, errors.New("keeper: reply without a seed")
	}
	if err := c.verify(round, *r.Seed); err != nil {
		return fair.Seed{}, err
	}
	return *r.Seed, nil
}

// verify checks that hashing seed down to the newest verified round gives
// that round's seed. The first check after a start costs one hash per round
// played so far (a million take well under a second); after that each round
// costs one.
func (c *Client) verify(round uint64, seed fair.Seed) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	from, want := c.anchorRound, c.anchor
	if round <= from { // never asked twice in practice; check from the start
		from, want = 0, c.o.Commitment
	}
	s := seed
	for i := round; i > from; i-- {
		s = s.Hash()
	}
	if s != want {
		return fmt.Errorf("%w: round %d", ErrBadSeed, round)
	}
	c.anchorRound, c.anchor = round, seed
	return nil
}
