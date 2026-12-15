package core

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestFlooredModMatchesMathMod(t *testing.T) {
	ref := func(a, b float64) float64 {
		r := math.Mod(a, b)
		if r != 0 && (r < 0) != (b < 0) {
			r += b
		}
		return r
	}
	fixed := []float64{0, math.Copysign(0, -1), 1, -1, 2, -2, 3, -3, 7, -7, 1 << 52, -(1 << 52), 1<<53 - 1, -(1<<53 - 1), 1 << 53, 0.5, -2.5, math.Inf(1), math.Inf(-1), math.NaN(), 4.9e-324, 1e308}
	r := rand.New(rand.NewPCG(1, 2))
	pick := func() float64 {
		switch r.IntN(4) {
		case 0:
			return fixed[r.IntN(len(fixed))]
		case 1:
			return float64(r.Int64N(1<<54) - 1<<53)
		case 2:
			return float64(r.Int64N(2001) - 1000)
		}
		return r.NormFloat64() * 1e6
	}
	for range 200000 {
		a, b := pick(), pick()
		if b == 0 {
			continue
		}
		x, y := flooredMod(a, b), ref(a, b)
		if math.Float64bits(x) != math.Float64bits(y) && !(math.IsNaN(x) && math.IsNaN(y)) {
			t.Fatalf("flooredMod(%v, %v) = %v, want %v", a, b, x, y)
		}
	}
}
