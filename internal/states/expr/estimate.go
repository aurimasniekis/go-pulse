package expr

import (
	"regexp/syntax"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
)

// Estimate of the memory a compiled program holds (design §5.5, PULSE_STATES_MAX_PROGRAM_BYTES). It is deterministic:
// it depends only on the source, never on the heap, so the same definition always costs the same and a limit check
// gives the same answer on every run.
//
// A compiled program keeps its AST, the cost-guard patches and the bytecode. Measured with expr-lang v1.18.1
// (TestEstimateCalibration repeats it): about 3.5 KiB for a 7-node expression, 37 KiB for 71 nodes, 99 KiB for 179 and
// 118 KiB for 241, so the cost is linear in the node count (about 520 to 620 bytes per node); a string literal adds
// only its bytes (about 2 per byte), not a node's worth. The estimate rounds up: a base, perNode bytes per AST node
// and perLiteralByte per byte of string literal.
const (
	EstimateBase        = 512
	EstimatePerNode     = 640
	EstimatePerLitByte  = 3
	EstimatePerRegex    = 1536 // per matches pattern: the regexp object and its matchers (12 patterns of [a-f]{40} measured at 76 KiB)
	EstimatePerRegexIns = 48   // per compiled RE2 instruction of a matches pattern (measured: 42.5 KiB for [a-z]{998}, 1002 instructions)
	estimateUnparseable = 160  // per source byte when the source does not parse (the engine then refuses it anyway)
)

// EstimateBytes returns the estimated size in bytes of the compiled program of src, 0 for an empty source. It parses
// without type checking, so it needs no environment. It is not cached: callers keep the result with the state.
func EstimateBytes(src string) int64 {
	if src == "" {
		return 0
	}
	return estimate(src)
}

func estimate(src string) int64 {
	if len(src) > MaxSourceBytes { // refused at definition time; bounds the parse
		return EstimateBase + estimateUnparseable*int64(len(src))
	}
	tree, err := parser.Parse(src)
	if err != nil {
		return EstimateBase + estimateUnparseable*int64(len(src))
	}
	var c nodeCounter
	ast.Walk(&tree.Node, &c)
	return EstimateBase + EstimatePerNode*c.nodes + EstimatePerLitByte*c.lit + EstimatePerRegexIns*c.insts + EstimatePerRegex*c.regexes
}

type nodeCounter struct{ nodes, lit, insts, regexes int64 }

func (c *nodeCounter) Visit(n *ast.Node) {
	c.nodes++
	switch n := (*n).(type) {
	case *ast.StringNode:
		c.lit += int64(len(n.Value))
	case *ast.BinaryNode:
		// A matches pattern is compiled to an RE2 program when the expression is: its size is the instruction count
		// (a repeat such as [a-z]{998} expands to as many instructions), far above what the literal's bytes suggest.
		if n.Operator == "matches" {
			if lit, ok := n.Right.(*ast.StringNode); ok {
				c.insts += regexInstCount(lit.Value)
				c.regexes++
			}
		}
	}
}

// regexInstCount is the instruction count of the compiled pattern, 0 when it does not compile (the engine refuses it).
// Unlike regexInsts it does not enforce MaxRegexInsts: the estimate must also price what is refused later.
func regexInstCount(pattern string) int64 {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 0
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return 0
	}
	return int64(len(prog.Inst))
}
