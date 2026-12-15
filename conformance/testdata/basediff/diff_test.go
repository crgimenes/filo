// Package basediff runs every program on the engine under test and on the
// engine of a git revision (module filobase), as a tree and as a unit, and
// demands the same value, error, position, steps and globals, at every step
// limit and recursion limit it sweeps. conformance/basediff.sh builds the
// module this runs in; it is not run by go test ./....
package basediff

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	base "filobase"
	bjson "filobase/filojson"
	bmath "filobase/filomath"
	bprint "filobase/filoprint"
	bstr "filobase/filostrings"

	filo "github.com/crgimenes/filo"
	njson "github.com/crgimenes/filo/filojson"
	nmath "github.com/crgimenes/filo/filomath"
	nprint "github.com/crgimenes/filo/filoprint"
	nstr "github.com/crgimenes/filo/filostrings"
)

type runner func(src string, steps, rec int, vm bool) string

func newRunner() runner {
	e := filo.NewEngine()
	nmath.RegisterBuiltins(e)
	nstr.RegisterBuiltins(e)
	njson.RegisterBuiltins(e)
	nprint.RegisterBuiltins(e)
	nprint.SetOutput(io.Discard)
	cache := map[string]*filo.Program{}
	units := map[string]*filo.Unit{}
	return func(src string, steps, rec int, vm bool) string {
		p, ok := cache[src]
		if !ok {
			var err error
			p, err = e.Compile(src)
			if err != nil {
				return "compile: " + describe(err)
			}
			cache[src] = p
		}
		var n int
		cfg := filo.EvalConfig{StepLimit: steps, RecursionLimit: rec, Steps: &n}
		if !vm {
			v, g, err := p.Execute(context.Background(), nil, cfg)
			return out(v.String(), err, n, gl(g))
		}
		u, ok := units[src]
		if !ok {
			data, err := e.Build([]filo.BuildEntry{{Name: "main", Program: p}})
			if err != nil {
				return "build: " + describe(err)
			}
			u, err = e.LoadUnit(data)
			if err != nil {
				return "load: " + describe(err)
			}
			units[src] = u
		}
		v, g, err := u.Run(context.Background(), "main", nil, cfg)
		return out(v.String(), err, n, gl(g))
	}
}

func baseRunner() runner {
	e := base.NewEngine()
	bmath.RegisterBuiltins(e)
	bstr.RegisterBuiltins(e)
	bjson.RegisterBuiltins(e)
	bprint.RegisterBuiltins(e)
	bprint.SetOutput(io.Discard)
	cache := map[string]*base.Program{}
	units := map[string]*base.Unit{}
	return func(src string, steps, rec int, vm bool) string {
		p, ok := cache[src]
		if !ok {
			var err error
			p, err = e.Compile(src)
			if err != nil {
				return "compile: " + describe(err)
			}
			cache[src] = p
		}
		var n int
		cfg := base.EvalConfig{StepLimit: steps, RecursionLimit: rec, Steps: &n}
		if !vm {
			v, g, err := p.Execute(context.Background(), nil, cfg)
			return out(v.String(), err, n, glb(g))
		}
		u, ok := units[src]
		if !ok {
			data, err := e.Build([]base.BuildEntry{{Name: "main", Program: p}})
			if err != nil {
				return "build: " + describe(err)
			}
			u, err = e.LoadUnit(data)
			if err != nil {
				return "load: " + describe(err)
			}
			units[src] = u
		}
		v, g, err := u.Run(context.Background(), "main", nil, cfg)
		return out(v.String(), err, n, glb(g))
	}
}

func describe(err error) string {
	var pe *filo.PositionError
	if errors.As(err, &pe) {
		return fmt.Sprintf("%v @%d:%d", err, pe.Line, pe.Col)
	}
	var be *base.PositionError
	if errors.As(err, &be) {
		return fmt.Sprintf("%v @%d:%d", err, be.Line, be.Col)
	}
	return err.Error()
}

func out(v string, err error, steps int, g string) string {
	if err != nil {
		return fmt.Sprintf("err=%s steps=%d", describe(err), steps)
	}
	return fmt.Sprintf("val=%s steps=%d globals=%s", v, steps, g)
}

func gl(g map[string]filo.Value) string {
	var s []string
	for k, v := range g {
		s = append(s, k+"="+v.String())
	}
	sort.Strings(s)
	return strings.Join(s, ",")
}

func glb(g map[string]base.Value) string {
	var s []string
	for k, v := range g {
		s = append(s, k+"="+v.String())
	}
	sort.Strings(s)
	return strings.Join(s, ",")
}

func corpusPrograms(t *testing.T) []string {
	var progs []string
	files, _ := filepath.Glob(filepath.Join(os.Getenv("FILO_ROOT"), "testdata/corpus/*.txt"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var cur []string
		in := false
		for line := range strings.SplitSeq(string(data), "\n") {
			switch {
			case strings.HasPrefix(line, "=== "):
				in, cur = true, nil
			case strings.HasPrefix(line, "---"):
				if in && len(cur) > 0 {
					progs = append(progs, strings.Join(cur, "\n"))
				}
				in = false
			case in && (strings.HasPrefix(line, "given ") || strings.HasPrefix(line, "limits ") || strings.HasPrefix(line, "#")):
			case in:
				cur = append(cur, line)
			}
		}
	}
	ex, _ := filepath.Glob(filepath.Join(os.Getenv("FILO_ROOT"), "examples/*.filo"))
	for _, f := range ex {
		data, _ := os.ReadFile(f)
		progs = append(progs, string(data))
	}
	return progs
}

// zn are expressions over Z, a -0, and N, which the two lets in small make
// 0 and NaN: values a fast path that skips the builtin must get as it does.
var zn = []string{
	`(+ Z Z)`,
	`(+ Z 0)`,
	`(+ 0 Z)`,
	`(* Z 1)`,
	`(* 1 Z)`,
	`(- Z 0)`,
	`(- 0 Z)`,
	`(% Z 3)`,
	`(% (- 0 1) 2)`,
	`(% 1 (- 0 2))`,
	`(% 5 Z)`,
	`(/ 1 Z)`,
	`(/ Z Z)`,
	`(< Z 0)`,
	`(= Z 0)`,
	`(!= Z 0)`,
	`(pow Z -1)`,
	`(% (- 0 7.5) 2)`,
	`(% 7.5 (- 0 2))`,
	`(+ N N)`,
	`(- N N)`,
	`(* N 0)`,
	`(< N N)`,
	`(= N N)`,
	`(!= N N)`,
	`(>= N N)`,
	`(% 1e308 3)`,
	`(% (- 0 1e-300) 1e300)`,
	`(+ Z "a")`,
	`(< "a" Z)`,
	`(= Z "a")`,
	`(= "a" ((fn (q) q) "a"))`,
	`(!= #t ((fn (q) q) #t))`,
}

var small = append(dynamic(zn), []string{
	`(do (def fib (fn (n) (if (< n 2) n (+ (fib (- n 1)) (fib (- n 2)))))) (fib 8))`,
	`(fold (fn (a x) (+ a (* x x))) 0 (range 30))`,
	`(length (filter (fn (x) (= (% x 3) 0)) (map (fn (x) (* x 2)) (range 30))))`,
	`(do (def steps (fn (n) (cond ((= n 1) 0) ((= (% n 2) 0) (+ 1 (steps (/ n 2)))) (else (+ 1 (steps (+ (* 3 n) 1))))))) (fold (fn (a x) (+ a (steps x))) 0 (range 1 12)))`,
	`(letv (a b) (fold (fn (acc x) (letv (p q) acc (tuple q (+ p q)))) (tuple 0 1) (range 20)) a)`,
	`(fold (fn (acc x) (let ((y (* x 2)) (z (+ y 1))) (if (and (> z 10) (< z 100000)) (+ acc z) acc))) 0 (range 40))`,
	`(length (map (fn (x) (string x)) (range 20)))`,
	`(+ "x" (error "later"))`,
	`(+ (error "first") "x")`,
	`(+ -0 -0)`, `(* -0 1)`, `(- 0 0)`, `(- -0 0)`, `(% -1 2)`, `(% 1 -2)`, `(% 5 0)`, `(/ 1 0)`, `(/ 0 0)`, `(% -0 3)`,
	`(< 1 "a")`, `(= 1 "a")`, `(= "a" "a")`, `(!= #t #f)`, `(= (list 1) (list 1))`, `(< 1 2 3)`, `(+ 1)`, `(+)`, `(- 5)`, `(/ 4)`,
	`(let ((x 1)) (+ x (set x 5)))`, `(let ((x 1)) (+ (set x 5) x))`,
	`(let ((x (do 5 6))) x)`, `(fold + 0 (range 10))`, `(map - (range 5))`, `(fold (fn (a x) (exit a)) 0 (range 5))`,
	`((fn (x) (return (+ x 1)) 99) 1)`, `(if (< 1 2) (exit 7) 8)`, `(if 1 2 3)`, `(and (< 1 2) 3)`, `(or (> 1 2) "s")`,
	`(cond ((< 1 "a") 1) (else 2))`, `(do (def g 3) (+ g g))`, `(+ undefinedthing 1)`, `(+ 1 (undefinedfn 2))`,
	`(do (def f (fn (x) (* x (f (- x 1))))) (f 5))`,
	`(let ((f (fn (n acc) (if (= n 0) acc (f (- n 1) (+ acc n)))))) 1)`,
	`(do (def s (fn (n) (if (= n 0) 0 (+ n (s (- n 1)))))) (s 50))`,
}...)

// dynamic puts each expression where Z and N are not constants: the
// compiler folds constants, and a folded expression never reaches the
// engine.
func dynamic(exprs []string) []string {
	var out []string
	for _, e := range exprs {
		out = append(out,
			"(let ((Z ((fn (q) q) -0)) (N ((fn (q) (- q q)) ((fn (q) q) 1e308)))) "+e+")",
			"(let ((Z ((fn (q) q) -0)) (N (- ((fn (q) (* q 10)) 1e308) ((fn (q) (* q 10)) 1e308)))) "+e+")")
	}
	return out
}

// warm runs past the steps an engine may run another way before it
// watches the run (watchAfter).
func warm(src string) string { return "(do (fold (fn (a x) (+ a x)) 0 (range 100)) " + src + ")" }

func compare(t *testing.T, progs []string, sweep int) {
	n := len(progs)
	for _, p := range progs[:n] {
		// in a function past the warm-up, the body runs as compiled code
		progs = append(progs, warm(p), warm("((fn () "+p+"))"))
	}
	nr, br := newRunner(), baseRunner()
	fails := 0
	for _, src := range progs {
		if os.Getenv("DIFFTRACE") != "" {
			fmt.Fprintln(os.Stderr, "PROG", src)
		}
		for _, vm := range []bool{false, true} {
			full := 1 << 30
			// recursion stays low: an error past each level wraps the one
			// below, so infinite recursion makes messages of size depth²
			a, b := nr(src, full, 300, vm), br(src, full, 300, vm)
			if a != b {
				fails++
				t.Errorf("full vm=%v\n%s\nnew:  %s\nbase: %s", vm, src, a, b)
				continue
			}
			var steps int
			fmt.Sscanf(a[strings.Index(a, "steps=")+6:], "%d", &steps)
			for l := 1; l <= min(steps+1, sweep); l++ {
				a, b := nr(src, l, 300, vm), br(src, l, 300, vm)
				if a != b {
					fails++
					t.Errorf("steps=%d vm=%v\n%s\nnew:  %s\nbase: %s", l, vm, src, a, b)
					break
				}
			}
			for r := 1; r <= 12; r++ {
				a, b := nr(src, full, r, vm), br(src, full, r, vm)
				if a != b {
					fails++
					t.Errorf("rec=%d vm=%v\n%s\nnew:  %s\nbase: %s", r, vm, src, a, b)
					break
				}
			}
			if fails > 20 {
				t.Fatal("too many")
			}
		}
	}
}

func TestCorpus(t *testing.T) {
	progs := corpusPrograms(t)
	t.Logf("%d programs", len(progs))
	compare(t, progs, 3000)
}

func TestSmall(t *testing.T) { compare(t, small, 3000) }

// gen makes a random expression over names in scope.
type gen struct {
	r     *rand.Rand
	names []string
}

func (g *gen) atom() string {
	switch g.r.IntN(9) {
	case 0, 1, 2:
		n := []string{"0", "1", "2", "-1", "-0", "0.5", "3", "1e308", "7", "-1e308", "4.9e-324", "9007199254740993"}[g.r.IntN(12)]
		if g.r.IntN(2) == 0 {
			return "((fn (q) q) " + n + ")" // not folded: the fast path sees it
		}
		return n
	case 3:
		return []string{`"a"`, `"b"`, `""`}[g.r.IntN(3)]
	case 4:
		return []string{"#t", "#f"}[g.r.IntN(2)]
	case 5:
		return "(list 1 2)"
	default:
		if len(g.names) > 0 {
			return g.names[g.r.IntN(len(g.names))]
		}
		return "1"
	}
}

func (g *gen) expr(d int) string {
	if d <= 0 {
		return g.atom()
	}
	ops := []string{"+", "-", "*", "/", "%", "<", "<=", ">", ">=", "=", "!=", "not", "list", "length", "head", "string", "pow"}
	switch g.r.IntN(16) {
	case 0, 1, 2, 3, 4:
		op := ops[g.r.IntN(len(ops))]
		n := 2
		if g.r.IntN(4) == 0 {
			n = g.r.IntN(4)
		}
		parts := []string{op}
		for range n {
			parts = append(parts, g.expr(d-1))
		}
		return "(" + strings.Join(parts, " ") + ")"
	case 5:
		return fmt.Sprintf("(if %s %s %s)", g.expr(d-1), g.expr(d-1), g.expr(d-1))
	case 6:
		return fmt.Sprintf("(and %s %s)", g.expr(d-1), g.expr(d-1))
	case 7:
		return fmt.Sprintf("(or %s %s)", g.expr(d-1), g.expr(d-1))
	case 8:
		v := fmt.Sprintf("v%d", g.r.IntN(3))
		val := g.expr(d - 1)
		g.names = append(g.names, v)
		body := g.expr(d - 1)
		g.names = g.names[:len(g.names)-1]
		return fmt.Sprintf("(let ((%s %s)) %s)", v, val, body)
	case 9:
		p := fmt.Sprintf("p%d", g.r.IntN(3))
		g.names = append(g.names, p)
		body := g.expr(d - 1)
		g.names = g.names[:len(g.names)-1]
		return fmt.Sprintf("((fn (%s) %s) %s)", p, body, g.expr(d-1))
	case 10:
		return fmt.Sprintf("(cond (%s %s) (else %s))", g.expr(d-1), g.expr(d-1), g.expr(d-1))
	case 11:
		if len(g.names) > 0 {
			return fmt.Sprintf("(set %s %s)", g.names[g.r.IntN(len(g.names))], g.expr(d-1))
		}
		return fmt.Sprintf("(do %s %s)", g.expr(d-1), g.expr(d-1))
	case 12:
		return fmt.Sprintf("(fold (fn (a x) %s) %s (range %d))", g.withNames([]string{"a", "x"}, d-1), g.expr(d-1), g.r.IntN(4))
	case 13:
		return fmt.Sprintf("(map (fn (x) %s) (range %d))", g.withNames([]string{"x"}, d-1), g.r.IntN(4))
	case 14:
		return []string{"(exit 3)", "(return 4)", `(error "e")`, "(tuple 1 2)"}[g.r.IntN(4)]
	default:
		return fmt.Sprintf("(do (def gg %s) (+ gg 1))", g.expr(d-1))
	}
}

func (g *gen) withNames(ns []string, d int) string {
	g.names = append(g.names, ns...)
	s := g.expr(d)
	g.names = g.names[:len(g.names)-len(ns)]
	return s
}

func TestRandom(t *testing.T) {
	g := &gen{r: rand.New(rand.NewPCG(1, 2))}
	var progs []string
	for range 4000 {
		progs = append(progs, g.expr(1+g.r.IntN(5)))
	}
	compare(t, progs, 400)
}
