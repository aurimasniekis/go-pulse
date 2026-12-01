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
//   - only the allowlisted builtins can be called (table below); the others are disabled, and the builtins with a hazard
//     (`uniq`, `keys`, `values`, `toPairs`, `toJSON`, `fromJSON`, `replace`) are replaced by bounded versions;
//   - `merge(map, map)` and `omit(map, key)` replace expr-lang's merge for map reducers; both copy and are bounded;
//   - regular expressions must be string literals of at most MaxRegexInsts compiled instructions, so they compile at
//     definition time (Go's RE2 is linear in input × program size), and the patterns of one expression hold at most
//     MaxRegexRunes runes of character-class tables, one-pass copies included (checkPatterns, before expr-lang
//     compiles them; their memory is bounded in regexsize.go);
//   - a window reference (`window.<name>`) must name one of the state's windows;
//   - a deterministic cost budget (CostBudget) and a wall-clock backstop (Deadline) per evaluation;
//   - evaluations slower than SlowThreshold log a warning and count pulse_state_eval_slow_total.
//
// Builtin allowlist. Only the builtins in this table can be called (allowedBuiltins); every other builtin of the
// library is disabled by name at compile time, including any that a library upgrade adds, until it is classified here
// (TestBuiltinClassification). "Charged" is the cost model below; "operand by size × w" is the charge of sizeOf(operand) × w
// before the call. Every allowed builtin has an adversarial test (builtinAttacks) that must end by the cost budget
// or finish under 50 ms.
//
//	| Builtins | Complexity | Charged | Deterministic |
//	|---|---|---|---|
//	| `all` `any` `none` `one` `filter` `map` `find` `findIndex` `findLast` `findLastIndex` `count` `reduce` | linear in the array length × the predicate | guard per iteration; the array operand by size | yes |
//	| `sum` `max` `min` `mean` | linear in the array length | operand by size × 4 | yes |
//	| `median` `sort` `sortBy` `groupBy` | n log n in the array length (hash grouping for groupBy) | operand by size × 24 (groupBy 16) | yes (ties keep the library order, same for the same input) |
//	| `len` `abs` `log2` `ceil` `floor` `round` `get` `first` `last` `duration` `bitand` `bitor` `bitxor` `bitnand` `bitshl` `bitshr` `bitushr` `bitnot` | constant | node guard | yes |
//	| `int` `float` `string` | linear in the operand (string formats a whole map or array) | operand by size × 4 (string × 32) | yes (fmt prints map keys sorted) |
//	| `trim` | len(s) × len(cutset); the cutset must be a literal | operand by size × 4 × len(cutset) | yes |
//	| `trimPrefix` `trimSuffix` `hasPrefix` `hasSuffix` | linear in the string | operand by size × 4 | yes |
//	| `indexOf` `lastIndexOf` | linear on average; len(s) × len(needle) with a crafted needle (hash collisions) | operand by size × 4, and len(s) × len(needle) / 64 unless the needle is a literal of at most 64 bytes | yes |
//	| `upper` `lower` `toBase64` `fromBase64` | linear in the string | operand by size × 8 | yes |
//	| `split` `splitAfter` `join` | linear in the input (split: as indexOf); output at most its size | operand by size × 16 (join × 4); split and splitAfter also as indexOf | yes |
//	| `replace` (replaced) | linear; result at most MaxReplaceBytes (an empty pattern would amplify) | operand by size × 24 and the result by size × 24; also as indexOf | yes |
//	| `toJSON` (replaced) | linear in the operand; compact; result at most MaxPayloadBytes | operand by size × 32 and the output by size × 32 | yes (map keys sorted) |
//	| `fromJSON` (replaced) | linear in the string; at most MaxPayloadBytes and MaxPayloadDepth (as ParsePayload), else an error | operand by size × 48 | yes |
//	| `keys` `values` `toPairs` (replaced) | n log n in the number of keys; sorted by key | operand by size × 24 | yes (sorted by key) |
//	| `uniq` (replaced) | linear in the array length (a hash set of scalars) | operand by size × 16 | yes (order of first appearance) |
//	| `merge` `omit` | linear in both maps; at most MaxHelperKeys keys | operand by size × 4 | yes |
//	| `take` `reverse` `concat` `flatten` `fromPairs` | linear in the input | operand by size × 4 | yes |
//
// Disabled: `now` (not deterministic), `repeat` (amplifies input), `type` (shadowed by the `type` field of the
// environment, so it cannot be called), `date` and `timezone` (they consult the host time zone
// database: slow and machine-dependent), and anything not listed above. Operators are not builtins: they are charged
// by operand size like calls (the weights table in compile.go).
//
// Substring search. Go's strings.Index is linear only on average: a crafted needle makes its Rabin-Karp hash collide
// at every position, which costs len(s) × len(needle) (a 16 KiB needle took 45 times the calibrated time per unit).
// `indexOf`, `lastIndexOf`, `split`, `splitAfter`, `replace` and `contains` over two strings are therefore
// charged len(s) × len(needle) / 64 units on top of the operand charges, unless the needle is a string literal of at
// most MaxLiteralNeedle (64) bytes, which cannot collide enough to matter. The alternative, refusing needles over 64
// bytes, was not chosen: it would make a long dynamic needle an error instead of a cost. (`in` is not a substring search: expr-lang rejects it on two strings.) `hasPrefix`, `hasSuffix`,
// `startsWith` and `endsWith` compare at most len(needle) bytes and are not charged this way.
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
// (pulse_state_eval_aborted_total{reason="deadline"}) and logged. FuzzEval disables it and asserts that every
// evaluation stays under 50 ms without it. That is a check, not a proof: the allowlist, the calibration and the
// per-builtin attacks are what make the budget sufficient.
//
// An Evaluator owns one VM and is not safe for concurrent use; programs it compiles run only on it.
package expr
