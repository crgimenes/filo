package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

// warmHead runs past watchAfter, then calls a function whose body is the
// program, on a line of its own: the body runs as compiled code, and each of
// its nodes keeps its column one line down.
const warmHead = "(do (fold (fn (a x) (+ a x)) 0 (range 100)) ((fn ()\n"

func warmWrap(src string) string { return warmHead + src + "\n)))" }

// compiledCases run in fewer steps than watchAfter, so eval runs them
// alone, and wrapped they run as compiled code.
var compiledCases = []string{
	`(let ((x 1) (y 2)) (if (< x y) (+ x y) (- x y)))`,
	`(let ((x "a")) (+ x 1))`,
	`(let ((x 1)) (- 2 x "b"))`,
	`(let ((x 5) (z 0)) (/ x z))`,
	`(let ((x 5) (z 0)) (% x z))`,
	`(let ((x -7) (z 2)) (+ (% x z) (* 10 (% (- 0 x) (- 0 z))) (* x 0)))`,
	`(let ((s "a") (u "a") (n 1)) (+ (if (= s u) 1 0) (if (= s n) 10 0) (if (!= s n) 100 0) (if (= n s) 1000 0)))`,
	`(let ((s "a") (n 1)) (< s n))`,
	`(let ((n 1)) (< n "a"))`,
	`(let ((b #t)) (if b 1))`,
	`(let ((b #f)) (if b 1))`,
	`(let ((b 1)) (if b 1 2))`,
	`(let ((b 1)) (+ 1 (if b 1 2)))`,
	`(let ((b #t) (s "x")) (+ 1 (if b (+ s 1) 2)))`,
	`(let ((b #f)) (+ 1 (if b 1)))`,
	`(let ((b 1)) (if (or #f b) 1 2))`,
	`(let ((b #f) (c #t)) (+ (if (and b nope) 1 2) (if (or c nope) 10 20) (if (and c b) 100 200) (if (or b c) 1000 2000)))`,
	`(let ((b #t) (c #t)) (if (and b c) (if (or) 1 2) (if (and) 3 4)))`,
	`(let ((b 1)) (and #t b))`,
	`(let ((x 3)) (cond ((= x 1) 10) ((= x 3) 30) (else 0)))`,
	`(let ((x 3)) (+ 1 (cond ((= x 1) 10))))`,
	`(let ((x 3)) (cond (x 1)))`,
	`(let ((x 3)) (+ 1 (cond (x 1))))`,
	`(let ((x 3)) (+ 1 (cond ((= x 1) 10) ((= x 3) "s"))))`,
	`(do (def f (fn (n) (if (< n 2) n (+ (f (- n 1)) (f (- n 2)))))) (f 5))`,
	`(do (def f (fn (n) (f n))) (f 1))`,
	`(do (def f (fn (n) (+ 1 (f n)))) (f 1))`,
	`(do (def f (fn (n) (if (= n 0) "done" (f (- n 1))))) (+ 1 (f 3)))`,
	`(do (def f (fn (a b) a)) (+ 1 (f 1)))`,
	`(do (def f 3) (+ 1 (f 2)))`,
	`(let ((g (fn (x) (* x x)))) (+ (g 3) (g 4)))`,
	`(+ 1 ((fn (x) (+ x 1)) 41))`,
	`(let ((x 1)) (let ((y (+ x 1)) (z (+ y 1))) (+ x (* 10 y) (* 100 z))))`,
	`(length (map (fn (x) (* x 2)) (range 5)))`,
	`(fold (fn (a x) (+ a x)) 0 (list 1 "a"))`,
	`(let ((x 1)) (do (set x (+ x 1)) x))`,
	`(do (def f (fn (n) (return (* n 2)) 99)) (+ 1 (f 4)))`,
	`(do (def f (fn (n) (return "s"))) (+ 1 (f 4)))`,
	`(do (def f (fn () (exit 7))) (+ 1 (f)))`,
	`(let ((x (return 5))) x)`,
	`(do (def f (fn (n) (cond ((= n 0) 0) (else (+ n (f (- n 1))))))) (f 9))`,
	`(do (def f (fn (n) (cond ((= n 0) (return "z")) (else (f (- n 1)))))) (f 3))`,
	`(let ((x 1)) (+ nope x))`,
	`(let ((f (fn (x) x))) (f 1 2))`,
	`(let ((t (tuple 1 2))) (letv (a b) t (+ a b)))`,
	`(do (def k 2) (def f (fn (n) (* n k))) (f 21))`,
	`(do (def mk (fn (n) (fn () n))) (let ((a (mk 1)) (b (mk 2))) (+ (a) (b))))`,
	`(do (def mk (fn (n) (let ((m (* n 10))) (fn () (+ m n))))) (+ 1 ((mk 3))))`,
	`(let ((fs (map (fn (i) (fn () i)) (range 4)))) (fold (fn (a f) (+ a (f))) 0 fs))`,
	`(let ((x 2)) (string (* x 0.5)))`,
	`(let ((x 1)) (if (> x 0) (do (+ x 1) (* x 3))))`,
	`(do (def f (fn (n) (let ((m (- n 1))) (if (< m 0) 0 (+ 1 (f m)))))) (f 5))`,
}

type outcome struct {
	val       string
	err       string
	line, col int
	steps     int
}

func runOutcome(t *testing.T, e *Engine, src string, steps, recursion int) outcome {
	t.Helper()
	p, err := e.Compile(src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	var o outcome
	v, _, err := p.Execute(context.Background(), nil, EvalConfig{StepLimit: steps, RecursionLimit: recursion, Steps: &o.steps})
	o.val = v.String()
	if err != nil {
		o.err = err.Error()
		if pe, ok := errors.AsType[*PositionError](err); ok {
			o.line, o.col = pe.Line, pe.Col
		}
	}
	return o
}

// TestCompiledBodiesRunAsEval checks the compiled code against eval: the
// same values, errors and positions, and the same steps after the warm-up,
// at every step limit.
func TestCompiledBodiesRunAsEval(t *testing.T) {
	e := NewEngine()
	base := runOutcome(t, e, "0", 0, 50)
	head := runOutcome(t, e, warmWrap("0"), 0, 51).steps - base.steps
	if head <= watchAfter {
		t.Fatalf("the warm-up takes %d steps: the body would not run compiled", head)
	}
	for _, src := range compiledCases {
		plain := runOutcome(t, e, src, 0, 50)
		if plain.steps >= watchAfter {
			t.Fatalf("%s: %d steps, eval would not run it alone", src, plain.steps)
		}
		for limit := 1; limit <= plain.steps+1; limit++ {
			want := runOutcome(t, e, src, limit, 50)
			got := runOutcome(t, e, warmWrap(src), limit+head, 51)
			if want.err != "" {
				want.err = "in do: in function call: " + want.err
				if want.line > 0 {
					want.line++
				}
			}
			want.steps += head
			if got != want {
				t.Fatalf("%s at limit %d:\n got  %+v\n want %+v", src, limit, got, want)
			}
		}
	}
}

func TestConcurrentRunsShareCompiledBodies(t *testing.T) {
	e := NewEngine()
	src := warmWrap(`(do (def f (fn (n) (if (< n 2) n (+ (f (- n 1)) (f (- n 2)))))) (f 15))`)
	p, err := e.Compile(src)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			v, _, err := p.Execute(context.Background(), nil, EvalConfig{})
			if err != nil || v.String() != fmt.Sprint(610) {
				t.Errorf("got %v, %v", v, err)
			}
		})
	}
	wg.Wait()
}
