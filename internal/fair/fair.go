// Package fair implements the provably fair randomness behind each round.
//
// Rounds draw their seeds from a reverse SHA-256 hash chain. The operator
// publishes the chain's terminal hash before round 1. After each round the
// seed is revealed, and anyone can check that SHA-256(seed) equals the
// previous link. Each crash point is an HMAC of the seed with a public salt
// that was committed to in advance (for example a future block hash), so the
// operator cannot have searched for favorable seeds either.
package fair

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
)

// One is the multiplier 1.00x in fixed-point hundredths. All multipliers in
// this module are hundredths: 250 means 2.50x.
const One uint64 = 100

// span is 2^52: CrashPoint takes 52 bits of the HMAC as a uniform integer.
const span uint64 = 1 << 52

// ErrChainExhausted is returned when a round number lies outside the chain.
var ErrChainExhausted = errors.New("fair: hash chain exhausted")

// Seed is one link of the hash chain.
type Seed [32]byte

// String returns the seed as lowercase hex.
func (s Seed) String() string { return hex.EncodeToString(s[:]) }

// Hash returns SHA-256(s), which is the link before s in the chain.
func (s Seed) Hash() Seed { return sha256.Sum256(s[:]) }

// MarshalText encodes the seed as hex, so it appears in JSON as a string.
func (s Seed) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText decodes a hex seed.
func (s *Seed) UnmarshalText(b []byte) error {
	v, err := ParseSeed(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// ParseSeed decodes a 64-character hex seed.
func ParseSeed(h string) (Seed, error) {
	var s Seed
	b, err := hex.DecodeString(h)
	if err != nil {
		return s, fmt.Errorf("fair: parse seed: %w", err)
	}
	if len(b) != len(s) {
		return s, fmt.Errorf("fair: parse seed: want %d bytes, got %d", len(s), len(b))
	}
	copy(s[:], b)
	return s, nil
}

// RandomSeed returns a seed from the OS CSPRNG.
func RandomSeed() Seed {
	var s Seed
	_, _ = rand.Read(s[:]) // crypto/rand.Read never fails as of Go 1.24
	return s
}

// Chain is a precomputed hash chain. links[0] is the public commitment and
// round i (1-based) uses links[i], where links[i-1] == SHA-256(links[i]).
//
// It is held in memory here. A production chain of ~10M rounds is 320 MB, so
// it belongs in a database table keyed by round, generated once offline.
type Chain struct {
	links []Seed
}

// NewChain builds a chain of n rounds from a fresh random secret.
func NewChain(n int) *Chain { return ChainFrom(RandomSeed(), n) }

// ChainFrom builds a chain of n rounds whose last link is secret.
func ChainFrom(secret Seed, n int) *Chain {
	links := make([]Seed, n+1)
	links[n] = secret
	for i := n; i > 0; i-- {
		links[i-1] = links[i].Hash()
	}
	return &Chain{links: links}
}

// Commitment is the terminal hash to publish before round 1 is played.
func (c *Chain) Commitment() Seed { return c.links[0] }

// Len is the number of playable rounds.
func (c *Chain) Len() int { return len(c.links) - 1 }

// Seed returns the secret seed for a round (1-based).
func (c *Chain) Seed(round uint64) (Seed, error) {
	if round == 0 || round > uint64(c.Len()) {
		return Seed{}, fmt.Errorf("%w: round %d, chain has %d", ErrChainExhausted, round, c.Len())
	}
	return c.links[round], nil
}

// Verify reports whether revealed is the link that follows prev, meaning
// SHA-256(revealed) == prev.
func Verify(revealed, prev Seed) bool { return revealed.Hash() == prev }

// CrashPoint derives a round's crash multiplier, in hundredths, from its seed
// and the public salt. edgeBP is the house edge in basis points (100 = 1%).
//
// It is a pure function of public-after-the-fact inputs. It must never take
// bets, exposure or anything else the operator controls as input.
func CrashPoint(seed Seed, salt []byte, edgeBP uint32) uint64 {
	mac := hmac.New(sha256.New, seed[:])
	mac.Write(salt)
	sum := mac.Sum(nil)
	h := binary.BigEndian.Uint64(sum[:8]) >> 12 // top 52 bits, uniform in [0, 2^52)
	return CrashFromUniform(h, edgeBP)
}

// CrashFromUniform maps h, uniform in [0, 2^52), to
//
//	floor(100 · (1−e) / (1 − h/2^52)) hundredths, and at least 1.00x.
//
// That gives P(crash ≥ x) = (1−e)/x for every x ≥ 1.01, so a cash-out at any
// target x returns exactly 1−e on average. It panics if edgeBP ≥ 10000.
func CrashFromUniform(h uint64, edgeBP uint32) uint64 {
	if edgeBP >= 10000 {
		panic("fair: house edge must be below 100%")
	}
	h &= span - 1
	// 100·(1−e)/(1−r) = (10000−edgeBP) · 2^52 / (100 · (2^52 − h)), computed
	// exactly in 128 bits. hi ≤ 2 and the divisor ≥ 100, so Div64 cannot panic.
	hi, lo := bits.Mul64(uint64(10000-edgeBP), span)
	q, _ := bits.Div64(hi, lo, 100*(span-h))
	return max(q, One)
}

// TheoryAtLeast is the exact probability that the crash point is at least
// x100, for x100 ≥ 1.01x. It is 1 at or below 1.00x.
func TheoryAtLeast(x100 uint64, edgeBP uint32) float64 {
	if x100 <= One {
		return 1
	}
	return (1 - float64(edgeBP)/10000) * 100 / float64(x100)
}
