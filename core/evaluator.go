package core

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"
)

type evaluator struct {
	ctx       context.Context
	cfg       EvalConfig
	builtins  map[string]builtinFunc
	steps     int
	recursion int
	global    *GlobalEnv
	frame     *Frame // current local scope; nil at top level
	startedAt time.Time
	// escapes counts the closures made: a frame that saw none made while it
	// was in use cannot be held by anything, and goes back to spare.
	escapes uint64
	spare   *frameSpares // made on the first frame given back
	// failedAt is the pos of the innermost instruction that failed, the
	// first one recorded; 0 while nothing failed or where it is not known.
	failedAt int32
	bc       *bcRun // made on the first call into a unit
	// args holds the arguments of the standard builtins being called, which
	// keep none of them (callBorrowed)
	args []Value
	// halted, when watched, is set once the run's own context ends: the run
	// made that context with its time limit, so the flag is the whole check
	// (tick); a clock read and a channel poll on every step were the
	// dearest part of one
	halted atomic.Bool
	// stepEnd is the step count below which a step needs no other look:
	// 0 until the run watches, then the limit, or the most there are, and
	// below any count once halted
	stepEnd atomic.Int64
	watched bool
	watchAt int             // the step tick starts watching at; 0: never
	unwatch func() bool     // stops the watch, once there is one
	parent  context.Context // the context the run was given
	spill   Value           // a numCode's value that is no number (tcomp.go)
}

func newEvaluator(ctx context.Context, cfg EvalConfig, global *GlobalEnv, builtins map[string]builtinFunc) *evaluator {
	return &evaluator{ctx: ctx, cfg: cfg, builtins: builtins, global: global, startedAt: time.Now()}
}

// at passes a result of in on, and when it failed and nothing inside failed
// first, records in as where the error happened: the ones around it only add
// their "in ..." on the way out. A signal is not a failure. Small enough to
// be inlined: eval's returns go through it without another call.
func (ev *evaluator) at(in *Instr, v Value, err error) (Value, error) {
	if err != nil && ev.failedAt == 0 {
		ev.failedAt = failurePos(in, err)
	}
	return v, err
}

func failurePos(in *Instr, err error) int32 {
	if isSignal(err) {
		return 0
	}
	return in.pos
}

// eval runs one instruction. Every instruction costs one step, counted before
// it does anything, which keeps the count equal to the number of parse-tree
// nodes visited — the accounting docs/ir.md promises across runtimes.
func (ev *evaluator) eval(in *Instr) (Value, error) {
	err := ev.tick()
	if err != nil {
		return ev.at(in, Value{}, err)
	}
	ev.steps++
	if ev.cfg.StepLimit > 0 && ev.steps > ev.cfg.StepLimit {
		return ev.at(in, Value{}, fmt.Errorf("step limit exceeded"))
	}

	switch in.Op {
	case OpConst:
		return in.Val, nil
	case OpLocal:
		cur := ev.frame
		for i := 0; i < in.A; i++ {
			cur = cur.parent
		}
		return cur.slots[in.B], nil
	case OpGlobal:
		v, ok := ev.global.GetByID(in.A)
		if !ok {
			return ev.at(in, Value{}, fmt.Errorf("undefined global: %s", in.Name))
		}
		return v, nil
	case OpDynamic:
		v, ok := ev.global.Get(in.Name)
		if !ok {
			return ev.at(in, Value{}, fmt.Errorf("undefined symbol: %s", in.Name))
		}
		return v, nil
	case OpBuiltin:
		return in.Val, nil // the builtin as a function value
	case OpEmpty:
		return ev.at(in, Value{}, fmt.Errorf("empty list expression"))
	case OpInvalid:
		return ev.at(in, Value{}, fmt.Errorf("in %s: %s", in.Name, in.Msg))
	case OpIf:
		v, err := ev.evalIf(in.Args)
		return ev.at(in, v, wrapIn("if", err))
	case OpCond:
		v, err := ev.evalCond(in.Clauses)
		return ev.at(in, v, wrapIn("cond", err))
	case OpDo:
		v, err := ev.evalDo(in.Args)
		return ev.at(in, v, wrapIn("do", err))
	case OpAnd:
		v, err := ev.evalAnd(in.Args)
		return ev.at(in, v, wrapIn("and", err))
	case OpOr:
		v, err := ev.evalOr(in.Args)
		return ev.at(in, v, wrapIn("or", err))
	case OpLet:
		v, err := ev.evalLet(in)
		return ev.at(in, v, wrapIn("let", err))
	case OpLetv:
		v, err := ev.evalLetv(in)
		return ev.at(in, v, wrapIn("letv", err))
	case OpSet:
		v, err := ev.evalSet(in.Args)
		return ev.at(in, v, wrapIn("set", err))
	case OpFn:
		v, err := ev.evalFn(in)
		return ev.at(in, v, wrapIn("fn", err))
	case OpDef:
		v, err := ev.evalDef(in)
		return ev.at(in, v, wrapIn("def", err))
	case OpTuple:
		vals, err := ev.evalArgs(in.Args)
		if err != nil {
			return ev.at(in, Value{}, wrapIn(in.Name, err))
		}
		return VTuple(vals), nil
	case OpExit:
		v, err := ev.evalSignal(in.Args, "exit")
		return ev.at(in, v, err)
	case OpReturn:
		v, err := ev.evalSignal(in.Args, "return")
		return ev.at(in, v, err)
	case OpCallB:
		if in.fast != fastNone {
			v, err := ev.callFast(in)
			return ev.at(in, v, err)
		}
		v, err := ev.callBuiltin(in.Name, in.Fn, in.Args)
		return ev.at(in, v, err)
	case OpCall:
		v, err := ev.evalCall(in.Args)
		return ev.at(in, v, err)
	default:
		return ev.at(in, Value{}, fmt.Errorf("unknown instruction: %d", in.Op))
	}
}

func isSignal(err error) bool {
	switch err.(type) {
	case *exitSignal, *returnSignal:
		return true
	}
	return false
}

// wrapf adds context to an error. A signal is not an error: exit must end the
// run from wherever it is raised, so it passes through every layer untouched.
func wrapf(err error, format string, args ...any) error {
	if err == nil || isSignal(err) {
		return err
	}
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), err)
}

func wrapIn(ctx string, err error) error {
	if err == nil {
		return nil // inlined: every node that succeeds passes here
	}
	return wrapf(err, "in %s", ctx)
}

func (ev *evaluator) callBuiltin(name string, fn builtinFunc, argInstrs []*Instr) (Value, error) {
	args, err := ev.evalArgs(argInstrs)
	if err != nil {
		return Value{}, wrapf(err, "while evaluating arguments for %q", name)
	}
	v, callErr := fn(ev.ctx, ev, args)
	ev.hostReturned()
	if callErr != nil {
		return Value{}, wrapf(callErr, "in builtin %q", name)
	}
	return v, nil
}

// evalCall runs a closure call: args[0] is the head, the rest its arguments. A
// by-name head that names a builtin takes the builtin path instead, which is
// how lowering without a builtin table keeps working.
func (ev *evaluator) evalCall(args []*Instr) (Value, error) {
	head := args[0]
	if head.Op == OpDynamic {
		builtin, ok := ev.builtins[head.Name]
		if ok {
			return ev.callBuiltin(head.Name, builtin, args[1:])
		}
	}
	var fn *Func
	if p := ev.leafRef(head); p != nil && p.Kind == KFunc {
		ev.steps++ // the head's step, as eval takes it
		fn = p.Fn
	} else {
		fnVal, err := ev.eval(head)
		if err != nil {
			return Value{}, wrapIn("call", err)
		}
		if fnVal.Kind != KFunc {
			return Value{}, fmt.Errorf("attempt to call non-function (got %s)", fnVal.describe())
		}
		fn = fnVal.Fn
	}
	v, callErr := ev.callFuncInstrs(fn, args[1:])
	return v, wrapIn("function call", callErr)
}

// evalArgs evaluates instructions into values, naming the failing argument.
func (ev *evaluator) evalArgs(instrs []*Instr) ([]Value, error) {
	n := len(instrs)
	if n == 0 {
		return nil, nil
	}
	result := make([]Value, n)
	for i, in := range instrs {
		val, err := ev.eval(in)
		if err != nil {
			return nil, wrapf(err, "argument %d", i)
		}
		result[i] = val
	}
	return result, nil
}

// callFuncInstrs calls fn with unevaluated arguments, evaluating them straight
// into the new frame's slots.
func (ev *evaluator) callFuncInstrs(fn *Func, argInstrs []*Instr) (Value, error) {
	if fn.bc != nil {
		args, err := ev.evalArgs(argInstrs)
		if err != nil {
			return Value{}, wrapIn("call arguments", err)
		}
		return ev.callFunc(ev.ctx, fn, args)
	}
	if fn.builtin == nil && len(fn.Params) != len(argInstrs) {
		return Value{}, fmt.Errorf("function expects %d arguments, got %d", len(fn.Params), len(argInstrs))
	}
	ev.recursion++
	if ev.cfg.RecursionLimit > 0 && ev.recursion > ev.cfg.RecursionLimit {
		ev.recursion--
		return Value{}, fmt.Errorf("recursion limit exceeded")
	}
	if fn.builtin != nil {
		args := make([]Value, len(argInstrs)) // the builtin may keep them: list does
		for i, in := range argInstrs {
			val, err := ev.eval(in)
			if err != nil {
				ev.recursion--
				return Value{}, wrapf(err, "in call arguments: argument %d", i)
			}
			args[i] = val
		}
		return ev.callBuiltinValue(fn, args)
	}
	frame := ev.takeFrame(len(fn.Params), fn.Frame)
	for i, in := range argInstrs {
		if p := ev.leafRef(in); p != nil {
			ev.steps++
			frame.slots[i] = *p
			continue
		}
		if isArith(in) {
			x, err := ev.num(in)
			if err != nil {
				ev.recursion--
				ev.dropFrame(frame, ev.escapes)
				return Value{}, wrapf(err, "in call arguments: argument %d", i)
			}
			frame.slots[i] = VNum(x)
			continue
		}
		val, err := ev.eval(in)
		if err != nil {
			ev.recursion--
			ev.dropFrame(frame, ev.escapes) // never active: nothing saw it
			return Value{}, wrapf(err, "in call arguments: argument %d", i)
		}
		frame.slots[i] = val
	}
	return ev.runFunc(fn, frame)
}

// callFunc calls fn with already evaluated arguments; builtins such as map and
// fold use it to run the closures they receive. The arguments are copied into
// the function's own frame, so the caller may reuse args for its next call.
func (ev *evaluator) callFunc(ctx context.Context, fn *Func, args []Value) (Value, error) {
	_ = ctx // the evaluator's own context governs cancellation
	want := len(fn.Params)
	if fn.bc != nil {
		want = fn.bc.nparams
	}
	if fn.builtin == nil && len(args) != want {
		return Value{}, fmt.Errorf("function expects %d arguments, got %d", want, len(args))
	}
	ev.recursion++
	if ev.cfg.RecursionLimit > 0 && ev.recursion > ev.cfg.RecursionLimit {
		ev.recursion--
		return Value{}, fmt.Errorf("recursion limit exceeded")
	}
	if fn.builtin != nil {
		// a copy: the caller may reuse args, and the builtin may keep them
		return ev.callBuiltinValue(fn, append([]Value(nil), args...))
	}
	if fn.bc != nil {
		return ev.callBC(fn, args)
	}
	frame := ev.takeFrame(len(args), fn.Frame)
	copy(frame.slots, args)
	return ev.runFunc(fn, frame)
}

// callBuiltinValue calls a builtin reached as a value, as a call by its name
// would; the recursion counter was incremented by the caller and is
// released here, as runFunc releases it.
func (ev *evaluator) callBuiltinValue(fn *Func, args []Value) (Value, error) {
	v, err := fn.builtin(ev.ctx, ev, args)
	ev.hostReturned()
	ev.recursion--
	if err != nil {
		return Value{}, wrapf(err, "in builtin %q", fn.name)
	}
	return v, nil
}

// runFunc runs a function body in frame, whose parent is the frame the closure
// captured. The recursion counter was already incremented by the caller and
// is released here. A return signal becomes the function's value.
func (ev *evaluator) runFunc(fn *Func, frame *Frame) (Value, error) {
	escapes := ev.escapes // after the arguments: a closure made there holds the caller's frame
	oldFrame := ev.frame
	ev.frame = frame

	var result Value
	var err error
	if ev.watched && fn.src != nil {
		result, err = fn.src.body().run(ev)
	} else if len(fn.Body) == 1 {
		result, err = ev.eval(fn.Body[0])
	} else {
		result, err = ev.evalBody(fn.Body)
	}

	ev.frame = oldFrame
	ev.recursion--
	ev.dropFrame(frame, escapes)

	if err != nil {
		ret, ok := err.(*returnSignal)
		if ok {
			return ret.Value, nil
		}
		return Value{}, err
	}
	return result, nil
}

// evalAnd evaluates left to right and short-circuits: the first false stops
// evaluation and later arguments never run. Every evaluated argument must be a
// bool. (and) with no arguments is #t.
func (ev *evaluator) evalAnd(args []*Instr) (Value, error) {
	for _, in := range args {
		b, err := ev.test(in)
		if err != nil {
			return Value{}, err
		}
		if !b {
			return VBool(false), nil
		}
	}
	return VBool(true), nil
}

// evalOr mirrors evalAnd: the first true stops evaluation. (or) is #f.
func (ev *evaluator) evalOr(args []*Instr) (Value, error) {
	for _, in := range args {
		b, err := ev.test(in)
		if err != nil {
			return Value{}, err
		}
		if b {
			return VBool(true), nil
		}
	}
	return VBool(false), nil
}

// evalCond tries the clauses in order; the first whose test is #t runs its
// body (an implicit do). An invalid clause errors only when it is reached, so
// an earlier match hides it. No match and no else: the empty list.
func (ev *evaluator) evalCond(clauses []Clause) (Value, error) {
	for _, c := range clauses {
		if c.Invalid {
			return Value{}, fmt.Errorf("%s", c.Msg)
		}
		if c.Else {
			return ev.evalBody(c.Body)
		}
		match, err := ev.test(c.Test)
		if err != nil {
			return Value{}, err
		}
		if match {
			return ev.evalBody(c.Body)
		}
	}
	return VList([]Value{}), nil
}

func (ev *evaluator) evalIf(args []*Instr) (Value, error) {
	if len(args) < 2 || len(args) > 3 {
		return Value{}, fmt.Errorf("if expects 2 or 3 arguments (condition then [else])")
	}
	condVal, err := ev.test(args[0])
	if err != nil {
		return Value{}, err
	}
	branch := args[1]
	if !condVal {
		if len(args) == 2 {
			return VList([]Value{}), nil
		}
		branch = args[2]
	}
	if p := ev.leafRef(branch); p != nil {
		ev.steps++
		return *p, nil
	}
	return ev.eval(branch)
}

func (ev *evaluator) evalDo(args []*Instr) (Value, error) {
	if len(args) == 0 {
		return Value{}, fmt.Errorf("do expects at least 1 expression")
	}
	var result Value
	for _, in := range args {
		val, err := ev.eval(in)
		if err != nil {
			return Value{}, err
		}
		result = val
	}
	return result, nil
}

// evalLet: in.A binding values come first in Args, the body after. The new
// frame is active while the values are evaluated, so a binding may read the
// ones before it; reads of outer variables resolve through the parent.
func (ev *evaluator) evalLet(in *Instr) (Value, error) {
	n := in.A
	if len(in.Args) <= n {
		return Value{}, fmt.Errorf("let expects bindings and body")
	}
	escapes := ev.escapes // the bindings already see the new frame
	frame := ev.takeFrame(n, ev.frame)
	oldFrame := ev.frame
	ev.frame = frame
	for i := range n {
		if p := ev.leafRef(in.Args[i]); p != nil {
			ev.steps++
			frame.slots[i] = *p
			continue
		}
		val, err := ev.eval(in.Args[i])
		if err != nil {
			ev.frame = oldFrame
			ev.dropFrame(frame, escapes)
			return Value{}, err
		}
		frame.slots[i] = val
	}
	res, err := ev.evalBody(in.Args[n:])
	ev.frame = oldFrame
	ev.dropFrame(frame, escapes)
	return res, err
}

// evalLetv: Args[0] is the tuple expression, evaluated in the OUTER scope;
// the rest is the body.
func (ev *evaluator) evalLetv(in *Instr) (Value, error) {
	tupleVal, err := ev.eval(in.Args[0])
	if err != nil {
		return Value{}, err
	}
	elements, err := tupleVal.AsTuple()
	if err != nil {
		return Value{}, fmt.Errorf("letv expects tuple expression")
	}
	if len(in.Names) != len(elements) {
		return Value{}, fmt.Errorf("letv arity mismatch")
	}
	// The slots must NOT alias the tuple: a later (set var ...) writes into
	// the frame, and sharing would mutate a tuple still reachable elsewhere.
	escapes := ev.escapes
	frame := ev.takeFrame(len(elements), ev.frame)
	copy(frame.slots, elements)
	oldFrame := ev.frame
	ev.frame = frame
	res, err := ev.evalBody(in.Args[1:])
	ev.frame = oldFrame
	ev.dropFrame(frame, escapes)
	return res, err
}

func (ev *evaluator) evalSet(args []*Instr) (Value, error) {
	if len(args) != 2 {
		return Value{}, fmt.Errorf("set expects name and expression")
	}
	val, err := ev.eval(args[1])
	if err != nil {
		return Value{}, err
	}
	target := args[0]
	switch target.Op {
	case OpLocal:
		cur := ev.frame
		for i := 0; i < target.A; i++ {
			cur = cur.parent
		}
		cur.slots[target.B] = val
		return val, nil
	case OpGlobal:
		ev.global.DefineID(target.A, val)
		return val, nil
	case OpDynamic:
		ev.global.Define(target.Name, val)
		return val, nil
	default:
		return Value{}, fmt.Errorf("set name must be symbol")
	}
}

func (ev *evaluator) evalFn(in *Instr) (Value, error) {
	if len(in.Args) == 0 {
		return Value{}, fmt.Errorf("fn expects parameters and body")
	}
	fn := &Func{Params: in.Names, Body: in.Args, Frame: ev.frame, src: in}
	ev.escapes++ // it holds ev.frame and every frame above it
	return VFunc(fn), nil
}

func (ev *evaluator) evalDef(in *Instr) (Value, error) {
	if in.Msg != "" {
		return Value{}, fmt.Errorf("%s", in.Msg)
	}
	val, err := ev.eval(in.Args[0])
	if err != nil {
		return Value{}, err
	}
	ev.global.Define(in.Name, val)
	return val, nil
}

func (ev *evaluator) evalBody(body []*Instr) (Value, error) {
	if len(body) == 0 {
		return Value{}, fmt.Errorf("empty body")
	}
	var result Value
	for _, in := range body {
		val, err := ev.eval(in)
		if err != nil {
			return Value{}, err
		}
		result = val
	}
	return result, nil
}

// evalSignal implements exit and return: an optional value, then the signal.
// Neither adds error context — a signal is not an error.
func (ev *evaluator) evalSignal(args []*Instr, form string) (Value, error) {
	if len(args) > 1 {
		return Value{}, fmt.Errorf("%s expects 0 or 1 argument", form)
	}
	val := VList([]Value{})
	if len(args) == 1 {
		var err error
		val, err = ev.eval(args[0])
		if err != nil {
			return Value{}, err
		}
	}
	if form == "exit" {
		return Value{}, &exitSignal{Value: val}
	}
	return Value{}, &returnSignal{Value: val}
}

// watchAfter is how many steps a run takes before tick reads the halted
// flag instead of the clock and the context: arming the flag costs more than
// a short script, a configuration, takes in all.
const watchAfter = 256

// watchFrom makes tick change to the halted flag once the run is
// watchAfter steps in; parent is the context the run was given, to tell
// its cancellation from the time limit. The run calls unwatch when it ends.
func (ev *evaluator) watchFrom(parent context.Context) {
	ev.parent, ev.watchAt = parent, watchAfter
}

// watch makes tick read halted alone, set as soon as the run's context
// ends: the run made that context with its time limit as the deadline.
func (ev *evaluator) watch() {
	ev.watched = true
	end := int64(math.MaxInt)
	if ev.cfg.StepLimit > 0 {
		end = int64(ev.cfg.StepLimit)
	}
	ev.stepEnd.Store(end)
	ev.unwatch = context.AfterFunc(ev.ctx, ev.halt)
	ev.hostReturned() // a context ended already calls the func a moment later
}

// poll is checkContext for a standard builtin's loop: once the run
// watches, tick's check and error, so the time limit reads as itself and
// not as the deadline of the context the run made for it.
func (ev *evaluator) poll(ctx context.Context) error {
	if ev == nil || !ev.watched {
		return checkContext(ctx)
	}
	if ev.halted.Load() {
		return ev.stopped()
	}
	return nil
}

func (ev *evaluator) halt() {
	ev.halted.Store(true)
	ev.stepEnd.Store(math.MinInt64) // below any count, even one gone round on 32 bits
}

func (ev *evaluator) stopWatching() {
	if ev.unwatch != nil {
		ev.unwatch()
	}
}

// hostReturned sees at once a context that a host builtin ended, or that
// ended before the run: AfterFunc sets the flag from another goroutine, a
// moment later.
func (ev *evaluator) hostReturned() {
	if !ev.watched {
		return
	}
	select {
	case <-ev.ctx.Done():
		ev.halt()
	default:
	}
}

func (ev *evaluator) tick() error {
	if ev.watched && !ev.halted.Load() {
		return nil // inlined: the check of almost every step
	}
	return ev.tickSlow()
}

func (ev *evaluator) tickSlow() error {
	if ev.watched {
		return ev.stopped()
	}
	if ev.watchAt > 0 && ev.steps >= ev.watchAt {
		ev.watch()
		return ev.tick()
	}
	if ev.cfg.Timeout > 0 {
		if time.Since(ev.startedAt) > ev.cfg.Timeout {
			return fmt.Errorf("execution timeout")
		}
	}
	select {
	case <-ev.ctx.Done():
		return fmt.Errorf("execution cancelled: %w", ev.ctx.Err())
	default:
	}
	return nil
}

// stopped is the error for a watched run whose context ended: the time
// limit, unless the context the run was given ended first.
func (ev *evaluator) stopped() error {
	timedOut := ev.cfg.Timeout > 0 && time.Since(ev.startedAt) > ev.cfg.Timeout
	if timedOut || (ev.cfg.Timeout > 0 && ev.parent.Err() == nil) {
		return fmt.Errorf("execution timeout")
	}
	return fmt.Errorf("execution cancelled: %w", ev.ctx.Err())
}
