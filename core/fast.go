package core

import (
	"fmt"
	"math"
)

// fastOp says how a call of a standard builtin may run without the generic
// call: a new slice for its arguments on every call was most of what a run
// cost, in the collector. The standard names cannot be registered again
// (RegisterBuiltin refuses a name it has), so in an engine's program the name
// is the builtin.
type fastOp uint8

const (
	fastNone fastOp = iota
	// fastBorrow: the builtin keeps nothing of its arguments slice, so they
	// can live on the evaluator's stack. list keeps it, and a host builtin
	// may, so neither is here.
	fastBorrow
	// two numbers, computed here, as the builtin computes them; anything
	// else goes to the builtin, for its value or its error
	fastAdd
	fastSub
	fastMul
	fastDiv
	fastMod
	fastLT
	fastLE
	fastGT
	fastGE
	fastEq
	fastNe
)

var fastOps = map[string]fastOp{
	"+": fastAdd, "-": fastSub, "*": fastMul, "/": fastDiv, "%": fastMod,
	"<": fastLT, "<=": fastLE, ">": fastGT, ">=": fastGE, "=": fastEq, "!=": fastNe,
	"pow": fastBorrow, "not": fastBorrow, "string": fastBorrow, "number": fastBorrow,
	"type-of": fastBorrow, "is-empty": fastBorrow, "is-nil": fastBorrow,
	"list-append": fastBorrow, "list-concat": fastBorrow, "length": fastBorrow,
	"head": fastBorrow, "tail": fastBorrow, "nth": fastBorrow, "map": fastBorrow,
	"fold": fastBorrow, "filter": fastBorrow, "reverse": fastBorrow,
	"range": fastBorrow, "error": fastBorrow,
}

// callFast is callBuiltin for an instruction with a fast op: the same steps,
// values and errors.
func (ev *evaluator) callFast(in *Instr) (Value, error) {
	switch {
	case in.fast == fastBorrow || len(in.Args) != 2:
		return ev.callBorrowed(in)
	case in.fast <= fastMod:
		x, err := ev.numBody(in)
		return VNum(x), err
	}
	b, err := ev.cmpBody(in)
	return VBool(b), err
}

// isArith says in is a call of +, -, *, / or % with two arguments: it gives
// a number or fails, so it can be evaluated without a Value (num).
func isArith(in *Instr) bool {
	return in.Op == OpCallB && in.fast >= fastAdd && in.fast <= fastMod && len(in.Args) == 2
}

// isCompare says in is a call of <, <=, >, >=, = or != with two arguments:
// it gives a bool or fails (cmp).
func isCompare(in *Instr) bool {
	return in.Op == OpCallB && in.fast >= fastLT && len(in.Args) == 2
}

// enter is eval's start for in: the step, or the failure that stops it,
// recorded as eval records it.
func (ev *evaluator) enter(in *Instr) error {
	err := ev.tick()
	if err == nil {
		ev.steps++
		if ev.cfg.StepLimit > 0 && ev.steps > ev.cfg.StepLimit {
			err = fmt.Errorf("step limit exceeded")
		}
	}
	if err != nil {
		return ev.fail(in, err)
	}
	return nil
}

// fail is at for a failure with no value.
func (ev *evaluator) fail(in *Instr, err error) error {
	if ev.failedAt == 0 {
		ev.failedAt = failurePos(in, err)
	}
	return err
}

// num is eval of an arithmetic call (isArith): its number, or its error.
func (ev *evaluator) num(in *Instr) (float64, error) {
	err := ev.enter(in)
	if err != nil {
		return 0, err
	}
	x, err := ev.numBody(in)
	if err != nil {
		return 0, ev.fail(in, err)
	}
	return x, nil
}

// cmp is eval of a comparison (isCompare): its bool, or its error.
func (ev *evaluator) cmp(in *Instr) (bool, error) {
	err := ev.enter(in)
	if err != nil {
		return false, err
	}
	b, err := ev.cmpBody(in)
	if err != nil {
		return false, ev.fail(in, err)
	}
	return b, nil
}

// test is the bool an if, cond, and or or tests: in's value, which must be
// one.
func (ev *evaluator) test(in *Instr) (bool, error) {
	if isCompare(in) {
		return ev.cmp(in)
	}
	v, err := ev.eval(in)
	if err != nil {
		return false, err
	}
	return v.AsBool()
}

// numBody runs an arithmetic call whose step was taken.
func (ev *evaluator) numBody(in *Instr) (float64, error) {
	var a, b Value
	x, y, nums, err := ev.args2(in, &a, &b)
	if err != nil {
		return 0, err
	}
	if nums {
		r, ok := arith(in.fast, x, y)
		if ok {
			return r, nil
		}
	}
	v, err := ev.slowBinary(in, a, b)
	return v.Num, err // + - * / % give a number when they succeed
}

// cmpBody runs a comparison whose step was taken.
func (ev *evaluator) cmpBody(in *Instr) (bool, error) {
	var a, b Value
	x, y, nums, err := ev.args2(in, &a, &b)
	if err != nil {
		return false, err
	}
	if nums {
		return compare(in.fast, x, y), nil
	}
	v, ok := equalAtoms(in.fast, a, b)
	if ok {
		return v.Bool, nil
	}
	v, err = ev.slowBinary(in, a, b)
	return v.Bool, err // comparisons give a bool when they succeed
}

// args2 evaluates the two arguments of in, in order: their numbers when
// both are, and otherwise both as values in a and b.
func (ev *evaluator) args2(in *Instr, a, b *Value) (x, y float64, nums bool, err error) {
	x, xNum, err := ev.numArg(in.Args[0], a)
	if err != nil {
		return 0, 0, false, argErr(in.Name, 0, err)
	}
	y, yNum, err := ev.numArg(in.Args[1], b)
	if err != nil {
		return 0, 0, false, argErr(in.Name, 1, err)
	}
	if xNum && yNum {
		return x, y, true, nil
	}
	if xNum {
		*a = VNum(x)
	}
	if yNum {
		*b = VNum(y)
	}
	return 0, 0, false, nil
}

// numArg evaluates arg: its number, or, when it is no number, false with
// its value in other.
func (ev *evaluator) numArg(arg *Instr, other *Value) (float64, bool, error) {
	x, ok := ev.leafNum(arg)
	if ok {
		return x, true, nil
	}
	if isArith(arg) {
		x, err := ev.num(arg)
		return x, err == nil, err
	}
	v, err := ev.eval(arg)
	if err != nil {
		return 0, false, err
	}
	if v.Kind == KNumber {
		return v.Num, true, nil
	}
	*other = v
	return 0, false, nil
}

// slowBinary calls the builtin itself, for what the fast path does not
// compute: its value, or its error.
func (ev *evaluator) slowBinary(in *Instr, a, b Value) (Value, error) {
	v, err := in.Fn(ev.ctx, ev, []Value{a, b})
	if err != nil {
		return Value{}, wrapf(err, "in builtin %q", in.Name)
	}
	return v, nil
}

// leafRef is where in's value is when in is a constant, a builtin's name, a
// local or a defined global, and its step can be taken without failing; nil
// for anything else, left to eval. It takes no step: the caller takes it
// (ev.steps++) and copies the value at once, before anything else runs.
func (ev *evaluator) leafRef(in *Instr) *Value {
	if int64(ev.steps) >= ev.stepEnd.Load() {
		return nil
	}
	switch in.Op {
	case OpConst, OpBuiltin:
		return &in.Val
	case OpLocal:
		f := ev.frame
		for range in.A {
			f = f.parent
		}
		return &f.slots[in.B]
	case OpGlobal:
		g := ev.global
		if in.A < 0 || in.A >= len(g.values) || !g.defined[in.A] {
			return nil
		}
		return &g.values[in.A]
	}
	return nil
}

// leafNum is leafRef for a number: the step is taken only when it is one.
func (ev *evaluator) leafNum(in *Instr) (float64, bool) {
	v := ev.leafRef(in)
	if v == nil || v.Kind != KNumber {
		return 0, false
	}
	ev.steps++
	return v.Num, true
}

// numBinary is op on two numbers, as the builtin computes it, unless the
// builtin fails on them (a division by zero).
func numBinary(op fastOp, x, y float64) (Value, bool) {
	if op >= fastLT {
		return VBool(compare(op, x, y)), true
	}
	r, ok := arith(op, x, y)
	return VNum(r), ok
}

// arith is +, -, *, / or % on two numbers, as the builtin computes it,
// unless the builtin fails on them (a division by zero).
func arith(op fastOp, x, y float64) (float64, bool) {
	switch op {
	case fastAdd:
		var sum float64 // as + sums: 0 + -0 is 0
		sum += x
		sum += y
		return sum, true
	case fastSub:
		return x - y, true
	case fastMul:
		r := 1.0
		r *= x
		r *= y
		return r, true
	case fastDiv:
		if y == 0 {
			return 0, false
		}
		return x / y, true
	case fastMod:
		if y == 0 {
			return 0, false
		}
		return flooredMod(x, y), true
	}
	return 0, false
}

func compare(op fastOp, x, y float64) bool {
	switch op {
	case fastLT:
		return x < y
	case fastLE:
		return x <= y
	case fastGT:
		return x > y
	case fastGE:
		return x >= y
	case fastEq:
		return x == y
	}
	return x != y
}

func equalAtoms(op fastOp, a, b Value) (Value, bool) {
	if (op != fastEq && op != fastNe) || a.Kind != b.Kind {
		return Value{}, false
	}
	var eq bool
	switch a.Kind {
	case KBool:
		eq = a.Bool == b.Bool
	case KString:
		eq = a.Str == b.Str
	default:
		return Value{}, false
	}
	return VBool(eq == (op == fastEq)), true
}

// flooredMod is %: the result takes the divisor's sign, so (% -1 2) is 1.
// Go's math.Mod truncates instead (sign of the dividend); adjust when the
// signs disagree.
func flooredMod(a, b float64) float64 {
	var r float64
	if b != 0 && math.Abs(a) < 1<<53 && math.Abs(b) < 1<<53 && a == math.Trunc(a) && b == math.Trunc(b) {
		// math.Mod is a loop; on these integers % is exact and keeps x's sign, -0 included
		r = math.Copysign(float64(int64(a)%int64(b)), a)
	} else {
		r = math.Mod(a, b)
	}
	if r != 0 && (r < 0) != (b < 0) {
		r += b
	}
	return r
}

// callBorrowed evaluates the arguments onto the evaluator's stack and gives
// the builtin that part of it, which it does not keep. A builtin that calls
// back (map) stacks its callee's arguments above these; if that grows the
// stack, these stay where they were, unchanged.
func (ev *evaluator) callBorrowed(in *Instr) (Value, error) {
	n := len(in.Args)
	base := len(ev.args)
	for i, a := range in.Args {
		if p := ev.leafRef(a); p != nil {
			ev.steps++
			ev.args = append(ev.args, *p)
			continue
		}
		v, err := ev.eval(a)
		if err != nil {
			ev.dropArgs(base)
			return Value{}, argErr(in.Name, i, err)
		}
		ev.args = append(ev.args, v)
	}
	var args []Value // nil for none, as evalArgs gives
	if n > 0 {
		args = ev.args[base : base+n : base+n]
	}
	v, err := in.Fn(ev.ctx, ev, args)
	ev.dropArgs(base)
	if err != nil {
		return Value{}, wrapf(err, "in builtin %q", in.Name)
	}
	return v, nil
}

// dropArgs takes the stack back to base, clearing what it leaves so a
// finished call keeps nothing alive.
func (ev *evaluator) dropArgs(base int) {
	clear(ev.args[base:])
	ev.args = ev.args[:base]
}

// argErr is how callBuiltin reports an argument that failed.
func argErr(name string, i int, err error) error {
	return wrapf(wrapf(err, "argument %d", i), "while evaluating arguments for %q", name)
}
