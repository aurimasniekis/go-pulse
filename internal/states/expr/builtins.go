package expr

import (
	"github.com/expr-lang/expr/builtin"
)

// allowedBuiltins is the allowlist of expr-lang builtins (and of this package's replacements of builtins, see
// helpers.go) that expressions may call. Every other builtin of the pinned library is disabled at compile time, so a
// builtin added by a library upgrade is off until someone classifies it here and in the table of the package
// documentation (TestBuiltinClassification fails until then).
var allowedBuiltins = map[string]bool{
	// iteration over finite collections
	"all": true, "none": true, "any": true, "one": true, "filter": true, "map": true, "find": true,
	"findIndex": true, "findLast": true, "findLastIndex": true, "count": true, "sum": true, "groupBy": true,
	"sortBy": true, "reduce": true,
	// size, type and numbers
	"len": true, "abs": true, "log2": true, "ceil": true, "floor": true, "round": true, "int": true,
	"float": true, "string": true, "max": true, "min": true, "mean": true, "median": true,
	// strings
	"trim": true, "trimPrefix": true, "trimSuffix": true, "upper": true, "lower": true, "split": true,
	"splitAfter": true, "replace": true, "join": true, "indexOf": true, "lastIndexOf": true, "hasPrefix": true,
	"hasSuffix": true, "toBase64": true, "fromBase64": true,
	// JSON
	"toJSON": true, "fromJSON": true,
	// durations
	"duration": true,
	// arrays and maps
	"first": true, "last": true, "get": true, "take": true, "keys": true, "values": true, "toPairs": true,
	"fromPairs": true, "merge": true, "reverse": true, "uniq": true, "concat": true, "flatten": true, "sort": true,
	// bit operations
	"bitand": true, "bitor": true, "bitxor": true, "bitnand": true, "bitshl": true, "bitshr": true, "bitushr": true,
	"bitnot": true,
}

// disabledBuiltins lists every builtin of the library that is not in allowedBuiltins: now() breaks deterministic
// replay, repeat() amplifies input, type() is shadowed by the environment's type field (it cannot be called), date() and timezone() consult the host's time zone database (the result depends on
// the machine), and anything a library upgrade adds until it is classified.
func disabledBuiltins() []string {
	var out []string
	for _, f := range builtin.Builtins {
		if !allowedBuiltins[f.Name] {
			out = append(out, f.Name)
		}
	}
	return out
}
