package expr

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"
	"unicode/utf8"

	exprlang "github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/builtin"
	"github.com/expr-lang/expr/conf"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/vm"
)

// Limits of docs/design/states.md §5.3.
const (
	MaxSourceBytes  = 2048      // per expression
	MaxNodes        = 256       // AST nodes per expression (library default 10 000)
	MemoryBudget    = 65536     // VM memory units per run (library default 1 000 000)
	MaxValueBytes   = 4096      // a state value as JSON
	MaxValueDepth   = 8         // nesting of arrays and objects in a state value
	MaxPayloadBytes = 64 << 10  // payloads larger than this are not parsed (payload == nil, text == "")
	MaxPayloadDepth = 32        // JSON nesting beyond this leaves payload nil
	MaxKeyBytes     = 64        // a window key
	MaxReplaceBytes = 256 << 10 // the result of replace(); an empty pattern would otherwise copy the replacement per rune
	MaxHelperKeys   = 1024      // entries in a merge/omit result; a 4 KiB value cannot hold more
	SlowThreshold   = 25 * time.Millisecond
	// CostBudget is the deterministic work budget of one evaluation, in cost units (see the package documentation
	// for the cost model and its calibration).
	CostBudget = 10_000_000
	// Deadline is the wall-clock backstop of one evaluation, for work the cost model does not see.
	Deadline = 40 * time.Millisecond
)

// Cost model: every guarded node (call, builtin, binary operation, loop iteration) costs nodeCost units, and every
// non-literal operand of a call, builtin or binary operation costs its size (sizeOf) times the weight of the
// operation. Weights are units per size unit, measured on the reference node with a margin (TestCostCalibration).
const (
	nodeCost      = 100
	defaultWeight = 4
)

// weights of operations whose time per input byte is above the default.
var weights = map[string]int{
	"matches":    64, // regular expression scan
	"replace":    24,
	"split":      16,
	"splitAfter": 16,
	"fromJSON":   48,
	"toJSON":     32,
	"toBase64":   8,
	"fromBase64": 8,
	"sort":       24,
	"sortBy":     24,
	"groupBy":    16,
	"uniq":       16,
	"keys":       24, // sorted
	"values":     24,
	"toPairs":    24,
	"median":     24,
	"upper":      8,
	"lower":      8,
	"string":     32,
	"==":         16, // deep equality of maps and arrays
	"!=":         16,
	"in":         8,
}

// RE2 scans in time proportional to input length × program size, so the weight of matches grows with the compiled
// pattern: regexWeightPerInst units per byte and instruction, and at most MaxRegexInsts instructions.
//
// MaxRegexRunes bounds the rune tables of all the patterns of one expression together (regexProfile.runes: the
// character-class tables and the bound of their one-pass copies, design §5.5). With MaxRegexInsts it makes the memory
// of an expression's patterns bounded by construction; ordinary patterns use a few thousand runes (the table of \pL
// is 2 048), an anchored ^[\pL\pN_-]{1,64}$ about 200 000 and ^\pL{2,100}$ about 275 000.
//
// MaxOnePassWork bounds the compile cost of one anchored pattern: regexp's one-pass analysis rebuilds rune sets along
// every run of optional or alternative parts (regexProfile.work, onePassWork), quadratic in the pattern, about 25 bytes
// of transient allocation per unit. The cap keeps it near 32 MB; ordinary patterns use under 250 000.
const (
	regexWeightPerInst = 8
	MaxRegexInsts      = 1000
	MaxRegexRunes      = 1 << 19
	MaxOnePassWork     = 1 << 20

	// MaxDefinitionWork and MaxDefinitionRunes bound the same two costs summed over every expression of one
	// definition (a state has up to 15), so the compile cost of a whole definition stays around 110 MB of transient
	// allocation (measured) and well under a second of CPU, however the patterns are spread over its expressions. Ordinary definitions
	// use a few thousand runes and under 250 000 units of work in total.
	MaxDefinitionWork  = 1 << 21
	MaxDefinitionRunes = 1 << 20
)

// Budget accumulates the regular expression cost of the expressions compiled with it, so that one definition's
// expressions share the limits above. The zero value is an empty budget; it is not safe for concurrent use.
type Budget struct{ work, runes int64 }

// regexInsts returns the size of the compiled program of a literal pattern, refusing patterns over MaxRegexInsts and,
// counting from used (the runes of the expression's earlier patterns), expressions over MaxRegexRunes. It returns the
// instructions and the runes used so far including this pattern.
func regexInsts(pattern string, used int64, b *Budget) (int, int64, error) {
	stop := MaxRegexRunes - used
	if b != nil {
		stop = min(stop, MaxDefinitionRunes-b.runes)
	}
	p, err := analyzeRegex(pattern, stop)
	if err != nil {
		return 0, used, fmt.Errorf("invalid regular expression: %w", err)
	}
	if p.insts > MaxRegexInsts {
		return 0, used, fmt.Errorf("regular expression is too complex (%d instructions, at most %d)", p.insts, MaxRegexInsts)
	}
	if p.work > MaxOnePassWork {
		return 0, used, fmt.Errorf("regular expression is too costly to compile (its one-pass analysis would merge more than "+
			"%d runes; use fewer optional or alternative parts in a row)", MaxOnePassWork)
	}
	if used += p.runes(); used > MaxRegexRunes {
		return 0, used, fmt.Errorf("regular expressions are too large: their character tables hold more than %d runes "+
			"(use smaller character classes or fewer repetitions)", MaxRegexRunes)
	}
	if b != nil {
		b.work += p.work
		b.runes += p.runes()
		if b.work > MaxDefinitionWork || b.runes > MaxDefinitionRunes {
			return 0, used, fmt.Errorf("the regular expressions of this definition are too costly to compile together "+
				"(at most %d units of one-pass work and %d table runes in total; use fewer or simpler patterns)", MaxDefinitionWork, MaxDefinitionRunes)
		}
	}
	return int(p.insts), used, nil
}

// checkPatterns applies the regular expression limits to the literal patterns of src before expr-lang compiles it:
// its type checker compiles every pattern (and runs before the patcher), so a refused pattern must never reach it.
// Parse errors and non-literal patterns are left to the compiler and the patcher.
func checkPatterns(src string, b *Budget) error {
	c := patternChecker{b: b}
	if tree, err := parser.Parse(src); err == nil {
		ast.Walk(&tree.Node, &c)
	}
	return c.err
}

type patternChecker struct {
	b     *Budget
	runes int64
	err   error
}

func (c *patternChecker) Visit(node *ast.Node) {
	n, ok := (*node).(*ast.BinaryNode)
	if !ok || n.Operator != "matches" || c.err != nil {
		return
	}
	if lit, ok := n.Right.(*ast.StringNode); ok {
		_, c.runes, c.err = regexInsts(lit.Value, c.runes, c.b)
	}
}

func weightOf(op string) int {
	if w, ok := weights[op]; ok {
		return w
	}
	return defaultWeight
}

// guardName and costName are the functions the patch inserts; expressions may not call them themselves.
const (
	guardName = "__pulse_guard"
	costName  = "__pulse_cost"
	noteName  = "__pulse_note" // note(operand, site): remembers the length of a string operand
	pairName  = "__pulse_pair" // pair(operand, site): charges the product of two string lengths
)

// Substring search (strings.Index and friends) is linear only on average: Rabin-Karp hash collisions with a crafted
// needle make it len(s) × len(needle). A needle that is not a literal of at most MaxLiteralNeedle bytes is therefore
// charged len(s) × len(needle) / pairDivisor units on top of the per-operand charge.
const (
	MaxLiteralNeedle = 64
	pairDivisor      = 64
)

// Kind says which expression of a state a program is, which fixes its environment and result type.
type Kind int

const (
	KindSet         Kind = iota + 1 // bool over Env
	KindClear                       // bool over Env
	KindValue                       // any JSON value over Env
	KindWhere                       // window: bool over Event
	KindWindowValue                 // window: finite number over Event
	KindKey                         // window: string ≤ MaxKeyBytes over Event
	KindCondition                   // action condition: bool over ActionEnv (ADR-0052)
)

func (k Kind) String() string {
	switch k {
	case KindSet:
		return "set"
	case KindClear:
		return "clear"
	case KindValue:
		return "value"
	case KindWhere:
		return "window where"
	case KindWindowValue:
		return "window value"
	case KindKey:
		return "window key"
	case KindCondition:
		return "condition"
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

// windowKind reports whether the kind is a window expression (environment Event, no `window`).
func (k Kind) windowKind() bool { return k == KindWhere || k == KindWindowValue || k == KindKey }

// ErrEmpty is returned for an empty expression; what empty means (never, null, all events …) is up to the caller.
var ErrEmpty = errors.New("expression is empty")

// ErrCostBudget is wrapped by evaluation errors caused by CostBudget. It is deterministic: the same expression over
// the same environment is stopped at the same point.
var ErrCostBudget = errors.New("cost budget exceeded")

// ErrDeadline is wrapped by evaluation errors caused by Deadline (the backstop; it depends on the wall clock).
var ErrDeadline = errors.New("evaluation took too long")

// Options are the parts of a state definition an expression is checked against.
type Options struct {
	// Windows are the names of the state's windows; `window.<name>` must name one of them. Ignored for window kinds.
	Windows []string
	// Budget, when set, is charged with the regular expressions of every expression compiled with it: pass one value
	// for all the expressions of a definition to bound its total compile cost (MaxDefinitionWork, MaxDefinitionRunes).
	Budget *Budget
}

// Program is a compiled expression. It runs only on the Evaluator that compiled it.
type Program struct {
	kind   Kind
	source string
	prog   *vm.Program
	ev     *Evaluator
}

// Kind returns the expression kind.
func (p *Program) Kind() Kind { return p.kind }

// Source returns the expression source.
func (p *Program) Source() string { return p.source }

// Evaluator compiles and runs expressions with one VM. It is not safe for concurrent use.
type Evaluator struct {
	vm        vm.VM
	start     time.Time
	used      uint64
	exhausted bool
	expired   bool
	budget    uint64
	limit     time.Duration
	sites     []uint64 // per search call site: the length of its first operand (see pairNode)
	// Log receives the slow-evaluation warning; nil means slog.Default().
	Log *slog.Logger
	// OnSlow, when set, is also called after an evaluation slower than SlowThreshold.
	OnSlow func(kind Kind, took time.Duration)
}

// NewEvaluator returns an evaluator with the limits of this package.
func NewEvaluator() *Evaluator {
	return &Evaluator{vm: vm.VM{MemoryBudget: MemoryBudget}, budget: CostBudget, limit: Deadline}
}

// Validate compiles src as kind with a throwaway evaluator, for definition-time checks (the admin API answers 422
// with the error).
func Validate(kind Kind, src string, opts Options) error {
	_, err := NewEvaluator().Compile(kind, src, opts)
	return err
}

// Compile type-checks src against the environment of kind and applies the sandbox policy.
func (e *Evaluator) Compile(kind Kind, src string, opts Options) (*Program, error) {
	if kind < KindSet || kind > KindCondition {
		return nil, fmt.Errorf("unknown expression kind %d", int(kind))
	}
	if src == "" {
		return nil, ErrEmpty
	}
	if len(src) > MaxSourceBytes {
		return nil, fmt.Errorf("%s: expression is %d bytes, at most %d are allowed", kind, len(src), MaxSourceBytes)
	}
	if !utf8.ValidString(src) {
		return nil, fmt.Errorf("%s: expression is not valid UTF-8", kind)
	}
	if err := checkPatterns(src, opts.Budget); err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}
	pt := &patcher{}
	if !kind.windowKind() && kind != KindCondition {
		pt.windows = make(map[string]bool, len(opts.Windows))
		for _, w := range opts.Windows {
			pt.windows[w] = true
		}
	}
	ops := []exprlang.Option{
		exprlang.MaxNodes(MaxNodes),
		exprlang.Function("merge", helperMerge, new(func(map[string]any, map[string]any) map[string]any)),
		exprlang.Function("omit", helperOmit, new(func(map[string]any, string) map[string]any)),
		// Replacements of builtins with a hazard (see the package documentation): bounded, charged or deterministic.
		exprlang.Function("uniq", helperUniq, new(func(any) []any)),
		exprlang.Function("keys", helperKeys, new(func(any) []string)),
		exprlang.Function("values", helperValues, new(func(any) []any)),
		exprlang.Function("toPairs", helperToPairs, new(func(any) []any)),
		exprlang.Function("toJSON", e.toJSON, new(func(any) string)),
		exprlang.Function("fromJSON", e.fromJSON, new(func(string) any)),
		exprlang.Function("replace", e.replace, new(func(string, string, string) string)),
		exprlang.Function(guardName, e.guard, new(func() bool)),
		e.costFunction(),
		e.pairFunctions(),
		exprlang.Patch(pt),
	}
	switch {
	case kind == KindCondition:
		ops = append(ops, exprlang.Env(ActionEnv{}))
	case kind.windowKind():
		ops = append(ops, exprlang.Env(Event{}))
	default:
		ops = append(ops, exprlang.Env(Env{}))
	}
	for _, b := range disabledBuiltins() {
		ops = append(ops, exprlang.DisableBuiltin(b))
	}
	switch kind {
	case KindSet, KindClear, KindWhere, KindCondition:
		ops = append(ops, exprlang.AsBool())
	}
	prog, err := exprlang.Compile(src, ops...)
	if pt.err != nil {
		return nil, fmt.Errorf("%s: %w", kind, pt.err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}
	if err := checkResultType(kind, prog.Node().Type()); err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}
	if len(e.sites) < pt.sites {
		e.sites = append(e.sites, make([]uint64, pt.sites-len(e.sites))...)
	}
	return &Program{kind: kind, source: src, prog: prog, ev: e}, nil
}

// checkResultType refuses statically typed results that can never pass the runtime check.
func checkResultType(kind Kind, t reflect.Type) error {
	if t == nil || t.Kind() == reflect.Interface {
		return nil
	}
	switch kind {
	case KindWindowValue:
		if !isNumberKind(t.Kind()) {
			return fmt.Errorf("must return a number, not %s", t)
		}
	case KindKey:
		if t.Kind() != reflect.String {
			return fmt.Errorf("must return a string, not %s", t)
		}
	}
	return nil
}

func isNumberKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// charge adds units to the run's cost and stops the run once the budget is spent or the deadline has passed.
func (e *Evaluator) charge(units uint64) error {
	e.used += units
	if e.used > e.budget {
		e.exhausted = true
		return ErrCostBudget
	}
	if time.Since(e.start) > e.limit {
		e.expired = true
		return ErrDeadline
	}
	return nil
}

// guard is inserted by the patcher before every guarded node.
func (e *Evaluator) guard(...any) (any, error) {
	if err := e.charge(nodeCost); err != nil {
		return nil, err
	}
	return true, nil
}

// costFunction is costName(operand, weight): it charges weight × sizeOf(operand) and returns the operand. Its type is
// the operand's type, so wrapping an operand keeps type checking intact.
func (e *Evaluator) costFunction() exprlang.Option {
	return func(c *conf.Config) {
		c.Functions[costName] = &builtin.Function{
			Name: costName,
			Func: func(args ...any) (any, error) {
				if len(args) != 2 {
					return nil, errors.New("cost: want 2 arguments")
				}
				w, _ := args[1].(int)
				if w < 1 {
					w = 1
				}
				// Stop measuring once the remaining budget is exceeded.
				var left uint64
				if e.used < e.budget {
					left = (e.budget - e.used) / uint64(w)
				}
				if err := e.charge(uint64(w) * sizeOf(args[0], left+1)); err != nil {
					return nil, err
				}
				return args[0], nil
			},
			Validate: func(args []reflect.Type) (reflect.Type, error) {
				if len(args) != 2 {
					return nil, errors.New("cost: want 2 arguments")
				}
				if args[0] == nil {
					return reflect.TypeFor[any](), nil
				}
				return args[0], nil
			},
		}
	}
}

// pairFunctions registers note and pair. They return their operand unchanged and have its static type, like cost.
func (e *Evaluator) pairFunctions() exprlang.Option {
	validate := func(args []reflect.Type) (reflect.Type, error) {
		if len(args) != 2 {
			return nil, errors.New("note/pair: want 2 arguments")
		}
		if args[0] == nil {
			return reflect.TypeFor[any](), nil
		}
		return args[0], nil
	}
	return func(c *conf.Config) {
		c.Functions[noteName] = &builtin.Function{
			Name: noteName,
			Func: func(args ...any) (any, error) {
				site, _ := args[1].(int)
				s, _ := args[0].(string)
				if site >= 0 && site < len(e.sites) {
					e.sites[site] = uint64(len(s))
				}
				return args[0], nil
			},
			Validate: validate,
		}
		c.Functions[pairName] = &builtin.Function{
			Name: pairName,
			Func: func(args ...any) (any, error) {
				site, _ := args[1].(int)
				s, ok := args[0].(string)
				if ok && site >= 0 && site < len(e.sites) {
					a, b := e.sites[site], uint64(len(s))
					// The product can overflow only beyond 2^32 × 2^32; operands are at most a few MiB.
					if err := e.charge(a * b / pairDivisor); err != nil {
						return nil, err
					}
				}
				return args[0], nil
			},
			Validate: validate,
		}
	}
}

// pairNode wraps two operands of a substring search (evaluated first, then second) so that the search is charged
// len(first) × len(second) / pairDivisor. The second operand is the needle: a literal of at most
// MaxLiteralNeedle bytes cannot collide enough to matter and is not charged.
func (p *patcher) pairNode(first, second *ast.Node) {
	if lit, ok := (*second).(*ast.StringNode); ok && len(lit.Value) <= MaxLiteralNeedle {
		return
	}
	site := p.sites
	p.sites++
	wrapCall(first, noteName, site)
	wrapCall(second, pairName, site)
}

// wrapCall replaces *node with name(node, n).
func wrapCall(node *ast.Node, name string, n int) {
	loc := (*node).Location()
	arg := &ast.IntegerNode{Value: n}
	call := &ast.CallNode{Callee: &ast.IdentifierNode{Value: name}, Arguments: []ast.Node{*node, arg}}
	arg.SetLocation(loc)
	call.Callee.SetLocation(loc)
	call.SetLocation(loc)
	*node = call
}

// patcher enforces the AST policy and inserts the guards and cost wrappers. expr-lang walks children before parents,
// so a node is wrapped after its operands are, and inserted nodes are not visited again.
type patcher struct {
	windows map[string]bool // nil for window expressions
	err     error
	sites   int   // substring search call sites wrapped so far
	runes   int64 // regexProfile.runes of the matches patterns so far
}

func (p *patcher) fail(err error) {
	if p.err == nil {
		p.err = err
	}
}

func (p *patcher) Visit(node *ast.Node) {
	switch n := (*node).(type) {
	case *ast.BinaryNode:
		w := weightOf(n.Operator)
		if n.Operator == "matches" {
			lit, ok := n.Right.(*ast.StringNode)
			if !ok {
				p.fail(errors.New("the pattern of matches must be a string literal"))
				return
			}
			insts, runes, err := regexInsts(lit.Value, p.runes, nil) // the budget was charged by checkPatterns
			if err != nil {
				p.fail(err)
				return
			}
			p.runes = runes
			w = max(w, regexWeightPerInst*insts)
		}
		costNode(&n.Left, w)
		costNode(&n.Right, w)
		switch n.Operator {
		case "contains":
			p.pairNode(&n.Left, &n.Right)
		}
		guardNode(node)
	case *ast.CallNode:
		w := defaultWeight
		if id, ok := n.Callee.(*ast.IdentifierNode); ok {
			if id.Value == guardName || id.Value == costName || id.Value == noteName || id.Value == pairName {
				p.fail(fmt.Errorf("%s is reserved", id.Value))
			}
			w = weightOf(id.Value)
		}
		for i := range n.Arguments {
			costNode(&n.Arguments[i], w)
		}
		if id, ok := n.Callee.(*ast.IdentifierNode); ok && id.Value == "replace" && len(n.Arguments) == 3 {
			p.pairNode(&n.Arguments[0], &n.Arguments[1])
		}
		guardNode(node)
	case *ast.BuiltinNode:
		w := weightOf(n.Name)
		if n.Name == "trim" && len(n.Arguments) == 2 {
			// strings.Trim tests each end rune against the cutset: len(s) × len(cutset) in the worst case.
			lit, ok := n.Arguments[1].(*ast.StringNode)
			if !ok {
				p.fail(errors.New("the cutset of trim must be a string literal"))
				return
			}
			w = max(w, defaultWeight*len(lit.Value))
		}
		for i := range n.Arguments {
			if _, ok := n.Arguments[i].(*ast.PredicateNode); !ok {
				costNode(&n.Arguments[i], w)
			}
		}
		switch n.Name {
		case "indexOf", "lastIndexOf", "split", "splitAfter":
			// split and splitAfter also take a third argument (the limit); every arity is charged.
			if len(n.Arguments) >= 2 {
				p.pairNode(&n.Arguments[0], &n.Arguments[1])
			}
		}
		guardNode(node)
	case *ast.PredicateNode:
		guardNode(&n.Node)
	case *ast.MemberNode:
		if p.windows == nil {
			return
		}
		id, ok := n.Node.(*ast.IdentifierNode)
		if !ok || id.Value != "window" {
			return
		}
		if name, ok := n.Property.(*ast.StringNode); ok && !p.windows[name.Value] {
			p.fail(fmt.Errorf("unknown window %q", name.Value))
		}
	}
}

// guardNode replaces *node with (guard(); node).
func guardNode(node *ast.Node) {
	loc := (*node).Location()
	call := &ast.CallNode{Callee: &ast.IdentifierNode{Value: guardName}}
	seq := &ast.SequenceNode{Nodes: []ast.Node{call, *node}}
	call.SetLocation(loc)
	call.Callee.SetLocation(loc)
	seq.SetLocation(loc)
	*node = seq
}

// costNode replaces a non-literal *node with cost(node, weight). Literals have a fixed, small size.
func costNode(node *ast.Node, weight int) {
	switch (*node).(type) {
	case *ast.NilNode, *ast.IntegerNode, *ast.FloatNode, *ast.BoolNode, *ast.StringNode, *ast.ConstantNode:
		return
	}
	loc := (*node).Location()
	w := &ast.IntegerNode{Value: weight}
	call := &ast.CallNode{Callee: &ast.IdentifierNode{Value: costName}, Arguments: []ast.Node{*node, w}}
	w.SetLocation(loc)
	call.Callee.SetLocation(loc)
	call.SetLocation(loc)
	*node = call
}
