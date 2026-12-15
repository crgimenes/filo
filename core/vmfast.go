package core

import (
	"encoding/binary"
	"math"
)

// The fast loop runs the instructions that make most of a run without
// decoding them again and with nothing checked twice. A unit is untrusted, so
// what the loop takes on trust is settled when the unit is loaded: decode
// records, for each instruction a straight read of a function finds, what
// the instruction is when its operands are inside the unit. Everything else
// (an instruction the read does not start at, an operand out of range, a
// rare instruction) is left to vmStep. So is any instruction whose
// conditions at run time (room on the stack, a defined global, a bool to
// test, the callee's arity) do not hold, or whose step would fail: those are
// checked before the step is taken, and vmStep then runs the whole
// instruction, with its errors, in its order, at its place.

// bcDec is one decoded instruction; op is decSlow where vmStep runs it.
type bcDec struct {
	op   uint8
	ok   bool  // a jump's target is inside its function
	x    int32 // the immediate operand
	y    int32 // a second operand: an import, a global's symbol, a jump's target
	next int32 // the pc after it
}

const (
	decSlow uint8 = iota
	decPushK
	decPushG
	decPushL
	decStoreL
	decPop
	decJmp
	decCall
	decCallB
	decRet
)

// decodeFns decodes every function of u, for the fast loop.
func (u *Unit) decodeFns() {
	for i := range u.fns {
		u.decode(&u.fns[i])
	}
}

func (u *Unit) decode(fn *bcFunc) {
	end := fn.off + fn.length
	if end > math.MaxInt32 {
		return // offsets past int32: vmStep runs it all
	}
	fn.dec = make([]bcDec, fn.length)
	for pc := fn.off; pc < end; {
		d, next := u.decodeAt(fn, pc, end)
		fn.dec[pc-fn.off] = d
		if next <= pc {
			return // vmStep reads the rest, and fails where it fails
		}
		pc = next
	}
}

// decodeAt is the instruction at pc, as vmStep would read it, and where the
// next one starts; a slow record when vmStep must run it.
func (u *Unit) decodeAt(fn *bcFunc, pc, end int) (bcDec, int) {
	b := u.code[pc]
	p := pc + 1
	op, x := int(b>>3), int(b&7)
	if x == 7 && op != bcJmp {
		var ok bool
		x, ok = vmUleb(u.code, end, &p)
		if !ok {
			return bcDec{}, 0
		}
	}
	d := bcDec{x: int32(x)} // #nosec G115 -- each case below bounds x first, or leaves it to vmStep
	switch {
	case op == bcPushK && x < len(u.consts):
		d.op = decPushK
	case op == bcPushG && x < len(u.globals):
		d.op, d.y = decPushG, int32(u.globals[x]) // #nosec G115 -- a symbol id: bounded by the unit's names
	case (op == bcPushL || op == bcStoreL) && x < fn.nslots:
		d.op = decPushL
		if op == bcStoreL {
			d.op = decStoreL
		}
	case op == bcPop && x <= bcStackMax:
		d.op = decPop
	case op == bcCall && x <= bcStackMax:
		d.op = decCall
	case op == bcRet && x == 0:
		d.op = decRet
	case op == bcCallB && x <= bcStackMax:
		idx, ok := vmUleb(u.code, end, &p)
		if !ok || idx >= len(u.imports) {
			return bcDec{}, p
		}
		d.op, d.y = decCallB, int32(idx) // #nosec G115 -- idx < len(u.imports) <= bcImportsMax
	case op == bcJmp && x <= bcJumpCheck && p+2 <= end:
		off := int(int16(binary.LittleEndian.Uint16(u.code[p:]))) // #nosec G115 -- the offset is a signed 16-bit field (docs/bytecode.md)
		p += 2
		target := p + off
		d.op, d.y, d.ok = decJmp, int32(target), target >= fn.off && target <= end // #nosec G115 -- a code offset: the reader bounds the code section by its 32-bit size
	case op == bcPushUp || op == bcStoreUp:
		vmUleb(u.code, end, &p) // the slot: skipped, to find the next instruction
		return bcDec{}, p
	case op == bcJmp:
		return bcDec{}, p + 2
	default:
		return bcDec{}, p
	}
	d.next = int32(p) // #nosec G115 -- a code offset, as above
	return d, p
}

// vmFast runs fast instructions from the call on top until it reaches one
// vmStep must run, or the call at root returns (done, its value in out).
//
//nolint:gocognit // the dispatch loop: one case per instruction, kept in one function so nothing is a call (a function per instruction made the machine 75% slower)
func (ev *evaluator) vmFast(root int, out *Value) (done bool, err error) {
	bc := ev.bc
calls:
	for {
		a := &bc.calls[len(bc.calls)-1]
		fn := a.fn
		u := fn.unit
		f := a.f
		end := fn.off + fn.length
		for {
			if bc.pause != nil || int64(ev.steps) >= ev.stepEnd.Load() ||
				a.pc >= end || len(fn.dec) == 0 {
				return false, nil
			}
			d := &fn.dec[a.pc-fn.off]
			n := len(bc.stack)
			used := n - a.base
			switch d.op {
			case decPushK:
				if used >= fn.maxstack {
					return false, nil
				}
				ev.steps++
				bc.stack = append(bc.stack, u.consts[d.x])
			case decPushG:
				g := ev.global
				if used >= fn.maxstack || int(d.y) >= len(g.values) || !g.defined[d.y] {
					return false, nil
				}
				ev.steps++
				bc.stack = append(bc.stack, g.values[d.y])
			case decPushL:
				if used >= fn.maxstack {
					return false, nil
				}
				ev.steps++
				bc.stack = append(bc.stack, f.slots[d.x])
			case decStoreL:
				if used < 1 {
					return false, nil
				}
				ev.steps++
				f.slots[d.x] = bc.stack[n-1]
			case decPop:
				if used < int(d.x) {
					return false, nil
				}
				ev.steps++
				bc.stack = bc.stack[:n-int(d.x)]
			case decJmp:
				take := d.x == bcJumpAlways
				pop := false
				if !take {
					if used < 1 || bc.stack[n-1].Kind != KBool {
						return false, nil
					}
					b := bc.stack[n-1].Bool
					switch d.x {
					case bcJumpFalse:
						take, pop = !b, true
					case bcJumpAnd:
						take, pop = !b, b
					case bcJumpOr:
						take, pop = b, !b
					}
				}
				if take && !d.ok {
					return false, nil
				}
				ev.steps++
				if pop {
					bc.stack = bc.stack[:n-1]
				}
				if take {
					a.pc = int(d.y)
					continue
				}
			case decCallB:
				argc := int(d.x)
				imp := &u.imports[d.y]
				if used < argc || imp.builtin == nil {
					return false, nil
				}
				if imp.fast >= fastAdd && argc == 2 {
					x, y := &bc.stack[n-2], &bc.stack[n-1]
					if x.Kind == KNumber && y.Kind == KNumber {
						v, ok := numBinary(imp.fast, x.Num, y.Num)
						if ok {
							ev.steps++
							bc.stack[n-2] = v
							bc.stack = bc.stack[:n-1]
							break
						}
					}
				}
				ev.steps++
				a.pc = int(d.next)
				err := ev.vmCallImport(a, imp, argc)
				if err != nil {
					return false, err
				}
				// the builtin may have run calls of the unit: the calls moved
				a = &bc.calls[len(bc.calls)-1]
				continue
			case decCall:
				argc := int(d.x)
				if used < argc+1 {
					return false, nil
				}
				fnv := &bc.stack[n-argc-1]
				if fnv.Kind != KFunc || fnv.Fn.bc == nil || fnv.Fn.bc.nparams != argc ||
					(ev.cfg.RecursionLimit > 0 && ev.recursion >= ev.cfg.RecursionLimit) {
					return false, nil
				}
				ev.steps++
				a.pc = int(d.next)
				callee := fnv.Fn
				ev.recursion++
				escapes := ev.escapes
				nf := ev.takeFrame(callee.bc.nslots, callee.Frame)
				copy(nf.slots, bc.stack[n-argc:n])
				bc.stack = bc.stack[:n-argc-1]
				bc.calls = append(bc.calls, bcAct{fn: callee.bc, f: nf, pc: callee.bc.off, base: len(bc.stack), escapes: escapes})
				continue calls
			case decRet:
				if used < 1 {
					return false, nil
				}
				v := bc.stack[n-1]
				if a.root {
					ev.steps++
					a.pc = int(d.next)
					bc.calls = bc.calls[:len(bc.calls)-1]
					*out = v
					return len(bc.calls) <= root, nil
				}
				caller := &bc.calls[len(bc.calls)-2]
				if a.base-caller.base >= caller.fn.maxstack {
					return false, nil
				}
				ev.steps++
				a.pc = int(d.next)
				ev.recursion--
				ev.dropFrame(a.f, a.escapes)
				bc.stack = append(bc.stack[:a.base], v)
				bc.calls = bc.calls[:len(bc.calls)-1]
				continue calls
			default:
				return false, nil
			}
			a.pc = int(d.next)
		}
	}
}
