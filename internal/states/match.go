package states

import (
	"slices"
	"strings"
)

// subjectTrie maps subjects to the states whose filters match them (design §5.1): the cost of matching an event grows
// with the states that match it, not with the number of states.
type subjectTrie struct {
	kids map[string]*subjectTrie
	here []string // states with a filter ending at this node
	gt   []string // states with a filter "<this prefix>.>"
}

func (t *subjectTrie) add(filter, id string) {
	n := t
	toks := strings.Split(filter, ".")
	for i, tok := range toks {
		if tok == ">" && i == len(toks)-1 {
			n.gt = append(n.gt, id)
			return
		}
		if n.kids == nil {
			n.kids = map[string]*subjectTrie{}
		}
		c := n.kids[tok]
		if c == nil {
			c = &subjectTrie{}
			n.kids[tok] = c
		}
		n = c
	}
	n.here = append(n.here, id)
}

// match returns the IDs of the states with a filter matching subject, without duplicates (unordered).
func (t *subjectTrie) match(subject string) []string {
	toks := strings.Split(subject, ".")
	var out []string
	var walk func(n *subjectTrie, i int)
	walk = func(n *subjectTrie, i int) {
		if i == len(toks) {
			out = append(out, n.here...)
			return
		}
		out = append(out, n.gt...)
		if c := n.kids[toks[i]]; c != nil {
			walk(c, i+1)
		}
		if c := n.kids["*"]; c != nil {
			walk(c, i+1)
		}
	}
	walk(t, 0)
	slices.Sort(out)
	return slices.Compact(out)
}
