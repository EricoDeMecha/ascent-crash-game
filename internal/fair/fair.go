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
	"crypto/sha512"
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

// ---------------------------------------------------------------- client seeds

// Fairness schemes: how a round's crash point comes from its seed.
const (
	// SchemeSalted is HMAC-SHA256(seed, salt): every crash point is fixed
	// before round 1 by the chain and the public salt.
	SchemeSalted = "salted"
	// SchemeClientSeeds is Spribe's scheme: SHA-512 of the round's seed and
	// the seeds of the first ClientSeedCount players to bet, so the outcome
	// is unknown, to the house too, until those bets are in.
	SchemeClientSeeds = "client_seeds"
)

// ClientSeedCount is how many players' seeds a round takes: the first three
// to bet.
const ClientSeedCount = 3

// ClientSeed is one player's contribution to a round.
type ClientSeed struct {
	Player string `json:"player"`
	Seed   string `json:"seed"`
}

// ValidClientSeed reports whether s may be a client seed: 1–64 letters and
// digits. Seeds are concatenated without separators, as Spribe does, so
// they are kept to characters with no special meaning.
func ValidClientSeed(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range []byte(s) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			return false
		}
	}
	return true
}

// CombinedHash is SHA-512 of the server seed and the client seeds, joined
// as text with nothing between them, in lowercase hex. The server seed is
// the round's chain seed as hex.
func CombinedHash(server string, clients []ClientSeed) string {
	h := sha512.New()
	h.Write([]byte(server))
	for _, c := range clients {
		h.Write([]byte(c.Seed))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CrashFromHash takes the first 13 hex digits (52 bits) of a combined hash
// as a uniform integer and maps it to a crash point, as CrashPoint does.
func CrashFromHash(combined string, edgeBP uint32) uint64 {
	var h uint64
	for _, c := range []byte(combined[:13]) {
		h = h<<4 | uint64(hexDigit(c))
	}
	return CrashFromUniform(h, edgeBP)
}

func hexDigit(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10
	}
	panic("fair: not a hex digit")
}

// ClientSeedsCrash is a client-seeded round's crash point: CombinedHash of
// its chain seed and the client seeds, through CrashFromHash.
func ClientSeedsCrash(seed Seed, clients []ClientSeed, edgeBP uint32) uint64 {
	return CrashFromHash(CombinedHash(seed.String(), clients), edgeBP)
}
