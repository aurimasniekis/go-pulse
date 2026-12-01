package expr

import (
	"regexp/syntax"
	"unicode"
)

// Size of a compiled matches pattern (design §5.5, DECISIONS R-07). The regexp package keeps the regexp/syntax program
// of the pattern and, when the pattern is anchored at the start and unambiguous, a one-pass copy of it in which every
// instruction holds its own rune set and a Next array. Both are bounded here from the syntax program, by construction
// rather than by fitting measured cases:
//
//   - tables: the rune arrays the program's instructions point into, each backing array counted once, from the
//     earliest slice into it to the end of its capacity (the parser builds class tables by appending, so the capacity
//     is what is held; sub-slices of one literal share an array and are not summed).
//   - onePass: an upper bound of the runes the one-pass copy holds. Its rune set at an instruction is the union of the
//     rune sets of the consuming instructions reachable from it without consuming input (alternations merge both
//     legs; no-ops, captures and empty-width assertions copy their successor's), and the merge refuses overlapping
//     sets, so every consuming instruction contributes at most once. regexp's rewrite of the program (onePassCopy)
//     only shortens such paths. Summing, for every instruction, the rune sets of the consuming instructions reachable
//     that way therefore bounds the one-pass copy, whatever the alternation structure. A case-folded single rune
//     expands to its whole fold orbit.
//
// The one-pass part is counted for every pattern anchored at the start (a necessary condition), even when regexp
// later finds the program ambiguous or too long and keeps no copy: an overestimate, never an underestimate.
type regexProfile struct {
	insts   int64 // instructions of the program
	instCap int64 // capacity of its instruction array
	tables  int64 // runes of the backing arrays of the instructions' rune slices
	small   int64 // distinct backing arrays of at most two runes: each keeps a whole syntax.Regexp alive
	onePass int64 // bound of the runes of the one-pass copy, 0 when the pattern is not anchored at the start
	work    int64 // bound of the runes merged by regexp's one-pass analysis, 0 when not anchored
	anchor  bool  // anchored at the start: a one-pass copy may exist
}

// runes is what MaxRegexRunes limits.
func (r regexProfile) runes() int64 { return r.tables + r.onePass }

// Bytes per unit of a pattern. A syntax.Inst is 40 bytes and a one-pass instruction 64 (the Inst and its Next slice);
// a one-pass rune costs 4 bytes plus half a 4-byte Next entry, both slices grown by append (at most 2.25 times the
// length after size-class rounding), so 14 bytes; EstimatePerOnePassInst adds 32 bytes for the small slices' minimum
// allocations. The regexp object, its prefix and capture names and the parser's leftover literal runes (at most 2.25
// runes per pattern byte) are covered by EstimatePerRegex and EstimatePerRegexByte.
const (
	EstimatePerRegex       = 1536
	EstimatePerRegexByte   = 16
	EstimatePerRegexInst   = 40 // per slot of the instruction array (its capacity)
	EstimatePerTableRune   = 4
	EstimatePerOnePassInst = 96
	EstimatePerOnePassRune = 14
	// A single rune or a small class is a slice of the Rune0 array inside its syntax.Regexp node, which the program
	// keeps alive whole (about 112 bytes) for each such array.
	EstimatePerSmallRune = 112
)

// bytes is the upper bound of the memory the compiled pattern holds.
func (r regexProfile) bytes(patternLen int) int64 {
	n := EstimatePerRegex + EstimatePerRegexByte*int64(patternLen) + EstimatePerRegexInst*r.instCap +
		EstimatePerTableRune*r.tables + EstimatePerSmallRune*r.small + EstimatePerOnePassRune*r.onePass
	if r.anchor {
		n += EstimatePerOnePassInst * r.insts
	}
	return n
}

// analyzeRegex compiles pattern to its syntax program and measures it. Counting the one-pass bound stops once the
// runes exceed stop (the caller refuses the pattern then), so the work is bounded by the limit, not by the pattern.
func analyzeRegex(pattern string, stop int64) (regexProfile, error) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return regexProfile{}, err
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return regexProfile{}, err
	}
	p := regexProfile{insts: int64(len(prog.Inst)), instCap: int64(cap(prog.Inst))}
	ends := map[*rune]int64{}
	for i := range prog.Inst {
		r := prog.Inst[i].Rune
		if c := cap(r); c > 0 {
			end := &r[:c][c-1]
			ends[end] = max(ends[end], int64(c))
		}
	}
	for _, c := range ends {
		p.tables += c
		if c <= 2 {
			p.small++
		}
	}
	start := prog.Inst[prog.Start]
	// A program over MaxRegexInsts is refused before it is compiled for good; its quadratic one-pass walk is skipped.
	if len(prog.Inst) <= MaxRegexInsts && prog.Start != 0 && start.Op == syntax.InstEmptyWidth && start.Arg&uint32(syntax.EmptyBeginText) != 0 {
		p.anchor = true
		p.onePass = onePassBound(prog, max(0, stop-p.tables))
		p.work = onePassWork(prog, MaxOnePassWork)
	}
	return p, nil
}

// onePassBound sums, over every instruction, the rune-set lengths of the consuming instructions reachable from it
// without consuming input (itself, for a consuming one). It returns early once the sum exceeds stop.
func onePassBound(prog *syntax.Prog, stop int64) int64 {
	n := len(prog.Inst)
	mark := make([]int, n)
	stack := make([]uint32, 0, n)
	var total int64
	for pc := range prog.Inst {
		if l, ok := consumingRunes(&prog.Inst[pc]); ok {
			total += l
			if total > stop {
				return total
			}
			continue
		}
		stack = append(stack[:0], uint32(pc))
		mark[pc] = pc + 1
		for len(stack) > 0 {
			q := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			in := &prog.Inst[q]
			if l, ok := consumingRunes(in); ok {
				total += l
				if total > stop {
					return total
				}
				continue
			}
			push := func(t uint32) {
				if int(t) < n && mark[t] != pc+1 {
					mark[t] = pc + 1
					stack = append(stack, t)
				}
			}
			switch in.Op {
			case syntax.InstAlt, syntax.InstAltMatch:
				push(in.Out)
				push(in.Arg)
			case syntax.InstNop, syntax.InstCapture, syntax.InstEmptyWidth:
				push(in.Out)
			}
		}
	}
	return total
}

// onePassWork bounds the rune-set merging regexp's makeOnePass does for prog, in runes. makeOnePass walks the program
// from the start and from the successor of every consuming instruction, each walk with a fresh visited set and
// stopping at consuming instructions, and every alternation, capture, no-op and empty-width assertion it meets builds
// its rune set again (consuming instructions are memoised, these are not). A set holds at most the runes of the
// consuming instructions reachable from it without consuming input (the same bound as onePassBound), so the work of a
// walk is at most the sum of those bounds over the non-consuming instructions it meets. Optional runes in a row make
// that quadratic in the pattern. It returns early once the sum exceeds stop.
func onePassWork(prog *syntax.Prog, stop int64) int64 {
	n := len(prog.Inst)
	mark := make([]int, n)
	stack := make([]int, 0, n)
	reach := make([]int64, n) // runes of the consuming instructions reachable from pc without consuming input
	gen := 0
	walk := func(pc int, visit func(q int, in *syntax.Inst)) {
		gen++
		stack = append(stack[:0], pc)
		mark[pc] = gen
		for len(stack) > 0 {
			q := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			in := &prog.Inst[q]
			visit(q, in)
			if _, ok := consumingRunes(in); ok {
				continue
			}
			push := func(t uint32) {
				if int(t) < n && mark[t] != gen {
					mark[t] = gen
					stack = append(stack, int(t))
				}
			}
			switch in.Op {
			case syntax.InstAlt, syntax.InstAltMatch:
				push(in.Out)
				push(in.Arg)
			case syntax.InstNop, syntax.InstCapture, syntax.InstEmptyWidth:
				push(in.Out)
			}
		}
	}
	for pc := range prog.Inst {
		walk(pc, func(_ int, in *syntax.Inst) {
			if l, ok := consumingRunes(in); ok {
				reach[pc] += l
			}
		})
	}
	var total int64
	for pc := range prog.Inst {
		in := &prog.Inst[pc]
		if pc != prog.Start {
			if _, ok := consumingRunes(in); !ok {
				continue
			}
		}
		start := prog.Start
		if pc != prog.Start {
			start = int(in.Out)
		}
		if start >= n {
			continue
		}
		walk(start, func(q int, in *syntax.Inst) {
			if _, ok := consumingRunes(in); !ok {
				total += reach[q]
			}
		})
		if total > stop {
			return total
		}
	}
	return total
}

// consumingRunes is the length of the one-pass rune set of a consuming instruction (two runes per range; a
// case-folded single rune becomes one range per member of its fold orbit), ok false for other instructions.
func consumingRunes(in *syntax.Inst) (int64, bool) {
	switch in.Op {
	case syntax.InstRune, syntax.InstRune1:
		if len(in.Rune) == 1 || in.Op == syntax.InstRune1 {
			if in.Arg&uint32(syntax.FoldCase) != 0 && len(in.Rune) > 0 {
				return 2 * foldOrbit(in.Rune[0]), true
			}
			return 2, true
		}
		return int64(len(in.Rune)), true
	case syntax.InstRuneAny:
		return 2, true
	case syntax.InstRuneAnyNotNL:
		return 4, true
	}
	return 0, false
}

func foldOrbit(r rune) int64 {
	n := int64(1)
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		n++
	}
	return n
}
