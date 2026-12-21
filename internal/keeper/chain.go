package keeper

import (
	"fmt"

	"crashgame/internal/fair"
)

// stride is how far apart the keeper's checkpoints are: a seed costs at most
// stride hashes, and a million-round chain needs about a thousand
// checkpoints (31 KB) instead of the whole chain (32 MB).
const stride = 1024

// checkpoints yields any link of a hash chain from every stride-th link.
// Link i is SHA-256 applied n−i times to the secret (link n); link 0 is the
// public commitment, and round i plays link i.
type checkpoints struct {
	n      uint64
	stride uint64
	secret fair.Seed   // link n
	marks  []fair.Seed // marks[j] is link j·stride
}

// newCheckpoints walks the chain once, from the secret down to the
// commitment, keeping every stride-th link.
func newCheckpoints(secret fair.Seed, n int, stride int) *checkpoints {
	c := &checkpoints{n: uint64(n), stride: uint64(stride), secret: secret}
	c.marks = make([]fair.Seed, c.n/c.stride+1)
	s := secret
	for i := c.n; ; i-- {
		if i%c.stride == 0 {
			c.marks[i/c.stride] = s
		}
		if i == 0 {
			break
		}
		s = s.Hash()
	}
	return c
}

// Commitment is link 0, published before round 1.
func (c *checkpoints) Commitment() fair.Seed { return c.marks[0] }

// Len is the number of playable rounds.
func (c *checkpoints) Len() uint64 { return c.n }

// Seed returns round's link: from the checkpoint at or above it, hashed
// down.
func (c *checkpoints) Seed(round uint64) (fair.Seed, error) {
	if round == 0 || round > c.n {
		return fair.Seed{}, fmt.Errorf("%w: round %d, chain has %d", fair.ErrChainExhausted, round, c.n)
	}
	at := (round + c.stride - 1) / c.stride * c.stride
	s := c.secret
	if at < c.n {
		s = c.marks[at/c.stride]
	} else {
		at = c.n
	}
	for ; at > round; at-- {
		s = s.Hash()
	}
	return s, nil
}
