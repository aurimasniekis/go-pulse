package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/store"
)

// tickRef is the tick latency gate's yardstick (ADR-0048): a fixed workload shaped like a tick, with no engine code in
// it. Each run, in one transaction on its own database, prunes and appends a bucket in each of 1 024 windows'
// worth of rows and rewrites 256 values encoded as JSON. Runner speed moves it as it moves a tick, so the ratio of the
// two medians measures the engine, not the machine.
type tickRef struct {
	db *store.DB
	n  int64
}

func newTickRef(t testing.TB, dir string) *tickRef {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "ref.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r := &tickRef{db: db}
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		for _, q := range []string{
			"CREATE TABLE ref_buckets (state_id TEXT NOT NULL, window TEXT NOT NULL, bucket INTEGER NOT NULL, count INTEGER NOT NULL, sum REAL NOT NULL, min REAL, max REAL, PRIMARY KEY (state_id, window, bucket)) STRICT, WITHOUT ROWID",
			"CREATE TABLE ref_values (state_id TEXT PRIMARY KEY, value TEXT NOT NULL, revision INTEGER NOT NULL) STRICT",
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		for s := range 256 {
			if _, err := tx.Exec("INSERT INTO ref_values VALUES (?, '{}', 0)", fmt.Sprintf("s%03d", s)); err != nil {
				return err
			}
			for _, w := range []string{"a", "b", "c", "d"} {
				for b := range int64(60) {
					if _, err := tx.Exec("INSERT INTO ref_buckets VALUES (?, ?, ?, 1, 1, 1, 1)", fmt.Sprintf("s%03d", s), w, b); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.n = 60
	return r
}

// run is one reference operation; it returns its duration.
func (r *tickRef) run(t testing.TB) time.Duration {
	t.Helper()
	start := time.Now()
	vals := make([]string, 256)
	for s := range vals {
		b, _ := json.Marshal(map[string]any{"count": r.n + int64(s), "sum": float64(s) * 1.5, "max": s % 7, "distinct": 3})
		vals[s] = string(b)
	}
	if err := r.db.Write(context.Background(), func(tx *sql.Tx) error {
		del, err := tx.Prepare("DELETE FROM ref_buckets WHERE state_id = ? AND window = ? AND bucket < ?")
		if err != nil {
			return err
		}
		defer del.Close()
		ins, err := tx.Prepare("INSERT INTO ref_buckets VALUES (?, ?, ?, 1, 1, 1, 1)")
		if err != nil {
			return err
		}
		defer ins.Close()
		upd, err := tx.Prepare("UPDATE ref_values SET value = ?, revision = revision + 1 WHERE state_id = ?")
		if err != nil {
			return err
		}
		defer upd.Close()
		for s := range 256 {
			id := fmt.Sprintf("s%03d", s)
			for _, w := range []string{"a", "b", "c", "d"} {
				if _, err := del.Exec(id, w, r.n-59); err != nil {
					return err
				}
				if _, err := ins.Exec(id, w, r.n); err != nil {
					return err
				}
			}
			if _, err := upd.Exec(vals[s], id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.n++
	return time.Since(start)
}
