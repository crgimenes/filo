package core

import "fmt"

// A function's body, once a run watches, runs as closures made from its IR
// once and kept on its fn instruction: each is eval of its node, with the
// same steps, values, errors and positions, with what eval decides on every
// visit decided when it is made. Only a watched run enters them (runFunc),
// so a step's whole check is one bound (step). Anything uncommon is left to
// eval.

type valCode func(ev *evaluator) (Value, error)

// numCode is valCode for a value wanted as a number: false with no error
// when it is none, and then the value is in ev.spill.
type numCode func(ev *evaluator) (float64, bool, error)

// boolCode is test.
type boolCode func(ev *evaluator) (bool, error)

type bodyCode struct {
	run valCode
	num numCode
}

// body is the code of the body of fn instruction in.
func (in *Instr) body() *bodyCode {
	c := in.code.Load()
	if c == nil {
		c = &bodyCode{run: compileSeq(in.Args), num: compileSeqNum(in.Args)}
		in.code.Store(c) // two runs may race to make it: both make the same
	}
	return c
}

// step is eval's start in a watched run: tick, then the step.
func (ev *evaluator) step(in *Instr) error {
	if int64(ev.steps) >= ev.stepEnd.Load() {
		return ev.stepSlow(in)
	}
	ev.steps++
	return nil
}

func (ev *evaluator) stepSlow(in *Instr) error {
	if ev.halted.Load() {
		return ev.fail(in, ev.stopped())
	}
	ev.steps++
	if ev.cfg.StepLimit > 0 && ev.steps > ev.cfg.StepLimit {
		return ev.fail(in, fmt.Errorf("step limit exceeded"))
	}
	return nil
}

func compileEval(in *Instr) valCode {
	return func(ev *evaluator) (Value, error) { return ev.eval(in) }
}

// compileSeq is evalBody.
func compileSeq(body []*Instr) valCode {
	switch len(body) {
	case 0:
		return func(*evaluator) (Value, error) { return Value{}, fmt.Errorf("empty body") }
	case 1:
		return compileVal(body[0]) // the value with an error is never seen: runFunc drops it
	}
	codes := make([]valCode, len(body))
	for i, in := range body {
		codes[i] = compileVal(in)
	}
	last := codes[len(codes)-1]
	codes = codes[:len(codes)-1]
	return func(ev *evaluator) (Value, error) {
		for _, c := range codes {
			_, err := c(ev)
			if err != nil {
				return Value{}, err
			}
		}
		v, err := last(ev)
		if err != nil {
			return Value{}, err
		}
		return v, nil
	}
}

func compileVals(ins []*Instr) []valCode {
	codes := make([]valCode, len(ins))
	for i, in := range ins {
		codes[i] = compileVal(in)
	}
	return codes
}

func compileVal(in *Instr) valCode {
	switch in.Op {
	case OpConst, OpBuiltin:
		return func(ev *evaluator) (Value, error) {
			err := ev.step(in)
			if err != nil {
				return Value{}, err
			}
			return in.Val, nil
		}
	case OpLocal, OpGlobal:
		ref := compileRef(in)
		return func(ev *evaluator) (Value, error) {
			p, err := ref(ev)
			if err != nil {
				return Value{}, err
			}
			return *p, nil
		}
	case OpIf:
		if len(in.Args) < 2 || len(in.Args) > 3 {
			return compileEval(in)
		}
		return compileIf(in)
	case OpCond:
		return compileCond(in)
	case OpDo:
		if len(in.Args) == 0 {
			return compileEval(in)
		}
		body := compileSeq(in.Args)
		return func(ev *evaluator) (Value, error) {
			err := ev.step(in)
			if err != nil {
				return Value{}, err
			}
			v, err := body(ev)
			return ev.at(in, v, wrapIn("do", err))
		}
	case OpAnd, OpOr:
		return compileLogic(in)
	case OpLet:
		if len(in.Args) <= in.A {
			return compileEval(in)
		}
		return compileLet(in)
	case OpCallB:
		return compileCallB(in)
	case OpCall:
		if in.Args[0].Op == OpDynamic {
			return compileEval(in)
		}
		return compileCall(in)
	}
	return compileEval(in)
}

// compileRef is eval of a local or a global, as where its value is: the
// caller copies it before anything else runs.
func compileRef(in *Instr) func(ev *evaluator) (*Value, error) {
	if in.Op == OpGlobal {
		return func(ev *evaluator) (*Value, error) {
			err := ev.step(in)
			if err != nil {
				return nil, err
			}
			g := ev.global
			if in.A < 0 || in.A >= len(g.values) || !g.defined[in.A] {
				return nil, ev.fail(in, fmt.Errorf("undefined global: %s", in.Name))
			}
			return &g.values[in.A], nil
		}
	}
	depth, slot := in.A, in.B
	if depth == 0 {
		return func(ev *evaluator) (*Value, error) {
			err := ev.step(in)
			if err != nil {
				return nil, err
			}
			return &ev.frame.slots[slot], nil
		}
	}
	return func(ev *evaluator) (*Value, error) {
		err := ev.step(in)
		if err != nil {
			return nil, err
		}
		f := ev.frame
		for range depth {
			f = f.parent
		}
		return &f.slots[slot], nil
	}
}

func compileIf(in *Instr) valCode {
	cond := compileBool(in.Args[0])
	then := compileVal(in.Args[1])
	var els valCode
	if len(in.Args) == 3 {
		els = compileVal(in.Args[2])
	}
	return func(ev *evaluator) (Value, error) {
		err := ev.step(in)
		if err != nil {
			return Value{}, err
		}
		b, err := cond(ev)
		if err != nil {
			return ev.at(in, Value{}, wrapIn("if", err))
		}
		var v Value
		switch {
		case b:
			v, err = then(ev)
		case els != nil:
			v, err = els(ev)
		default:
			return VList([]Value{}), nil
		}
		return ev.at(in, v, wrapIn("if", err))
	}
}

type condClause struct {
	invalid bool
	msg     string
	els     bool
	test    boolCode
	body    valCode
}

func compileCond(in *Instr) valCode {
	cls := make([]condClause, len(in.Clauses))
	for i, c := range in.Clauses {
		cls[i] = condClause{invalid: c.Invalid, msg: c.Msg, els: c.Else}
		if c.Invalid {
			continue
		}
		if !c.Else {
			cls[i].test = compileBool(c.Test)
		}
		cls[i].body = compileSeq(c.Body)
	}
	run := func(ev *evaluator) (Value, error) {
		for _, c := range cls {
			if c.invalid {
				return Value{}, fmt.Errorf("%s", c.msg)
			}
			if c.els {
				return c.body(ev)
			}
			match, err := c.test(ev)
			if err != nil {
				return Value{}, err
			}
			if match {
				return c.body(ev)
			}
		}
		return VList([]Value{}), nil
	}
	return func(ev *evaluator) (Value, error) {
		err := ev.step(in)
		if err != nil {
			return Value{}, err
		}
		v, err := run(ev)
		return ev.at(in, v, wrapIn("cond", err))
	}
}

func compileLogic(in *Instr) valCode {
	tests := make([]boolCode, len(in.Args))
	for i, a := range in.Args {
		tests[i] = compileBool(a)
	}
	isAnd := in.Op == OpAnd
	name := "or"
	if isAnd {
		name = "and"
	}
	return func(ev *evaluator) (Value, error) {
		err := ev.step(in)
		if err != nil {
			return Value{}, err
		}
		for _, t := range tests {
			b, err := t(ev)
			if err != nil {
				return ev.at(in, Value{}, wrapIn(name, err))
			}
			if b != isAnd {
				return VBool(b), nil
			}
		}
		return VBool(isAnd), nil
	}
}

func compileLet(in *Instr) valCode {
	n := in.A
	binds := compileVals(in.Args[:n])
	body := compileSeq(in.Args[n:])
	return func(ev *evaluator) (Value, error) {
		err := ev.step(in)
		if err != nil {
			return Value{}, err
		}
		v, err := ev.runLet(binds, body)
		return ev.at(in, v, wrapIn("let", err))
	}
}

// runLet is evalLet.
func (ev *evaluator) runLet(binds []valCode, body valCode) (Value, error) {
	escapes := ev.escapes // the bindings already see the new frame
	frame := ev.takeFrame(len(binds), ev.frame)
	oldFrame := ev.frame
	ev.frame = frame
	for i, b := range binds {
		val, err := b(ev)
		if err != nil {
			ev.frame = oldFrame
			ev.dropFrame(frame, escapes)
			return Value{}, err
		}
		frame.slots[i] = val
	}
	res, err := body(ev)
	ev.frame = oldFrame
	ev.dropFrame(frame, escapes)
	return res, err
}

// compileCallB is eval of an OpCallB: callFast's three ways, or eval's own
// for any other builtin.
func compileCallB(in *Instr) valCode {
	switch {
	case in.fast == fastNone:
		return compileEval(in)
	case in.fast == fastBorrow || len(in.Args) != 2:
		args := compileVals(in.Args)
		return func(ev *evaluator) (Value, error) {
			err := ev.step(in)
			if err != nil {
				return Value{}, err
			}
			v, err := ev.callBorrowedCode(in, args)
			return ev.at(in, v, err)
		}
	case in.fast <= fastMod:
		body := compileNumBody(in)
		return func(ev *evaluator) (Value, error) {
			err := ev.step(in)
			if err != nil {
				return Value{}, err
			}
			x, err := body(ev)
			return ev.at(in, VNum(x), err)
		}
	}
	body := compileCmpBody(in)
	return func(ev *evaluator) (Value, error) {
		err := ev.step(in)
		if err != nil {
			return Value{}, err
		}
		b, err := body(ev)
		return ev.at(in, VBool(b), err)
	}
}

// callBorrowedCode is callBorrowed.
func (ev *evaluator) callBorrowedCode(in *Instr, codes []valCode) (Value, error) {
	n := len(codes)
	base := len(ev.args)
	for i, c := range codes {
		v, err := c(ev)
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

// compileNum is numArg.
func compileNum(in *Instr) numCode {
	switch {
	case in.Op == OpConst && in.Val.Kind == KNumber:
		x := in.Val.Num
		return func(ev *evaluator) (float64, bool, error) {
			err := ev.step(in)
			if err != nil {
				return 0, false, err
			}
			return x, true, nil
		}
	case in.Op == OpLocal || in.Op == OpGlobal:
		ref := compileRef(in)
		return func(ev *evaluator) (float64, bool, error) {
			p, err := ref(ev)
			if err != nil {
				return 0, false, err
			}
			if p.Kind == KNumber {
				return p.Num, true, nil
			}
			ev.spill = *p
			return 0, false, nil
		}
	case in.Op == OpIf && len(in.Args) >= 2 && len(in.Args) <= 3:
		return compileIfNum(in)
	case in.Op == OpCond:
		return compileCondNum(in)
	case in.Op == OpCall && in.Args[0].Op != OpDynamic:
		return compileCallNum(in)
	case isArith(in):
		body := compileNumBody(in)
		return func(ev *evaluator) (float64, bool, error) {
			err := ev.step(in)
			if err != nil {
				return 0, false, err
			}
			x, err := body(ev)
			if err != nil {
				return 0, false, ev.fail(in, err)
			}
			return x, true, nil
		}
	}
	val := compileVal(in)
	return func(ev *evaluator) (float64, bool, error) {
		v, err := val(ev)
		if err != nil {
			return 0, false, err
		}
		if v.Kind == KNumber {
			return v.Num, true, nil
		}
		ev.spill = v
		return 0, false, nil
	}
}

// compileNumBody is numBody.
func compileNumBody(in *Instr) func(ev *evaluator) (float64, error) {
	a, b := compileNum(in.Args[0]), compileNum(in.Args[1])
	op := in.fast
	return func(ev *evaluator) (float64, error) {
		x, xNum, err := a(ev)
		if err != nil {
			return 0, argErr(in.Name, 0, err)
		}
		if !xNum {
			v, err := ev.slowRight(in, b)
			return v.Num, err // + - * / % give a number when they succeed
		}
		y, yNum, err := b(ev)
		if err != nil {
			return 0, argErr(in.Name, 1, err)
		}
		if yNum {
			r, ok := arith(op, x, y)
			if ok {
				return r, nil
			}
		}
		v, err := ev.slowLeft(in, x, y, yNum)
		return v.Num, err
	}
}

// compileCmpBody is cmpBody.
func compileCmpBody(in *Instr) func(ev *evaluator) (bool, error) {
	a, b := compileNum(in.Args[0]), compileNum(in.Args[1])
	op := in.fast
	return func(ev *evaluator) (bool, error) {
		x, xNum, err := a(ev)
		if err != nil {
			return false, argErr(in.Name, 0, err)
		}
		if !xNum {
			v, err := ev.slowRight(in, b)
			return v.Bool, err // comparisons give a bool when they succeed
		}
		y, yNum, err := b(ev)
		if err != nil {
			return false, argErr(in.Name, 1, err)
		}
		if yNum {
			return compare(op, x, y), nil
		}
		v, err := ev.slowLeft(in, x, y, yNum)
		return v.Bool, err
	}
}

// slowRight finishes a binary call whose first argument is no number, now
// in ev.spill: it evaluates the second and calls as cmpBody and numBody do.
func (ev *evaluator) slowRight(in *Instr, b numCode) (Value, error) {
	av := ev.spill
	y, yNum, err := b(ev)
	if err != nil {
		return Value{}, argErr(in.Name, 1, err)
	}
	bv := ev.spill
	if yNum {
		bv = VNum(y)
	}
	return ev.slowPair(in, av, bv)
}

// slowLeft finishes a binary call whose first argument is the number x:
// the second is y, or no number and in ev.spill.
func (ev *evaluator) slowLeft(in *Instr, x, y float64, yNum bool) (Value, error) {
	bv := ev.spill
	if yNum {
		bv = VNum(y)
	}
	return ev.slowPair(in, VNum(x), bv)
}

func (ev *evaluator) slowPair(in *Instr, a, b Value) (Value, error) {
	if in.fast >= fastLT {
		v, ok := equalAtoms(in.fast, a, b)
		if ok {
			return v, nil
		}
	}
	return ev.slowBinary(in, a, b)
}

// compileBool is test.
func compileBool(in *Instr) boolCode {
	if isCompare(in) {
		body := compileCmpBody(in)
		return func(ev *evaluator) (bool, error) {
			err := ev.step(in)
			if err != nil {
				return false, err
			}
			b, err := body(ev)
			if err != nil {
				return false, ev.fail(in, err)
			}
			return b, nil
		}
	}
	val := compileVal(in)
	return func(ev *evaluator) (bool, error) {
		v, err := val(ev)
		if err != nil {
			return false, err
		}
		return v.AsBool()
	}
}

// compileCall is eval of an OpCall whose head is no dynamic name: evalCall.
func compileCall(in *Instr) valCode {
	head := in.Args[0]
	argInstrs := in.Args[1:]
	args := compileVals(argInstrs)
	if head.Op == OpLocal || head.Op == OpGlobal {
		ref := compileRef(head)
		return func(ev *evaluator) (Value, error) {
			err := ev.step(in)
			if err != nil {
				return Value{}, err
			}
			p, err := ref(ev)
			return ev.callHead(in, p, err, argInstrs, args)
		}
	}
	val := compileVal(head)
	return func(ev *evaluator) (Value, error) {
		err := ev.step(in)
		if err != nil {
			return Value{}, err
		}
		v, err := val(ev)
		return ev.callHead(in, &v, err, argInstrs, args)
	}
}

// callHead is the rest of evalCall, once the head is evaluated: p is where
// its value is, read before anything else runs.
func (ev *evaluator) callHead(in *Instr, p *Value, err error, argInstrs []*Instr, args []valCode) (Value, error) {
	if err != nil {
		return ev.at(in, Value{}, wrapIn("call", err))
	}
	if p.Kind != KFunc {
		return ev.at(in, Value{}, fmt.Errorf("attempt to call non-function (got %s)", p.describe()))
	}
	v, err := ev.callCode(p.Fn, argInstrs, args)
	return ev.at(in, v, wrapIn("function call", err))
}

// callCode is callFuncInstrs.
func (ev *evaluator) callCode(fn *Func, argInstrs []*Instr, args []valCode) (Value, error) {
	if fn.bc != nil || fn.builtin != nil || len(fn.Params) != len(args) {
		return ev.callFuncInstrs(fn, argInstrs)
	}
	ev.recursion++
	if ev.cfg.RecursionLimit > 0 && ev.recursion > ev.cfg.RecursionLimit {
		ev.recursion--
		return Value{}, fmt.Errorf("recursion limit exceeded")
	}
	frame := ev.takeFrame(len(args), fn.Frame)
	for i, a := range args {
		v, err := a(ev)
		if err != nil {
			ev.recursion--
			ev.dropFrame(frame, ev.escapes) // never active: nothing saw it
			return Value{}, wrapf(err, "in call arguments: argument %d", i)
		}
		frame.slots[i] = v
	}
	return ev.runFunc(fn, frame)
}

// spillNum is a value as a numCode gives it.
func (ev *evaluator) spillNum(v *Value) (float64, bool, error) {
	if v.Kind == KNumber {
		return v.Num, true, nil
	}
	ev.spill = *v
	return 0, false, nil
}

// compileSeqNum is compileSeq for a number.
func compileSeqNum(body []*Instr) numCode {
	switch len(body) {
	case 1:
		return compileNum(body[0])
	case 0:
		val := compileSeq(body)
		return func(ev *evaluator) (float64, bool, error) {
			_, err := val(ev)
			return 0, false, err
		}
	}
	codes := compileVals(body[:len(body)-1])
	last := compileNum(body[len(body)-1])
	return func(ev *evaluator) (float64, bool, error) {
		for _, c := range codes {
			_, err := c(ev)
			if err != nil {
				return 0, false, err
			}
		}
		return last(ev)
	}
}

func compileIfNum(in *Instr) numCode {
	cond := compileBool(in.Args[0])
	then := compileNum(in.Args[1])
	var els numCode
	if len(in.Args) == 3 {
		els = compileNum(in.Args[2])
	}
	return func(ev *evaluator) (float64, bool, error) {
		err := ev.step(in)
		if err != nil {
			return 0, false, err
		}
		b, err := cond(ev)
		if err != nil {
			return 0, false, ev.fail(in, wrapIn("if", err))
		}
		var x float64
		var ok bool
		switch {
		case b:
			x, ok, err = then(ev)
		case els != nil:
			x, ok, err = els(ev)
		default:
			ev.spill = VList([]Value{})
			return 0, false, nil
		}
		if err != nil {
			return 0, false, ev.fail(in, wrapIn("if", err))
		}
		return x, ok, nil
	}
}

func compileCondNum(in *Instr) numCode {
	type clause struct {
		test boolCode
		body numCode
	}
	cls := make([]clause, 0, len(in.Clauses))
	var tail valCode // an invalid clause or an else: where the tests end
	for _, c := range in.Clauses {
		if c.Invalid {
			msg := c.Msg
			tail = func(*evaluator) (Value, error) { return Value{}, fmt.Errorf("%s", msg) }
			break
		}
		if c.Else {
			body := compileSeqNum(c.Body)
			cls = append(cls, clause{body: body})
			break
		}
		cls = append(cls, clause{test: compileBool(c.Test), body: compileSeqNum(c.Body)})
	}
	run := func(ev *evaluator) (float64, bool, error) {
		for _, c := range cls {
			if c.test == nil {
				return c.body(ev)
			}
			match, err := c.test(ev)
			if err != nil {
				return 0, false, err
			}
			if match {
				return c.body(ev)
			}
		}
		if tail != nil {
			_, err := tail(ev)
			return 0, false, err
		}
		ev.spill = VList([]Value{})
		return 0, false, nil
	}
	return func(ev *evaluator) (float64, bool, error) {
		err := ev.step(in)
		if err != nil {
			return 0, false, err
		}
		x, ok, err := run(ev)
		if err != nil {
			return 0, false, ev.fail(in, wrapIn("cond", err))
		}
		return x, ok, nil
	}
}

func compileCallNum(in *Instr) numCode {
	head := in.Args[0]
	argInstrs := in.Args[1:]
	args := compileVals(argInstrs)
	if head.Op == OpLocal || head.Op == OpGlobal {
		ref := compileRef(head)
		return func(ev *evaluator) (float64, bool, error) {
			err := ev.step(in)
			if err != nil {
				return 0, false, err
			}
			p, err := ref(ev)
			return ev.callHeadNum(in, p, err, argInstrs, args)
		}
	}
	val := compileVal(head)
	return func(ev *evaluator) (float64, bool, error) {
		err := ev.step(in)
		if err != nil {
			return 0, false, err
		}
		v, err := val(ev)
		return ev.callHeadNum(in, &v, err, argInstrs, args)
	}
}

// callHeadNum is callHead for a number.
func (ev *evaluator) callHeadNum(in *Instr, p *Value, err error, argInstrs []*Instr, args []valCode) (float64, bool, error) {
	if err != nil {
		return 0, false, ev.fail(in, wrapIn("call", err))
	}
	if p.Kind != KFunc {
		return 0, false, ev.fail(in, fmt.Errorf("attempt to call non-function (got %s)", p.describe()))
	}
	fn := p.Fn
	if fn.bc != nil || fn.builtin != nil || fn.src == nil || len(fn.Params) != len(args) {
		v, err := ev.callCode(fn, argInstrs, args)
		if err != nil {
			return 0, false, ev.fail(in, wrapIn("function call", err))
		}
		return ev.spillNum(&v)
	}
	ev.recursion++
	if ev.cfg.RecursionLimit > 0 && ev.recursion > ev.cfg.RecursionLimit {
		ev.recursion--
		return 0, false, ev.fail(in, wrapIn("function call", fmt.Errorf("recursion limit exceeded")))
	}
	frame := ev.takeFrame(len(args), fn.Frame)
	for i, a := range args {
		v, err := a(ev)
		if err != nil {
			ev.recursion--
			ev.dropFrame(frame, ev.escapes) // never active: nothing saw it
			return 0, false, ev.fail(in, wrapIn("function call", wrapf(err, "in call arguments: argument %d", i)))
		}
		frame.slots[i] = v
	}
	x, ok, err := ev.runFuncNum(fn, frame)
	if err != nil {
		return 0, false, ev.fail(in, wrapIn("function call", err))
	}
	return x, ok, nil
}

// runFuncNum is runFunc for a number, in a watched run.
func (ev *evaluator) runFuncNum(fn *Func, frame *Frame) (float64, bool, error) {
	escapes := ev.escapes // after the arguments: a closure made there holds the caller's frame
	oldFrame := ev.frame
	ev.frame = frame
	x, ok, err := fn.src.body().num(ev)
	ev.frame = oldFrame
	ev.recursion--
	ev.dropFrame(frame, escapes)
	if err != nil {
		ret, isRet := err.(*returnSignal)
		if isRet {
			return ev.spillNum(&ret.Value)
		}
		return 0, false, err
	}
	return x, ok, nil
}
