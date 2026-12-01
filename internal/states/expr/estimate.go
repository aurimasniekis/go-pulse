package expr

import (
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
// and perLiteralByte per byte of string literal. Each matches pattern adds an upper bound of its compiled regexp
// (regexsize.go), computed from its regexp/syntax program rather than fitted.
const (
	EstimateBase        = 512
	EstimatePerNode     = 640
	EstimatePerLitByte  = 3
	estimateUnparseable = 160 // per source byte when the source does not parse (the engine then refuses it anyway)
)

// MaxEstimateBytes is the largest estimate of an expression the engine accepts, derived from the hard limits alone
// (no fitted case): MaxNodes nodes, MaxSourceBytes of literals and patterns, at most maxPatterns matches patterns
// (each needs its node, a subject and the pattern literal) of at most MaxRegexInsts instructions each (an instruction
// array of at most maxInstCap slots, counted as one-pass too), and MaxRegexRunes runes in all, all at the one-pass
// rate, plus a syntax node of 112 bytes per source byte at most for the small rune arrays (each comes from its own pattern byte). About 18.6 MiB; TestMaxEstimate checks the inputs.
const (
	maxPatterns      = MaxNodes / 3
	maxInstCap       = 1024
	MaxEstimateBytes = EstimateBase + EstimatePerNode*MaxNodes + EstimatePerLitByte*MaxSourceBytes +
		maxPatterns*(EstimatePerRegex+EstimatePerRegexInst*maxInstCap+EstimatePerOnePassInst*MaxRegexInsts) +
		EstimatePerRegexByte*MaxSourceBytes + EstimatePerOnePassRune*MaxRegexRunes +
		EstimatePerSmallRune*MaxSourceBytes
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
	return EstimateBase + EstimatePerNode*c.nodes + EstimatePerLitByte*c.lit + c.regex
}

type nodeCounter struct{ nodes, lit, regex int64 }

func (c *nodeCounter) Visit(n *ast.Node) {
	c.nodes++
	switch n := (*n).(type) {
	case *ast.StringNode:
		c.lit += int64(len(n.Value))
	case *ast.BinaryNode:
		// A matches pattern is compiled to a regexp when the expression is: its size is bounded from the compiled
		// program (regexsize.go), far above what the literal's bytes suggest. A pattern that does not compile is
		// refused by the engine and costs nothing here.
		if n.Operator == "matches" {
			if lit, ok := n.Right.(*ast.StringNode); ok {
				// Past the limit the pattern is refused; the estimate only needs to be at least that large.
				if p, err := analyzeRegex(lit.Value, MaxRegexRunes+1); err == nil {
					c.regex += p.bytes(len(lit.Value))
				}
			}
		}
	}
}
