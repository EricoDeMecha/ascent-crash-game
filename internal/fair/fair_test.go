package fair

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestChainLinksVerify(t *testing.T) {
	c := ChainFrom(Seed{1, 2, 3}, 100)
	prev := c.Commitment()
	for i := uint64(1); i <= 100; i++ {
		s, err := c.Seed(i)
		if err != nil {
			t.Fatal(err)
		}
		if !Verify(s, prev) {
			t.Fatalf("round %d: seed does not hash to the previous link", i)
		}
		prev = s
	}
	if _, err := c.Seed(101); err == nil {
		t.Fatal("expected ErrChainExhausted past the end of the chain")
	}
	if _, err := c.Seed(0); err == nil {
		t.Fatal("expected an error for round 0")
	}
}

func TestParseSeedRoundTrip(t *testing.T) {
	s := RandomSeed()
	got, err := ParseSeed(s.String())
	if err != nil || got != s {
		t.Fatalf("round trip failed: %v %v", got, err)
	}
	if _, err := ParseSeed("abcd"); err == nil {
		t.Fatal("expected an error for a short seed")
	}
}

func TestCrashFromUniformKnownValues(t *testing.T) {
	cases := []struct {
		h    uint64
		want uint64
	}{
		{0, 100},                // 0.99x raw, clamped to 1.00x
		{span / 2, 198},         // 0.99 / 0.5
		{span - span/4, 396},    // 0.99 / 0.25
		{span - span/100, 9900}, // roughly 0.99 / 0.01
		{span - 1, 99 * span},   // the largest possible value
	}
	for _, c := range cases {
		if got := CrashFromUniform(c.h, 100); got != c.want {
			t.Errorf("h=%d: got %d, want %d", c.h, got, c.want)
		}
	}
}

func TestCrashFromUniformMatchesFloat(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 100_000 {
		h := r.Uint64N(span)
		got := CrashFromUniform(h, 100)
		want := math.Max(100, math.Floor(99/(1-float64(h)/float64(span))))
		if math.Abs(float64(got)-want) > 1 {
			t.Fatalf("h=%d: got %d, float reference %v", h, got, want)
		}
	}
}

func TestCrashPointIsDeterministicAndSalted(t *testing.T) {
	s := Seed{9}
	a := CrashPoint(s, []byte("salt"), 100)
	if b := CrashPoint(s, []byte("salt"), 100); a != b {
		t.Fatal("same inputs gave different crash points")
	}
	differ := false
	for i := range 20 {
		s := Seed{byte(i)}
		if CrashPoint(s, []byte("salt"), 100) != CrashPoint(s, []byte("other"), 100) {
			differ = true
		}
	}
	if !differ {
		t.Fatal("salt has no effect on crash points")
	}
}

func TestCrashDistribution(t *testing.T) {
	const n = 300_000
	targets := []uint64{101, 200, 1000}
	hits := make([]int, len(targets))
	s := Seed{42}
	for range n {
		s = s.Hash()
		c := CrashPoint(s, []byte("dist"), 100)
		for i, x := range targets {
			if c >= x {
				hits[i]++
			}
		}
	}
	for i, x := range targets {
		p := TheoryAtLeast(x, 100)
		got := float64(hits[i]) / n
		tol := 5 * math.Sqrt(p*(1-p)/n) // 5 sigma
		if math.Abs(got-p) > tol {
			t.Errorf("P(crash ≥ %d): got %.5f, want %.5f ± %.5f", x, got, p, tol)
		}
	}
}

// TestSpribeRound reproduces a real round of Spribe's Aviator (round
// 3406464, 2.93x), from the details its provably fair panel shows.
func TestSpribeRound(t *testing.T) {
	clients := []ClientSeed{
		{Player: "2***9", Seed: "f124500528e61b756426"},
		{Player: "p***8", Seed: "3089a4b73ce120eb254e"},
		{Player: "2***0", Seed: "ecbe124d5487ce5ae123"},
	}
	h := CombinedHash("XYVjV01qumv2rDH8dUHfNzSjjsh0DpdvpwCeby7Z", clients)
	if want := "ab8446419f1d15e0e508d3cbc49ab0f53483a16f679a0522d77489d9bcba1eb245032b9ba3e6f8a8"; h[:len(want)] != want {
		t.Fatalf("combined hash %s", h)
	}
	if got := CrashFromHash(h, 300); got != 293 {
		t.Errorf("crash %d, want 293 (2.93x at a 3%% edge)", got)
	}
}

func TestValidClientSeed(t *testing.T) {
	for s, ok := range map[string]bool{
		"f124500528e61b756426": true, "a": true, "AZaz09": true,
		"": false, "has space": false, "a-b": false, "ünï": false,
		"0123456789012345678901234567890123456789012345678901234567890123":  true,
		"01234567890123456789012345678901234567890123456789012345678901234": false,
	} {
		if ValidClientSeed(s) != ok {
			t.Errorf("%q: want %v", s, ok)
		}
	}
}
