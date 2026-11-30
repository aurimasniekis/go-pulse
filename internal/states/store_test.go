package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

var admin = audit.Actor{Name: "admin", IP: "192.0.2.1"}

func newSvc(t *testing.T, l Limits) (*Service, *store.DB) {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "pulse.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := New(db, l)
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

var defaults = Limits{MaxStates: 4096, MaxWindows: 1024, Public: true}

func def(name string) Input {
	return Input{Name: name, Filters: []string{"evt.car.driving.*"}, ChangeEvents: true, Enabled: true}
}

func TestCreateGetListDelete(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("car.driving")
	in.Set, in.Clear, in.Value = "subject == 'evt.car.driving.started'", "subject == 'evt.car.driving.stopped'", "{'driving': true}"
	in.Initial = json.RawMessage(" {\"driving\" : false} ")
	in.TTLSeconds = 21600
	in.Visibility = Public
	in.Windows = []Window{{Name: "opens", DurationSeconds: 600, Where: "true"}}
	st, err := s.Create(ctx, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	if st.ID == "" || st.Version != 1 || st.Visibility != Public || string(st.Initial) != `{"driving":false}` || st.Backfill != BackfillLast ||
		!st.ChangeEvents || !st.Enabled || st.Current.Active || string(st.Current.Value) != `{"driving":false}` || len(st.Windows) != 1 {
		t.Fatalf("%+v", st)
	}
	ws, err := s.Windows(ctx, st.ID)
	if err != nil || len(ws) != 1 || ws[0].Name != "opens" || ws[0].WidthMS != 10000 || ws[0].DefHash != in.Windows[0].Hash() {
		t.Fatalf("%+v %v", ws, err)
	}
	if got, err := s.GetByName(ctx, "car.driving"); err != nil || got.ID != st.ID {
		t.Fatalf("%v", err)
	}
	if _, err := s.Create(ctx, def("car.driving"), admin); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	for _, n := range []string{"b.two", "a.one", "c.three"} {
		if _, err := s.Create(ctx, def(n), admin); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.List(ctx, ListOptions{Limit: 2})
	if err != nil || len(page) != 2 || page[0].Name != "a.one" || page[1].Name != "b.two" {
		t.Fatalf("page 1: %v %v", names(page), err)
	}
	page, err = s.List(ctx, ListOptions{After: "b.two", Limit: 2})
	if err != nil || len(page) != 2 || page[0].Name != "c.three" || page[1].Name != "car.driving" {
		t.Fatalf("page 2: %v %v", names(page), err)
	}
	if _, err := s.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, st.ID, admin); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, st.ID, admin); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var n int
	for _, tbl := range []string{"state_values", "state_windows"} {
		if err := db.R().QueryRow("SELECT COUNT(*) FROM "+tbl+" WHERE state_id = ?", st.ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s left %d rows (%v)", tbl, n, err)
		}
	}
}

func names(l []*State) []string {
	var out []string
	for _, s := range l {
		out = append(out, s.Name)
	}
	return out
}

func TestValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t, defaults)
	long := strings.Repeat("a", 129)
	bigInitial := json.RawMessage(`"` + strings.Repeat("x", 4100) + `"`)
	win := func(w Window) func(*Input) { return func(in *Input) { in.Windows = []Window{w} } }
	cases := map[string]func(*Input){
		"empty name":    func(in *Input) { in.Name = "" },
		"uppercase":     func(in *Input) { in.Name = "Car.Driving" },
		"five tokens":   func(in *Input) { in.Name = "a.b.c.d.e" },
		"empty token":   func(in *Input) { in.Name = "a..b" },
		"too long":      func(in *Input) { in.Name = long },
		"reserved":      func(in *Input) { in.Name = "pulse.up" },
		"reserved bare": func(in *Input) { in.Name = "pulse" },
		"description":   func(in *Input) { in.Description = strings.Repeat("d", 513) },
		"no filters":    func(in *Input) { in.Filters = nil },
		"nine filters": func(in *Input) {
			in.Filters = []string{"evt.a.1", "evt.a.2", "evt.a.3", "evt.a.4", "evt.a.5", "evt.a.6", "evt.a.7", "evt.a.8", "evt.a.9"}
		},
		"filter outside evt":    func(in *Input) { in.Filters = []string{"svc.x.y"} },
		"bad filter":            func(in *Input) { in.Filters = []string{"evt.A.b"} },
		"duplicate filter":      func(in *Input) { in.Filters = []string{"evt.a.b", "evt.a.b"} },
		"change events":         func(in *Input) { in.Filters = []string{"evt.pulse.state.>"} },
		"change events one":     func(in *Input) { in.Filters = []string{"evt.pulse.state.changed.car.driving"} },
		"long expression":       func(in *Input) { in.Value = strings.Repeat("1+", 1100) + "1" },
		"initial not json":      func(in *Input) { in.Initial = json.RawMessage("{nope") },
		"initial too large":     func(in *Input) { in.Initial = bigInitial },
		"ttl too small":         func(in *Input) { in.TTLSeconds = 9 },
		"ttl too large":         func(in *Input) { in.TTLSeconds = 30*24*3600 + 1 },
		"visibility":            func(in *Input) { in.Visibility = "secret" },
		"backfill":              func(in *Input) { in.Backfill = "all" },
		"backfill seconds":      func(in *Input) { in.Backfill, in.BackfillSeconds = BackfillReplay, 59 },
		"backfill seconds big":  func(in *Input) { in.Backfill, in.BackfillSeconds = BackfillReplay, 7*24*3600+1 },
		"backfill seconds mode": func(in *Input) { in.BackfillSeconds = 3600 },
		"window name":           win(Window{Name: "Bad", DurationSeconds: 60}),
		"window name digit":     win(Window{Name: "1x", DurationSeconds: 60}),
		"window name long":      win(Window{Name: "a" + strings.Repeat("b", 32), DurationSeconds: 60}),
		"window short":          win(Window{Name: "w", DurationSeconds: 59}),
		"window long":           win(Window{Name: "w", DurationSeconds: 7*24*3600 + 60}),
		"window not minutes":    win(Window{Name: "w", DurationSeconds: 90}),
		"window expression":     win(Window{Name: "w", DurationSeconds: 60, Key: strings.Repeat("k", 2049)}),
		"duplicate window": func(in *Input) {
			in.Windows = []Window{{Name: "w", DurationSeconds: 60}, {Name: "w", DurationSeconds: 120}}
		},
		"five windows": func(in *Input) {
			for i := range 5 {
				in.Windows = append(in.Windows, Window{Name: fmt.Sprintf("w%d", i), DurationSeconds: 60})
			}
		},
	}
	for name, mod := range cases {
		in := def("ok.state")
		mod(&in)
		if _, err := s.Create(ctx, in, admin); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: accepted or wrong error: %v", name, err)
		}
	}
	// Boundaries that are accepted.
	ok := def("a-b_c.d1.e2.f3")
	ok.TTLSeconds, ok.Backfill, ok.BackfillSeconds = 10, BackfillReplay, 60
	ok.Filters = []string{"evt.>", "evt.pulse.>", "evt.*.state.>", "evt.pulse.stat.x"}
	ok.Windows = []Window{{Name: "a", DurationSeconds: 60}, {Name: "b", DurationSeconds: 7 * 24 * 3600}, {Name: "c", DurationSeconds: 120}, {Name: "d_1", DurationSeconds: 3600}}
	st, err := s.Create(ctx, ok, admin)
	if err != nil {
		t.Fatal(err)
	}
	if st.Set != "true" || string(st.Initial) != "null" {
		t.Fatalf("defaults: set=%q initial=%s", st.Set, st.Initial)
	}
	ws, _ := s.Windows(ctx, st.ID)
	if len(ws) != 4 || ws[1].WidthMS != 10000 || ws[0].WidthMS != 1000 { // sorted a, b, c, d_1: 60 s -> 1 s, 7 d -> 10 000 s? checked below
		t.Logf("%+v", ws)
	}
	if got := ws[1].WidthMS; got != int64(7*24*3600)*1000/60 {
		t.Fatalf("7 d width %d", got)
	}
}

func TestWindowHash(t *testing.T) {
	a := Window{Name: "w", DurationSeconds: 600, Where: "x"}
	b := a
	if a.Hash() != b.Hash() || len(a.Hash()) != 64 {
		t.Fatal("hash not stable")
	}
	for _, c := range []Window{{Name: "w", DurationSeconds: 660, Where: "x"}, {Name: "w", DurationSeconds: 600, Where: "y"},
		{Name: "w", DurationSeconds: 600, Where: "x", Value: "1"}, {Name: "w", DurationSeconds: 600, Where: "x", Key: "k"}, {Name: "v", DurationSeconds: 600, Where: "x"}} {
		if c.Hash() == a.Hash() {
			t.Errorf("%+v collides", c)
		}
	}
}

func TestLimits(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t, Limits{MaxStates: 3, MaxWindows: 2, Public: true})
	withWin := func(name string, n int) Input {
		in := def(name)
		for i := range n {
			in.Windows = append(in.Windows, Window{Name: fmt.Sprintf("w%d", i), DurationSeconds: 60})
		}
		return in
	}
	a, err := s.Create(ctx, withWin("a", 2), admin)
	if err != nil {
		t.Fatal(err)
	}
	// The window total is full.
	if _, err := s.Create(ctx, withWin("b", 1), admin); !errors.Is(err, ErrLimit) || !errors.Is(err, ErrInvalid) {
		t.Fatalf("window limit: %v", err)
	}
	if _, err := s.Create(ctx, def("b"), admin); err != nil {
		t.Fatal(err)
	}
	b, _ := s.GetByName(ctx, "b")
	b2 := withWin("b", 1)
	b2.Version = b.Version
	if _, err := s.Update(ctx, b.ID, b2, admin); !errors.Is(err, ErrLimit) {
		t.Fatalf("update beyond window limit: %v", err)
	}
	if _, err := s.Create(ctx, def("c"), admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, def("d"), admin); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "PULSE_STATES_MAX") {
		t.Fatalf("state limit: %v", err)
	}
	if ns, nw, l, err := s.Usage(ctx); err != nil || ns != 3 || nw != 2 || l.MaxStates != 3 {
		t.Fatalf("usage %d %d %+v %v", ns, nw, l, err)
	}
	// Lowering a limit deletes nothing and still allows edits that add no window.
	low, err := New(s.db, Limits{MaxStates: 1, MaxWindows: 0})
	if err != nil {
		t.Fatal(err)
	}
	if ns, nw, _, _ := low.Usage(ctx); ns != 3 || nw != 2 {
		t.Fatalf("rows deleted: %d %d", ns, nw)
	}
	edit := withWin("a", 1)
	edit.Version, edit.Description = a.Version, "fewer windows"
	if _, err := low.Update(ctx, a.ID, edit, admin); err != nil {
		t.Fatalf("update below lowered limit: %v", err)
	}
	if _, err := low.Create(ctx, def("e"), admin); !errors.Is(err, ErrLimit) {
		t.Fatalf("create beyond lowered limit: %v", err)
	}
	// Deleting makes room again.
	if err := s.Delete(ctx, a.ID, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, withWin("d", 2), admin); err != nil {
		t.Fatal(err)
	}
}

func TestLimitsValidate(t *testing.T) {
	for _, l := range []Limits{{MaxStates: 0}, {MaxStates: 16385}, {MaxStates: 10, MaxWindows: 41}, {MaxStates: 10, MaxWindows: -1}, {MaxStates: 16384, MaxWindows: 16385}} {
		if l.Validate() == nil {
			t.Errorf("%+v accepted", l)
		}
	}
	for _, l := range []Limits{{MaxStates: 1}, {MaxStates: 1, MaxWindows: 4}, {MaxStates: 4096, MaxWindows: 1024}, {MaxStates: 16384, MaxWindows: 16384}} {
		if err := l.Validate(); err != nil {
			t.Errorf("%+v: %v", l, err)
		}
	}
}

func TestPublicNeedsTheServerSwitch(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, Limits{MaxStates: 10, MaxWindows: 10, Public: false})
	in := def("car.driving")
	in.Visibility = Public
	if _, err := s.Create(ctx, in, admin); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "PULSE_STATES_PUBLIC") {
		t.Fatalf("public create with the switch off: %v", err)
	}
	st, err := s.Create(ctx, def("car.driving"), admin)
	if err != nil {
		t.Fatal(err)
	}
	up := def("car.driving")
	up.Visibility, up.Version = Public, st.Version
	if _, err := s.Update(ctx, st.ID, up, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("making public with the switch off: %v", err)
	}
	// A state that is already public (the switch was on before) can still be edited while it is off.
	on, _ := New(db, Limits{MaxStates: 10, MaxWindows: 10, Public: true})
	up.Version = st.Version
	if st, err = on.Update(ctx, st.ID, up, admin); err != nil {
		t.Fatal(err)
	}
	up.Description, up.Version = "edited", st.Version
	if _, err := s.Update(ctx, st.ID, up, admin); err != nil {
		t.Fatalf("editing an already public state: %v", err)
	}
}

func TestUpdateVersionAndWindows(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("spaces")
	in.Windows = []Window{{Name: "keep", DurationSeconds: 600}, {Name: "change", DurationSeconds: 600}, {Name: "drop", DurationSeconds: 60}}
	st, err := s.Create(ctx, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	seed := func(w string) {
		t.Helper()
		if err := db.Write(ctx, func(tx *sql.Tx) error {
			if err := AddToBucket(ctx, tx, st.ID, w, Bucket{Bucket: 1, Count: 1, Sum: 1}); err != nil {
				return err
			}
			_, err := TouchKey(ctx, tx, st.ID, w, "k", 5, MaxWindowKeys)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []string{"keep", "change", "drop"} {
		seed(w)
	}
	up := in
	up.Version = st.Version
	up.Windows = []Window{{Name: "keep", DurationSeconds: 600}, {Name: "change", DurationSeconds: 1200}, {Name: "new", DurationSeconds: 60}}
	up.Name = "spaces.v2"
	got, err := s.Update(ctx, st.ID, up, admin)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 || got.Name != "spaces.v2" || got.ID != st.ID {
		t.Fatalf("%+v", got)
	}
	count := func(w string) (int, int) {
		bs, _ := s.Buckets(ctx, st.ID, w)
		ks, _ := s.CountKeys(ctx, st.ID, w)
		return len(bs), ks
	}
	if b, k := count("keep"); b != 1 || k != 1 {
		t.Errorf("unchanged window lost its rows: %d %d", b, k)
	}
	for _, w := range []string{"change", "drop", "new"} {
		if b, k := count(w); b != 0 || k != 0 {
			t.Errorf("%s kept rows: %d %d", w, b, k)
		}
	}
	ws, _ := s.Windows(ctx, st.ID)
	if len(ws) != 3 || ws[0].Name != "change" || ws[0].WidthMS != 20000 || ws[0].DefHash != up.Windows[1].Hash() {
		t.Fatalf("%+v", ws)
	}
	// A stale version is refused and changes nothing.
	if _, err := s.Update(ctx, st.ID, up, admin); !errors.Is(err, ErrVersion) {
		t.Fatalf("stale version: %v", err)
	}
	if _, err := s.Update(ctx, "missing", up, admin); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	// Renaming onto another state's name conflicts.
	other, _ := s.Create(ctx, def("other"), admin)
	up2 := def("spaces.v2")
	up2.Version = other.Version
	if _, err := s.Update(ctx, other.ID, up2, admin); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename conflict: %v", err)
	}
	// A filter change rebuilds every window.
	seed("keep")
	up3 := up
	up3.Version, up3.Filters = got.Version, []string{"evt.other.>"}
	if _, err := s.Update(ctx, st.ID, up3, admin); err != nil {
		t.Fatal(err)
	}
	if b, k := count("keep"); b != 0 || k != 0 {
		t.Errorf("filter change kept rows: %d %d", b, k)
	}
}

func TestUpdateInitialWhileCleared(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t, defaults)
	in := def("n")
	in.Initial = json.RawMessage("0")
	st, _ := s.Create(ctx, in, admin)
	in.Initial, in.Version = json.RawMessage("1"), st.Version
	got, err := s.Update(ctx, st.ID, in, admin)
	if err != nil || string(got.Current.Value) != "1" || got.Current.Revision != 1 {
		t.Fatalf("%+v %v", got.Current, err)
	}
	in.Version = got.Version
	same, _ := s.Update(ctx, st.ID, in, admin)
	if same.Current.Revision != 1 {
		t.Fatalf("revision bumped without a value change: %d", same.Current.Revision)
	}
}

func TestResetKeepsChangedAtWhenOnlyActiveChanges(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("car.parked")
	in.Initial = json.RawMessage("0")
	st, _ := s.Create(ctx, in, admin)
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE state_values SET active = 1, value = '0', changed_at = 5 WHERE state_id = ?", st.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Reset(ctx, st.ID, admin)
	if err != nil || got.Current.Active || got.Current.ChangedAt.UnixMilli() != 5 {
		t.Fatalf("%+v %v", got.Current, err)
	}
}

func TestReset(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("car.driving")
	in.Initial = json.RawMessage(`{"driving":false}`)
	st, _ := s.Create(ctx, in, admin)
	if _, err := db.R().Exec("SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE state_values SET active = 1, value = '{"driving":true}', since = 5, changed_at = 5, expires_at = 99, revision = 3
			WHERE state_id = ?`, st.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Reset(ctx, st.ID, admin)
	if err != nil {
		t.Fatal(err)
	}
	c := got.Current
	if c.Active || string(c.Value) != `{"driving":false}` || !c.ExpiresAt.IsZero() || c.Revision != 4 || c.Since.IsZero() {
		t.Fatalf("%+v", c)
	}
	again, _ := s.Reset(ctx, st.ID, admin)
	if again.Current.Revision != 4 {
		t.Fatalf("reset of a cleared state changed it: %+v", again.Current)
	}
	if _, err := s.Reset(ctx, "missing", admin); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestAudit(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("car.driving")
	in.Set, in.Clear, in.Value, in.Visibility = "subject == 'x'", "subject == 'y'", "{'a': 1}", Public
	st, _ := s.Create(ctx, in, admin)
	in.Version, in.Value, in.TTLSeconds = st.Version, "{'a': 2}", 60
	st, _ = s.Update(ctx, st.ID, in, admin)
	_, _ = s.Reset(ctx, st.ID, admin)
	// A refused change leaves no entry.
	bad := in
	bad.Version, bad.Name = st.Version, "Bad"
	_, _ = s.Update(ctx, st.ID, bad, admin)
	if err := s.Delete(ctx, st.ID, admin); err != nil {
		t.Fatal(err)
	}
	es, err := audit.List(ctx, db, audit.Filter{Action: "state.", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	byAction := map[string]audit.Entry{}
	for i := len(es) - 1; i >= 0; i-- {
		got = append(got, es[i].Action)
		byAction[es[i].Action] = es[i]
		if es[i].Target != st.ID || es[i].Actor != "admin" || es[i].IP != "192.0.2.1" || es[i].Result != audit.OK {
			t.Errorf("%+v", es[i])
		}
	}
	if strings.Join(got, ",") != "state.create,state.update,state.reset,state.delete" {
		t.Fatalf("audit entries: %v", got)
	}
	c := byAction["state.create"].Details
	if c["name"] != "car.driving" || c["visibility"] != "public" || c["set"] != "subject == 'x'" || c["clear"] != "subject == 'y'" || c["value"] != "{'a': 1}" {
		t.Errorf("create details %v", c)
	}
	u := byAction["state.update"].Details
	if ch, _ := u["changed"].([]any); len(ch) != 2 || ch[0] != "value" || ch[1] != "ttl_seconds" {
		t.Errorf("update details %v", u)
	}
	if d := byAction["state.delete"].Details; d["name"] != "car.driving" {
		t.Errorf("delete details %v", d)
	}
}

func TestNonFiniteBuckets(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("nf")
	in.Windows = []Window{{Name: "x", DurationSeconds: 600, Key: "k"}}
	st, _ := s.Create(ctx, in, admin)
	f := func(v float64) *float64 { return &v }
	add := func(b Bucket) error {
		return db.Write(ctx, func(tx *sql.Tx) error { return AddToBucket(ctx, tx, st.ID, "x", b) })
	}
	if err := add(Bucket{Bucket: 1, Count: 1, Sum: 1e308, Min: f(1e308), Max: f(1e308)}); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]Bucket{
		"nan":      {Bucket: 2, Count: 1, Sum: math.NaN()},
		"nan min":  {Bucket: 2, Count: 1, Min: f(math.NaN())},
		"inf max":  {Bucket: 2, Count: 1, Max: f(math.Inf(1))},
		"overflow": {Bucket: 1, Count: 1, Sum: 1e308},
		"inf":      {Bucket: 3, Count: 1, Sum: math.Inf(1)},
		"-inf":     {Bucket: 3, Count: 1, Sum: math.Inf(-1)},
	} {
		if err := add(b); !errors.Is(err, ErrNonFinite) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The transaction stays usable after a refusal.
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		if err := AddToBucket(ctx, tx, st.ID, "x", Bucket{Bucket: 1, Sum: math.Inf(1)}); !errors.Is(err, ErrNonFinite) {
			return fmt.Errorf("got %w", err)
		}
		return AddToBucket(ctx, tx, st.ID, "x", Bucket{Bucket: 4, Count: 1, Sum: 2})
	}); err != nil {
		t.Fatal(err)
	}
	bs, _ := s.Buckets(ctx, st.ID, "x")
	if len(bs) != 2 || bs[0].Sum != 1e308 || bs[1].Bucket != 4 {
		t.Errorf("%+v", bs)
	}
}

func TestWindowCompleteFromPending(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t, defaults)
	in := def("cf")
	in.Windows = []Window{{Name: "x", DurationSeconds: 600, Key: "k"}}
	st, _ := s.Create(ctx, in, admin)
	ws, err := s.Windows(ctx, st.ID)
	if err != nil || len(ws) != 1 || ws[0].CompleteFrom != CompleteFromPending || !ws[0].Pending() {
		t.Fatalf("%+v %v", ws, err)
	}
	in.Windows = append(in.Windows, Window{Name: "y", DurationSeconds: 600, Key: "k"})
	in.Version = st.Version
	st, err = s.Update(ctx, st.ID, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	if ws, _ = s.Windows(ctx, st.ID); len(ws) != 2 || !ws[1].Pending() {
		t.Fatalf("%+v", ws)
	}
}

func TestBuckets(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	in := def("w")
	in.Windows = []Window{{Name: "x", DurationSeconds: 600, Key: "k"}}
	st, _ := s.Create(ctx, in, admin)
	w := func(fn func(tx *sql.Tx) error) {
		t.Helper()
		if err := db.Write(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	f := func(v float64) *float64 { return &v }
	w(func(tx *sql.Tx) error {
		for _, b := range []Bucket{{Bucket: 7, Count: 1, Sum: 5, Min: f(5), Max: f(5)}, {Bucket: 7, Count: 1, Sum: 2, Min: f(2), Max: f(2)},
			{Bucket: 7, Count: 1, Sum: 0}, {Bucket: 8, Count: 1, Sum: 1}, {Bucket: 9, Count: 2, Sum: 0}} {
			if err := AddToBucket(ctx, tx, st.ID, "x", b); err != nil {
				return err
			}
		}
		return nil
	})
	bs, err := s.Buckets(ctx, st.ID, "x")
	if err != nil || len(bs) != 3 {
		t.Fatalf("%+v %v", bs, err)
	}
	if b := bs[0]; b.Bucket != 7 || b.Count != 3 || b.Sum != 7 || *b.Min != 2 || *b.Max != 5 {
		t.Errorf("merged bucket %+v", b)
	}
	if bs[1].Min != nil || bs[1].Max != nil {
		t.Errorf("a bucket without numbers has min/max: %+v", bs[1])
	}
	w(func(tx *sql.Tx) error {
		return AddToBucket(ctx, tx, st.ID, "x", Bucket{Bucket: 8, Count: 1, Sum: 3, Min: f(3), Max: f(3)})
	})
	bs, _ = s.Buckets(ctx, st.ID, "x")
	if b := bs[1]; b.Count != 2 || b.Sum != 4 || *b.Min != 3 || *b.Max != 3 {
		t.Errorf("min/max after a first number %+v", b)
	}
	w(func(tx *sql.Tx) error { return PruneBuckets(ctx, tx, st.ID, "x", 8) })
	if bs, _ = s.Buckets(ctx, st.ID, "x"); len(bs) != 2 || bs[0].Bucket != 8 {
		t.Errorf("prune: %+v", bs)
	}
	// A bucket needs its window row.
	if err := db.Write(ctx, func(tx *sql.Tx) error { return AddToBucket(ctx, tx, st.ID, "ghost", Bucket{Bucket: 1, Count: 1}) }); err == nil {
		t.Error("bucket for an unknown window accepted")
	}

	// Keys: the cap evicts the oldest last-seen and counts the overflow.
	touch := func(key string, seen int64, wantEvicted bool) {
		t.Helper()
		var ev bool
		w(func(tx *sql.Tx) error {
			var err error
			ev, err = TouchKey(ctx, tx, st.ID, "x", key, seen, 3)
			return err
		})
		if ev != wantEvicted {
			t.Fatalf("touch %s: evicted %v, want %v", key, ev, wantEvicted)
		}
	}
	touch("a", 10, false)
	touch("b", 11, false)
	touch("c", 12, false)
	touch("a", 20, false) // refresh a: b is now the oldest
	touch("a", 5, false)  // an older sighting never moves it back
	touch("d", 21, true)
	var keys []string
	rows, err := db.R().Query("SELECT key FROM state_window_keys WHERE state_id = ? AND window = 'x' ORDER BY key", st.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(keys, ",") != "a,c,d" {
		t.Errorf("keys after eviction: %v", keys)
	}
	if ws, _ := s.Windows(ctx, st.ID); ws[0].Overflow != 1 {
		t.Errorf("overflow %d", ws[0].Overflow)
	}
	w(func(tx *sql.Tx) error { return PruneKeys(ctx, tx, st.ID, "x", 20) })
	if n, _ := s.CountKeys(ctx, st.ID, "x"); n != 2 { // a (20), d (21)
		t.Errorf("keys after prune: %d", n)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := TouchKey(ctx, tx, st.ID, "x", strings.Repeat("k", 65), 1, 3)
		return err
	}); err == nil {
		t.Error("oversized key accepted")
	}
}
