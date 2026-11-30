// Package expr is the expression sandbox of States (docs/design/states.md §5.3): it compiles a state's expr-lang
// expressions (`set`, `clear`, `value` and the window expressions `where`, `value`, `key`) against a typed
// environment and evaluates them under fixed limits.
//
// Limits and policy (each has a test in this package):
//
//   - source length ≤ MaxSourceBytes, AST nodes ≤ MaxNodes, VM memory budget MemoryBudget per run;
//   - result types: `set`/`clear`/`where` bool, window `value` a finite number, window `key` a string of at most
//     MaxKeyBytes, `value` any JSON value of at most MaxValueBytes and MaxValueDepth (ToJSON);
//   - payloads are parsed only up to MaxPayloadBytes and MaxPayloadDepth (ParsePayload);
//   - the builtins `now` (determinism) and `repeat` (amplification) are disabled;
//   - `merge(map, map)` and `omit(map, key)` replace expr-lang's merge for map reducers; both copy and are bounded;
//   - regular expressions must be string literals of at most MaxRegexInsts compiled instructions, so they compile at
//     definition time (Go's RE2 is linear in input × program size);
//   - a window reference (`window.<name>`) must name one of the state's windows;
//   - a deterministic cost budget (CostBudget) and a wall-clock backstop (Deadline) per evaluation;
//   - evaluations slower than SlowThreshold log a warning and count pulse_state_eval_slow_total.
//
// Cost budget. expr-lang has no preemption, and its memory budget bounds the number of loop iterations but not the
// work per iteration: string operations and regular expressions over a 64 KiB payload are not charged, and an
// expression of 256 nodes can run for seconds. At compile time an AST patch therefore inserts a guard before every
// call, builtin, binary operation and loop body (nodeCost units each), and wraps every non-literal operand of a call,
// builtin or binary operation in a charge of sizeOf(operand) × the operation's weight. The wrapper has the operand's
// static type, so type checking is unchanged, and it runs before the operation, so an expensive operation is refused
// before it starts. A run that spends CostBudget stops with ErrCostBudget; this is deterministic (the same input stops
// at the same point), so replays re-derive identical results. The weights are calibrated by TestCostCalibration.
//
// Deadline. The guards also stop a run after Deadline of wall-clock time (ErrDeadline). It is a backstop for work the
// cost model misses and the only outcome that depends on the clock; it is counted separately
// (pulse_state_eval_aborted_total{reason="deadline"}) and logged. FuzzEval disables it and asserts that the cost
// budget alone keeps every evaluation under 50 ms.
//
// An Evaluator owns one VM and is not safe for concurrent use; programs it compiles run only on it.
package expr
