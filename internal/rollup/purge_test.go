package rollup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
)

// snapshot renders every rollup row and subject index entry of EVENTS, sorted.
func snapshot(t *testing.T, db *store.DB) []string {
	t.Helper()
	var out []string
	for _, r := range All {
		out = append(out, rollupRows(t, db, r.Table)...)
	}
	rows, err := db.R().Query("SELECT subject, first_seen, last_seen, last_seq, last_type, msgs, bytes FROM subjects WHERE stream = 'EVENTS'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s, typ string
		var first, last, seq, m, by int64
		if err := rows.Scan(&s, &first, &last, &seq, &typ, &m, &by); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("subject %s first=%d last=%d seq=%d type=%s msgs=%d bytes=%d", s, first, last, seq, typ, m, by))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func rollupRows(t *testing.T, db *store.DB, table string) []string {
	t.Helper()
	rows, err := db.R().Query("SELECT dim, key, bucket, msgs, bytes FROM " + table + " WHERE stream = 'EVENTS'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var dim, key string
		var b, m, by int64
		if err := rows.Scan(&dim, &key, &b, &m, &by); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %q %d msgs=%d bytes=%d", table, dim, key, b, m, by))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// rebuild counts the stream as it is now into a fresh database, up to sequence upto.
func (f *fx) rebuild(t *testing.T, upto uint64) []string {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "rebuild.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := &fx{js: f.js, db: db}
	_, stop := g.start(t, Options{})
	g.waitCheckpoint(t, upto)
	stop()
	return snapshot(t, db)
}

// sentinel publishes one event outside every test filter and returns its sequence: an engine whose checkpoint reached
// it has counted everything before.
func (f *fx) sentinel(t *testing.T) uint64 {
	t.Helper()
	a, err := f.js.Publish(context.Background(), "evt.zz.sentinel.x", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	return a.Sequence
}

func (f *fx) stored(t *testing.T, filter string) map[string]uint64 {
	t.Helper()
	s, err := f.js.Stream(context.Background(), streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(context.Background(), jetstream.WithSubjectFilter(filter))
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Subjects == nil {
		return map[string]uint64{}
	}
	return info.State.Subjects
}

func diff(a, b []string) string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, "- "+x)
		}
	}
	for _, x := range b {
		if !slices.Contains(a, x) {
			out = append(out, "+ "+x)
		}
	}
	return strings.Join(out, "\n")
}

func (f *fx) seed(t *testing.T) {
	t.Helper()
	f.pub(t, "evt.home.door.opened", "home.door.opened.v1", `{"door":"front"}`, 12)
	f.pub(t, "evt.home.light.on", "home.light.on.v1", `{}`, 7)
	f.pub(t, "evt.home.light.off", "", "raw", 3)
	f.pub(t, "evt.work.build.done", "work.build.done.v1", `{"ok":true}`, 9)
	f.pub(t, "evt.home.door.opened", "home.door.opened.v2", `{"door":"back"}`, 4)
}

func TestPurgeMatchesRebuild(t *testing.T) {
	purgeBatchMsgs = 5 // several batches per deletion
	t.Cleanup(func() { purgeBatchMsgs = 5000 })
	for _, c := range []struct {
		name      string
		spec      func(cut time.Time) PurgeSpec
		deleted   uint64
		removed   int
		wantAfter map[string]uint64
	}{
		{"filter", func(time.Time) PurgeSpec { return PurgeSpec{Filter: "evt.home.light.>"} }, 9 + 5, 2,
			map[string]uint64{"evt.home.door.opened": 16 + 2, "evt.work.build.done": 9 + 2}},
		{"wildcard token", func(time.Time) PurgeSpec { return PurgeSpec{Filter: "evt.*.door.*"} }, 18, 1,
			map[string]uint64{"evt.home.light.on": 7 + 2, "evt.home.light.off": 3 + 2, "evt.work.build.done": 11}},
		{"before", func(cut time.Time) PurgeSpec { return PurgeSpec{Filter: "evt.home.>", Before: cut} }, 26, 0,
			map[string]uint64{"evt.home.door.opened": 2, "evt.home.light.on": 2, "evt.home.light.off": 2, "evt.work.build.done": 11}},
		{"keep", func(time.Time) PurgeSpec { return PurgeSpec{Filter: "evt.>", Keep: 3} }, 18 - 3 + 9 - 3 + 5 - 3 + 11 - 3, 0,
			map[string]uint64{"evt.home.door.opened": 3, "evt.home.light.on": 3, "evt.home.light.off": 3, "evt.work.build.done": 3}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			f.seed(t)
			e, stop := f.start(t, Options{})
			defer stop()
			f.waitCheckpoint(t, 35)
			time.Sleep(1100 * time.Millisecond) // the cutoff falls between whole seconds of stream time
			cut := time.Now()
			time.Sleep(50 * time.Millisecond)
			for _, s := range []string{"evt.home.door.opened", "evt.home.light.on", "evt.home.light.off", "evt.work.build.done"} {
				f.pub(t, s, "late.v1", "{}", 2)
			}
			f.waitCheckpoint(t, 43)

			spec := c.spec(cut)
			pv, err := e.Preview(ctx, streams.Events, spec)
			if err != nil || pv.Events != c.deleted {
				t.Fatalf("preview %+v %v, want %d", pv, err, c.deleted)
			}
			res, err := e.Purge(ctx, streams.Events, spec)
			if err != nil {
				t.Fatal(err)
			}
			if res.Deleted != c.deleted || res.SubjectsRemoved != c.removed || res.Batches < 2 {
				t.Fatalf("result %+v, want %d deleted, %d removed", res, c.deleted, c.removed)
			}
			got := f.stored(t, "evt.>")
			delete(got, "evt.zz.sentinel.x")
			if fmt.Sprint(got) != fmt.Sprint(c.wantAfter) {
				t.Fatalf("stored %v want %v", got, c.wantAfter)
			}
			// The worker resumed: new events count, and the derived data equals a count of what is left.
			last := f.sentinel(t)
			f.waitCheckpoint(t, last)
			stop()
			after, fresh := snapshot(t, f.db), f.rebuild(t, last)
			if d := diff(fresh, after); d != "" {
				t.Fatalf("rollups differ from a rebuild (-rebuild +corrected):\n%s", d)
			}
			var n int
			_ = f.db.R().QueryRow("SELECT COUNT(*) FROM event_purge_batches").Scan(&n)
			if n != 0 {
				t.Fatal("journal not empty")
			}
		})
	}
}

func TestPurgeRemovesEmptySubjects(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.seed(t)
	e, stop := f.start(t, Options{})
	defer stop()
	f.waitCheckpoint(t, 35)
	before := e.cache.Series(streams.Events, time.Now().Add(-time.Hour).Unix(), time.Now().Unix()+60)
	res, err := e.Purge(ctx, streams.Events, PurgeSpec{Filter: "evt.home.>"})
	if err != nil || res.Deleted != 26 || res.SubjectsRemoved != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := e.Subject(ctx, streams.Events, "evt.home.door.opened"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("subject still indexed: %v", err)
	}
	roots, err := e.Children(ctx, streams.Events, "evt")
	if err != nil || len(roots) != 1 || roots[0].Token != "work" || roots[0].Msgs != 9 {
		t.Fatalf("tree %+v %v", roots, err)
	}
	if got := f.sum(t, "rollup_1h", "p2", "evt.home"); got != 0 {
		t.Fatalf("evt.home still counted: %d", got)
	}
	if got := f.sum(t, "rollup_1d", DimTotal, ""); got != 9 {
		t.Fatalf("total %d", got)
	}
	after := e.cache.Series(streams.Events, time.Now().Add(-time.Hour).Unix(), time.Now().Unix()+60)
	if sumPoints(before) != 35 || sumPoints(after) != 9 {
		t.Fatalf("minute cache %d -> %d", sumPoints(before), sumPoints(after))
	}
}

// Events the worker has not counted yet (after its checkpoint) are deleted without a correction and never counted.
func TestPurgeUncountedEvents(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.seed(t)
	_, stop := f.start(t, Options{})
	f.waitCheckpoint(t, 35)
	stop()
	f.pub(t, "evt.home.door.opened", "home.door.opened.v3", "{}", 5)
	f.pub(t, "evt.home.light.dim", "", "{}", 2)
	e := New(f.js, f.db, Options{Streams: []string{streams.Events}}) // not running: the checkpoint stays at 35
	res, err := e.Purge(ctx, streams.Events, PurgeSpec{Filter: "evt.home.>", Keep: 1})
	if err != nil || res.Deleted != 21+7+3+2-4 {
		t.Fatalf("%+v %v", res, err)
	}
	_, stop = f.start(t, Options{})
	last := f.sentinel(t)
	f.waitCheckpoint(t, last)
	stop()
	if d := diff(f.rebuild(t, last), snapshot(t, f.db)); d != "" {
		t.Fatalf("rollups differ from a rebuild:\n%s", d)
	}
}

func TestPurgeCrashRecovery(t *testing.T) {
	purgeBatchMsgs = 4
	t.Cleanup(func() { purgeBatchMsgs = 5000 })
	for _, point := range []string{"journaled", "purged"} {
		t.Run(point, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			f.seed(t)
			batches := 0
			e, stop := f.start(t, Options{crash: func(p string) bool {
				if p == "journaled" {
					batches++
				}
				return p == point && batches == 2
			}})
			f.waitCheckpoint(t, 35)
			if _, err := e.Purge(ctx, streams.Events, PurgeSpec{Filter: "evt.home.door.>"}); !errors.Is(err, errCrashed) {
				t.Fatalf("crash: %v", err)
			}
			stop() // the process dies: the paused worker never resumes
			var n int
			_ = f.db.R().QueryRow("SELECT COUNT(*) FROM event_purge_batches").Scan(&n)
			if n != 1 {
				t.Fatalf("journal rows %d", n)
			}
			// Restart: the worker finishes the batch before it counts again. The first batch is gone, the second is
			// finished, the rest of the filter stays (a deletion stops at a crash).
			_, stop = f.start(t, Options{})
			last := f.sentinel(t)
			f.waitCheckpoint(t, last)
			stop()
			if got := f.stored(t, "evt.home.door.>")["evt.home.door.opened"]; got != 16-8 {
				t.Fatalf("left %d", got)
			}
			if d := diff(f.rebuild(t, last), snapshot(t, f.db)); d != "" {
				t.Fatalf("rollups differ from a rebuild:\n%s", d)
			}
			_ = f.db.R().QueryRow("SELECT COUNT(*) FROM event_purge_batches").Scan(&n)
			var audits int
			_ = f.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = 'events.delete.recover'").Scan(&audits)
			if n != 0 || audits != 1 {
				t.Fatalf("journal %d audit %d", n, audits)
			}
		})
	}
}

// A scan that times out before it reads what the plan expects stops incomplete: nothing it did not commit is counted
// as deleted, the journal is empty and the rollups still match a rebuild once the worker counts again.
func TestPurgeScanTimeout(t *testing.T) {
	old := purgeScanWait
	purgeScanWait = time.Nanosecond // the first wait for a message ends before the server delivers it
	t.Cleanup(func() { purgeScanWait = old })
	f := setup(t)
	ctx := context.Background()
	f.seed(t)
	e, stop := f.start(t, Options{})
	f.waitCheckpoint(t, 35)
	stop()
	before := f.stored(t, "evt.home.>")
	res, err := e.Purge(ctx, streams.Events, PurgeSpec{Filter: "evt.home.>"})
	if !errors.Is(err, ErrPurgeIncomplete) {
		t.Fatalf("want ErrPurgeIncomplete, got %+v %v", res, err)
	}
	var stored uint64
	for _, n := range f.stored(t, "evt.home.>") {
		stored += n
	}
	var was uint64
	for _, n := range before {
		was += n
	}
	if res.Deleted != was-stored {
		t.Fatalf("deleted %d but the stream lost %d", res.Deleted, was-stored)
	}
	var n int
	_ = f.db.R().QueryRow("SELECT COUNT(*) FROM event_purge_batches").Scan(&n)
	if n != 0 {
		t.Fatalf("journal rows %d", n)
	}
	_, stop = f.start(t, Options{})
	last := f.sentinel(t)
	f.waitCheckpoint(t, last)
	stop()
	if d := diff(f.rebuild(t, last), snapshot(t, f.db)); d != "" {
		t.Fatalf("rollups differ from a rebuild:\n%s", d)
	}
}

func TestPurgeBusyAndPreview(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.seed(t)
	e := New(f.js, f.db, Options{Streams: []string{streams.Events}})
	e.purgeMu.Lock()
	if _, err := e.Purge(ctx, streams.Events, PurgeSpec{Filter: "evt.>"}); !errors.Is(err, ErrPurgeBusy) {
		t.Fatalf("busy: %v", err)
	}
	e.purgeMu.Unlock()
	pv, err := e.Preview(ctx, streams.Events, PurgeSpec{Filter: "evt.home.>", Keep: 5})
	if err != nil || pv.Events != 11+2 || pv.SubjectsTotal != 3 || pv.Truncated || len(pv.Subjects) != 3 {
		t.Fatalf("%+v %v", pv, err)
	}
	if s := pv.Subjects[0]; s.Subject != "evt.home.door.opened" || s.Stored != 16 || *s.Deleted != 11 {
		t.Fatalf("first %+v", s)
	}
	pv, err = e.Preview(ctx, streams.Events, PurgeSpec{Filter: "evt.home.>", Before: time.Now().Add(-time.Hour)})
	if err != nil || pv.Events != 0 || pv.Subjects[0].Deleted != nil {
		t.Fatalf("old cutoff %+v %v", pv, err)
	}
	pv, err = e.Preview(ctx, streams.Events, PurgeSpec{Filter: "evt.nothing.>"})
	if err != nil || pv.Events != 0 || len(pv.Subjects) != 0 {
		t.Fatalf("no match %+v %v", pv, err)
	}
	res, err := e.Purge(ctx, streams.Events, PurgeSpec{Filter: "evt.nothing.>"})
	if err != nil || res.Deleted != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}
