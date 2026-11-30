package states

import (
	"slices"
	"strings"

	"github.com/aurimasniekis/go-pulse/internal/natsauth"
)

// MaxCoverSubjects caps the filter subjects of the engine's shared consumer (design §5.1).
const MaxCoverSubjects = 256

// ChangeEventPrefix is the subject prefix of the engine's own change events (§5.6). The engine skips every message
// under it before matching, whatever the cover is, so a state can never be driven by change events.
const ChangeEventPrefix = "evt.pulse.state."

// coverFilters returns the filter subjects of the shared consumer for the given state filters (design §5.1): no two
// overlap (NATS refuses overlapping filter subjects in one consumer), every input filter is covered, and there are at
// most MaxCoverSubjects. Filters subsumed by another are dropped; two that overlap without one containing the other
// are replaced by their longest common literal prefix plus ">". Above the cap, the filters sharing the longest
// literal prefix are merged into "<prefix>.>", one level at a time, until the cover fits. wide reports a cover that
// degenerated to "evt.>" (the engine then reads every event in full). The result is sorted and deterministic.
//
// Cost: a token trie finds the overlapping filters, so thousands of filters (PULSE_STATES_MAX × 8) cover in
// milliseconds rather than by comparing every pair.
func coverFilters(filters []string) (cover []string, wide bool) {
	set := normalizeCover(filters)
	for len(set) > MaxCoverSubjects {
		next := mergeLongestPrefix(set)
		if len(next) >= len(set) {
			next = []string{"evt.>"} // no progress possible (cannot happen with filters under evt.): read everything
		}
		set = normalizeCover(next)
	}
	return set, slices.Contains(set, "evt.>") || slices.Contains(set, ">")
}

// normalizeCover drops duplicates and subsumed filters and merges overlapping pairs until none overlap.
func normalizeCover(filters []string) []string {
	in := slices.Clone(filters)
	slices.Sort(in)
	in = slices.Compact(in)
	t := &coverTrie{root: &cnode{}}
	for _, f := range in {
		t.add(f)
	}
	out := t.all()
	slices.Sort(out)
	return out
}

type cnode struct {
	kids map[string]*cnode
	end  string // the filter ending at this node, if any
}

type coverTrie struct{ root *cnode }

// add inserts f, keeping the set free of subsumed and overlapping filters.
func (t *coverTrie) add(f string) {
	for {
		cands := t.overlapping(f)
		slices.Sort(cands)
		var partial []string
		for _, c := range cands {
			if natsauth.Subset(f, c) {
				return // already covered
			}
		}
		for _, c := range cands {
			if natsauth.Subset(c, f) {
				t.remove(c)
			} else {
				partial = append(partial, c)
			}
		}
		if len(partial) == 0 {
			t.insert(f)
			return
		}
		// Overlap without containment: merge with the first such filter and add the result instead (it may overlap
		// further filters, so loop).
		t.remove(partial[0])
		f = mergedPrefix(f, partial[0])
	}
}

func (t *coverTrie) insert(f string) {
	n := t.root
	for _, tok := range strings.Split(f, ".") {
		if n.kids == nil {
			n.kids = map[string]*cnode{}
		}
		c := n.kids[tok]
		if c == nil {
			c = &cnode{}
			n.kids[tok] = c
		}
		n = c
	}
	n.end = f
}

func (t *coverTrie) remove(f string) {
	toks := strings.Split(f, ".")
	path := []*cnode{t.root}
	n := t.root
	for _, tok := range toks {
		n = n.kids[tok]
		if n == nil {
			return
		}
		path = append(path, n)
	}
	n.end = ""
	for i := len(toks) - 1; i >= 0; i-- {
		c := path[i+1]
		if c.end != "" || len(c.kids) > 0 {
			break
		}
		delete(path[i].kids, toks[i])
	}
}

// overlapping returns the stored filters that share at least one subject with f.
func (t *coverTrie) overlapping(f string) []string {
	var out []string
	toks := strings.Split(f, ".")
	var walk func(n *cnode, i int)
	walk = func(n *cnode, i int) {
		if i == len(toks) {
			if n.end != "" {
				out = append(out, n.end)
			}
			return
		}
		tok := toks[i]
		if tok == ">" {
			for _, c := range n.kids {
				collect(c, &out)
			}
			return
		}
		if c := n.kids[">"]; c != nil && c.end != "" {
			out = append(out, c.end)
		}
		if tok == "*" {
			for k, c := range n.kids {
				if k != ">" {
					walk(c, i+1)
				}
			}
			return
		}
		if c := n.kids[tok]; c != nil {
			walk(c, i+1)
		}
		if c := n.kids["*"]; c != nil {
			walk(c, i+1)
		}
	}
	walk(t.root, 0)
	return out
}

func collect(n *cnode, out *[]string) {
	if n.end != "" {
		*out = append(*out, n.end)
	}
	for _, c := range n.kids {
		collect(c, out)
	}
}

func (t *coverTrie) all() []string {
	var out []string
	collect(t.root, &out)
	return out
}

// overlaps reports whether some subject matches both filters.
func overlaps(a, b string) bool {
	at, bt := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; ; i++ {
		switch {
		case i == len(at) && i == len(bt):
			return true
		case i == len(at) || i == len(bt):
			return false
		}
		x, y := at[i], bt[i]
		if x == ">" || y == ">" {
			return true // the other filter has a token here, and ">" matches one or more
		}
		if x != y && x != "*" && y != "*" {
			return false
		}
	}
}

// literalPrefix returns the leading literal tokens of a filter.
func literalPrefix(f string) []string {
	toks := strings.Split(f, ".")
	for i, t := range toks {
		if t == "*" || t == ">" {
			return toks[:i]
		}
	}
	return toks
}

func commonPrefix(a, b []string) []string {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return a[:n]
}

// wildcardOver returns "<prefix>.>", which covers every member filter whose literal prefix starts with prefix. A
// member that is the prefix itself (or shorter) is not covered by "<prefix>.>", so the prefix is shortened until it
// is. An empty prefix gives ">".
func wildcardOver(prefix []string, members []string) string {
	n := len(prefix)
	for _, m := range members {
		n = min(n, strings.Count(m, ".")) // tokens(m) - 1: "<prefix>.>" needs at least one token after the prefix
	}
	if n <= 0 {
		return ">"
	}
	return strings.Join(prefix[:n], ".") + ".>"
}

func mergedPrefix(a, b string) string {
	return wildcardOver(commonPrefix(literalPrefix(a), literalPrefix(b)), []string{a, b})
}

// mergeLongestPrefix merges every group of filters that share the longest literal prefix found between any two of
// them into one "<prefix>.>" filter. Sorted by literal prefix, the longest common prefix of any pair is found between
// neighbours, and each group is a contiguous run.
func mergeLongestPrefix(set []string) []string {
	type item struct {
		f  string
		lp []string
	}
	items := make([]item, len(set))
	for i, f := range set {
		items[i] = item{f, literalPrefix(f)}
	}
	slices.SortFunc(items, func(a, b item) int {
		if c := slices.Compare(a.lp, b.lp); c != 0 {
			return c
		}
		return strings.Compare(a.f, b.f)
	})
	best := 0
	for i := 1; i < len(items); i++ {
		best = max(best, len(commonPrefix(items[i-1].lp, items[i].lp)))
	}
	var out []string
	for i := 0; i < len(items); {
		j := i + 1
		if len(items[i].lp) >= best {
			for j < len(items) && len(items[j].lp) >= best && slices.Equal(items[j].lp[:best], items[i].lp[:best]) {
				j++
			}
		}
		if j-i == 1 {
			out = append(out, items[i].f)
		} else {
			members := make([]string, 0, j-i)
			for _, it := range items[i:j] {
				members = append(members, it.f)
			}
			out = append(out, wildcardOver(items[i].lp[:best], members))
		}
		i = j
	}
	return out
}
