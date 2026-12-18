package engine

import (
	"math"
	"time"

	"crashgame/internal/fair"
)

// Curve is the multiplier growth curve m(t) = e^(K·t), t in milliseconds.
// K = 0.00006 reaches 2x at ~11.5s, 10x at ~38s and 100x at ~77s.
//
// Clients get K and the round's start time and animate the curve themselves;
// only the server's clock decides cash-outs.
type Curve struct {
	K float64 // growth rate per millisecond
}

// At is the displayed multiplier, in hundredths rounded down, after elapsed.
func (c Curve) At(elapsed time.Duration) uint64 {
	if elapsed <= 0 {
		return fair.One
	}
	m := math.Floor(100 * math.Exp(c.K*float64(elapsed)/float64(time.Millisecond)))
	switch {
	case m < 100:
		return fair.One
	case m >= 1e18 || math.IsNaN(m):
		return 1e18
	}
	return uint64(m)
}

// TimeTo is how long after the start the curve reaches x100. It rounds down,
// so At(d) ≤ x100 for every d < TimeTo(x100).
func (c Curve) TimeTo(x100 uint64) time.Duration {
	if x100 <= fair.One {
		return 0
	}
	ms := math.Log(float64(x100)/100) / c.K
	return time.Duration(ms * float64(time.Millisecond))
}
