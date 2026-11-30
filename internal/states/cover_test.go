package states

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/natsauth"
)

func TestCoverFilters(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
		wide bool
	}{
		{"single", []string{"evt.car.driving.started"}, []string{"evt.car.driving.started"}, false},
		{"duplicates", []string{"evt.a.b", "evt.a.b"}, []string{"evt.a.b"}, false},
		{"disjoint", []string{"evt.car.driving.stopped", "evt.car.driving.started"},
			[]string{"evt.car.driving.started", "evt.car.driving.stopped"}, false},
		{"subsumed by star", []string{"evt.car.driving.started", "evt.car.driving.*"}, []string{"evt.car.driving.*"}, false},
		{"subsumed by gt", []string{"evt.car.driving.started", "evt.car.*.stopped", "evt.car.>"}, []string{"evt.car.>"}, false},
		{"star inside star", []string{"evt.a.*.c", "evt.a.*.*"}, []string{"evt.a.*.*"}, false},
		{"partial overlap", []string{"evt.car.*.started", "evt.car.driving.*"}, []string{"evt.car.>"}, false},
		{"partial overlap merges into a wider one", []string{"evt.car.*.started", "evt.car.driving.*", "evt.car.x"},
			[]string{"evt.car.>"}, false},
		{"gt and literal parent do not overlap", []string{"evt.a", "evt.a.>"}, []string{"evt.a", "evt.a.>"}, false},
		{"different lengths do not overlap", []string{"evt.a.*", "evt.a.b.c"}, []string{"evt.a.*", "evt.a.b.c"}, false},
		{"overlap at the top", []string{"evt.*.x", "evt.y.*"}, []string{"evt.>"}, true},
		{"evt.> itself", []string{"evt.>", "evt.a.b"}, []string{"evt.>"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, wide := coverFilters(c.in)
			if !slices.Equal(got, c.want) || wide != c.wide {
				t.Fatalf("coverFilters(%q) = %q, wide %v; want %q, wide %v", c.in, got, wide, c.want, c.wide)
			}
			checkCover(t, c.in, got)
		})
	}
}

func TestOverlaps(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"evt.a", "evt.a", true},
		{"evt.a", "evt.b", false},
		{"evt.a", "evt.a.>", false},
		{"evt.a.b", "evt.a.>", true},
		{"evt.*.b", "evt.a.*", true},
		{"evt.*.b", "evt.a.c", false},
		{"evt.a.*", "evt.a.b.c", false},
		{"evt.>", "evt.x.y.z", true},
	}
	for _, c := range cases {
		if got := overlaps(c.a, c.b); got != c.want {
			t.Errorf("overlaps(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := overlaps(c.b, c.a); got != c.want {
			t.Errorf("overlaps(%q, %q) = %v, want %v", c.b, c.a, got, c.want)
		}
	}
}

// checkCover asserts the cover's invariants: every input is covered, no two cover filters overlap, the cap holds.
func checkCover(t *testing.T, in, cover []string) {
	t.Helper()
	if len(cover) > MaxCoverSubjects {
		t.Fatalf("cover has %d subjects, more than %d", len(cover), MaxCoverSubjects)
	}
	for _, f := range in {
		ok := false
		for _, c := range cover {
			if natsauth.Subset(f, c) {
				ok = true
				break
			}
		}
		if !ok {
			t.Fatalf("filter %q is not covered by %q", f, cover)
		}
	}
	for i := range cover {
		for j := i + 1; j < len(cover); j++ {
			if overlaps(cover[i], cover[j]) {
				t.Fatalf("cover filters %q and %q overlap", cover[i], cover[j])
			}
		}
	}
}

func TestCoverFiltersCap(t *testing.T) {
	// 4096 states × 8 filters: distinct literal subjects spread over domains and entities, some with wildcards.
	r := rand.New(rand.NewPCG(1, 2))
	var in []string
	for i := range 4096 * 8 {
		d, e := r.IntN(40), r.IntN(200)
		switch i % 5 {
		case 0:
			in = append(in, fmt.Sprintf("evt.d%d.e%d.*", d, e))
		case 1:
			in = append(in, fmt.Sprintf("evt.d%d.*.x%d", d, r.IntN(10)))
		default:
			in = append(in, fmt.Sprintf("evt.d%d.e%d.a%d", d, e, i))
		}
	}
	start := time.Now()
	got, wide := coverFilters(in)
	took := time.Since(start)
	checkCover(t, in, got)
	if wide {
		t.Fatalf("40 domains must not degenerate to evt.>: %q", got)
	}
	if len(got) != 40 {
		t.Fatalf("want one filter per domain, got %d: %q", len(got), got)
	}
	if took > 5*time.Second {
		t.Fatalf("cover of %d filters took %s", len(in), took)
	}
	t.Logf("%d filters → %d subjects in %s", len(in), len(got), took)
}

func TestCoverFiltersCapMergesLongestPrefixFirst(t *testing.T) {
	// 300 literal subjects under evt.a.b and 10 elsewhere: the cap merges evt.a.b.* first, keeping the rest literal.
	var in []string
	for i := range 300 {
		in = append(in, fmt.Sprintf("evt.a.b.s%d", i))
	}
	for i := range 10 {
		in = append(in, fmt.Sprintf("evt.other%d.x", i))
	}
	got, wide := coverFilters(in)
	checkCover(t, in, got)
	if wide || len(got) != 11 || !slices.Contains(got, "evt.a.b.>") || !slices.Contains(got, "evt.other3.x") {
		t.Fatalf("got %q (wide %v)", got, wide)
	}
}

func TestCoverFiltersCapDegenerates(t *testing.T) {
	// 300 different domains cannot fit 256 subjects below evt.: the cover becomes evt.> and is reported wide.
	var in []string
	for i := range 300 {
		in = append(in, fmt.Sprintf("evt.d%d.x", i))
	}
	got, wide := coverFilters(in)
	checkCover(t, in, got)
	if !wide || !slices.Equal(got, []string{"evt.>"}) {
		t.Fatalf("got %q (wide %v)", got, wide)
	}
}

func TestCoverFiltersRandomInvariants(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 9))
	toks := []string{"a", "b", "c", "*"}
	for range 300 {
		var in []string
		for range 1 + r.IntN(30) {
			n := 1 + r.IntN(4)
			f := "evt"
			for k := range n {
				tok := toks[r.IntN(len(toks))]
				if k == n-1 && r.IntN(5) == 0 {
					tok = ">"
				}
				f += "." + tok
			}
			in = append(in, f)
		}
		got, _ := coverFilters(in)
		checkCover(t, in, got)
		again, _ := coverFilters(slices.Clone(got))
		if !slices.Equal(again, got) {
			t.Fatalf("cover is not stable: %q → %q", got, again)
		}
	}
}
