package basediff

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/rand/v2"
	"testing"

	base "filobase"
	filo "github.com/crgimenes/filo"
)

func fnv(h uint32, p []byte) uint32 {
	for _, c := range p {
		h ^= uint32(c)
		h *= 16777619
	}
	return h
}

// reseal writes the checksum the loader checks (bcChecksum).
func reseal(d []byte) {
	h := fnv(2166136261, d[:8])
	h = fnv(h, []byte{0, 0, 0, 0})
	binary.LittleEndian.PutUint32(d[8:], fnv(h, d[12:]))
}

// codeRange is where the code section of a unit is (section kind 5).
func codeRange(d []byte) (int, int) {
	nsec := int(binary.LittleEndian.Uint16(d[16:]))
	for i := range nsec {
		e := d[20+i*12:]
		if binary.LittleEndian.Uint16(e) == 5 {
			return int(binary.LittleEndian.Uint32(e[4:])), int(binary.LittleEndian.Uint32(e[8:]))
		}
	}
	return 20, len(d) - 20
}

func runUnits(ne *filo.Engine, be *base.Engine, d []byte, steps int) (string, string) {
	nu, nerr := ne.LoadUnit(d)
	bu, berr := be.LoadUnit(d)
	if nerr != nil || berr != nil {
		return "load " + errs(nerr), "load " + errs(berr)
	}
	var nn, bn int
	nv, ng, nr := nu.Run(context.Background(), "main", nil, filo.EvalConfig{StepLimit: steps, RecursionLimit: 40, Steps: &nn})
	bv, bg, br := bu.Run(context.Background(), "main", nil, base.EvalConfig{StepLimit: steps, RecursionLimit: 40, Steps: &bn})
	return out(nv.String(), nr, nn, gl(ng)), out(bv.String(), br, bn, glb(bg))
}

func errs(err error) string {
	if err == nil {
		return "<nil>"
	}
	return describe(err)
}

// TestMutatedUnits corrupts the code of units at random, with a checksum
// that still holds, so the loader takes them: both engines must refuse or
// run them alike.
func TestMutatedUnits(t *testing.T) {
	progs := append(corpusPrograms(t), small...)
	g := &gen{r: rand.New(rand.NewPCG(3, 4))}
	for range 1500 {
		progs = append(progs, g.expr(1+g.r.IntN(5)))
	}
	ne, be := filo.NewEngine(), base.NewEngine()
	r := rand.New(rand.NewPCG(5, 6))
	units, runs, fails := 0, 0, 0
	for _, src := range progs {
		src = warm("((fn () " + src + "))")
		np, err1 := ne.Compile(src)
		bp, err2 := be.Compile(src)
		if err1 != nil || err2 != nil {
			continue
		}
		nd, err1 := ne.Build([]filo.BuildEntry{{Name: "main", Program: np}})
		bd, err2 := be.Build([]base.BuildEntry{{Name: "main", Program: bp}})
		if err1 != nil || err2 != nil {
			continue
		}
		if !bytes.Equal(nd, bd) {
			t.Errorf("build differs: %s", src)
			continue
		}
		units++
		off, n := codeRange(nd)
		for range 60 {
			d := append([]byte(nil), nd...)
			for range 1 + r.IntN(3) {
				i := 20 + r.IntN(len(d)-20)
				if n > 16 && r.IntN(5) != 0 {
					i = off + 12 + r.IntN(n-12) // past the warm-up's start
				}
				switch r.IntN(3) {
				case 0:
					d[i] = byte(r.IntN(256))
				case 1:
					d[i] ^= 1 << r.IntN(8)
				default:
					d[i] = byte(r.IntN(17)<<3 | r.IntN(8)) // a plausible instruction
				}
			}
			reseal(d)
			for _, steps := range []int{0, 300 + r.IntN(400)} {
				runs++
				a, b := runUnits(ne, be, d, steps)
				if a != b {
					fails++
					t.Errorf("mutated unit of %s (steps %d)\nnew:  %s\nbase: %s", src, steps, a, b)
					if fails > 10 {
						t.Fatal("too many")
					}
				}
			}
		}
	}
	t.Logf("%d units, %d runs", units, runs)
}
