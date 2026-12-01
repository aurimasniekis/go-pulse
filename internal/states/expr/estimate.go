package expr

import (
	"sync"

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
	estimateCacheLimit  = 1 << 16
	estimateUnparseable = 160 // per source byte when the source does not parse (the engine then refuses it anyway)
)

var estimates = struct {
	sync.Mutex
	m map[string]int64
}{m: map[string]int64{}}

// EstimateBytes returns the estimated size in bytes of the compiled program of src, 0 for an empty source. It parses
// without type checking, so it needs no environment.
func EstimateBytes(src string) int64 {
	if src == "" {
		return 0
	}
	estimates.Lock()
	n, ok := estimates.m[src]
	estimates.Unlock()
	if ok {
		return n
	}
	n = estimate(src)
	estimates.Lock()
	if len(estimates.m) >= estimateCacheLimit {
		clear(estimates.m)
	}
	estimates.m[src] = n
	estimates.Unlock()
	return n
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
	return EstimateBase + EstimatePerNode*c.nodes + EstimatePerLitByte*c.lit
}

type nodeCounter struct{ nodes, lit int64 }

func (c *nodeCounter) Visit(n *ast.Node) {
	c.nodes++
	if s, ok := (*n).(*ast.StringNode); ok {
		c.lit += int64(len(s.Value))
	}
}
