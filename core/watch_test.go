package core

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

// runBoth runs src as a tree and as a unit, with the same engine.
func runBoth(t *testing.T, e *Engine, ctx context.Context, src string, cfg EvalConfig) [2]error {
	t.Helper()
	p, err := e.Compile(src)
	if err != nil {
		t.Fatal(err)
	}
	_, _, treeErr := p.Execute(ctx, nil, cfg)
	data, err := e.Build([]BuildEntry{{Name: "main", Program: p}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.LoadUnit(data)
	if err != nil {
		t.Fatal(err)
	}
	_, _, vmErr := u.Run(ctx, "main", nil, cfg)
	return [2]error{treeErr, vmErr}
}

// longRun warms up past watchAfter first: before it, a run checks as it
// always did, and the time limit can read as the context's deadline.
const longRun = `(do (fold (fn (a x) (+ a x)) 0 (range 300)) (fold (fn (a x) (fold (fn (b y) (+ b y)) a (range 1000))) 0 (range 1000000)))`

func TestTimeoutPastWatchAfter(t *testing.T) {
	cfg := EvalConfig{StepLimit: math.MaxInt32, Timeout: 20 * time.Millisecond}
	start := time.Now()
	for i, err := range runBoth(t, NewEngine(), context.Background(), longRun, cfg) {
		if err == nil || !strings.HasSuffix(err.Error(), "execution timeout") {
			t.Errorf("run %d: got %v, want execution timeout", i, err)
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("two 20 ms limits took %v", time.Since(start))
	}
}

func TestCancelPastWatchAfter(t *testing.T) {
	cfg := EvalConfig{StepLimit: math.MaxInt32, Timeout: time.Minute}
	for i := range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)
		err := runBoth(t, NewEngine(), ctx, longRun, cfg)[i]
		if err == nil || !strings.HasSuffix(err.Error(), "execution cancelled: context canceled") {
			t.Errorf("run %d: got %v, want execution cancelled", i, err)
		}
	}
}

// A host builtin that cancels the run's context stops it at the next step,
// before or after the run watches the halted flag: nothing after it runs.
func TestCancelFromABuiltinStopsTheNextStep(t *testing.T) {
	for _, warmup := range []string{"0", "(fold (fn (a x) (+ a x)) 0 (range 300))"} {
		var cancel context.CancelFunc
		after := 0
		e := NewEngine()
		e.MustRegisterBuiltin("stop", func(context.Context, []Value) (Value, error) {
			cancel()
			return VNum(0), nil
		})
		e.MustRegisterBuiltin("after", func(context.Context, []Value) (Value, error) {
			after++
			return VNum(0), nil
		})
		src := "(do " + warmup + " (stop) (after) (after))"
		for i := range 2 {
			ctx, stop := context.WithCancel(context.Background())
			cancel = stop
			err := runBoth(t, e, ctx, src, EvalConfig{})[i]
			stop()
			if err == nil || !strings.HasSuffix(err.Error(), "execution cancelled: context canceled") {
				t.Errorf("%s, run %d: got %v, want execution cancelled", warmup, i, err)
			}
		}
		if after != 0 {
			t.Errorf("%s: %d steps ran after the cancel", warmup, after)
		}
	}
}

// A host builtin may keep the slice it is given: no later call writes into
// it, whatever the standard builtins around it do with theirs.
func TestHostBuiltinKeepsItsArguments(t *testing.T) {
	var kept [][]Value
	e := NewEngine()
	e.MustRegisterBuiltin("keep", func(_ context.Context, args []Value) (Value, error) {
		kept = append(kept, args)
		return VNum(0), nil
	})
	src := `(fold (fn (a x) (do (keep (+ x 1) (* x 2) (list x)) (+ a (length (map (fn (y) (* y x)) (range 3)))))) 0 (range 40))`
	runBoth(t, e, context.Background(), src, EvalConfig{})
	if len(kept) != 80 {
		t.Fatalf("kept %d calls, want 80", len(kept))
	}
	for i, args := range kept {
		x := float64(i % 40)
		if args[0].Num != x+1 || args[1].Num != 2*x || args[2].List[0].Num != x {
			t.Fatalf("call %d: kept %v, want %v %v (list %v)", i, args, x+1, 2*x, x)
		}
	}
}
