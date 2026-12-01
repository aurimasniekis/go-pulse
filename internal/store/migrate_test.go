package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigrationNullableTokenExpiry: migration 0010 rebuilds http_tokens on a database with existing tokens, keeping
// every row and its expiry, and allows a NULL (never-expiring) expires_at afterwards.
func TestMigrationNullableTokenExpiry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pulse.db")
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	const before = 9 // schema version before 0010
	if len(ms) <= before || ms[before].name != "http_token_never_expires" {
		t.Fatalf("migration 0010 not found: %d migrations", len(ms))
	}
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:before] {
		if _, err := w.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("%04d: %v", m.version, err)
		}
		if _, err := w.ExecContext(ctx, "INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 0)", m.version, m.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO http_tokens(id, name, description, prefix, secret_hash, grants, cidrs, expires_at,
		created_at, last_used_at, last_used_ip, revoked_at) VALUES
		('t1', 'ci', 'd', 'aaaaaaaa', x'01', '[{"action":"publish","subject":"evt.ci.>"}]', '["192.0.2.0/24"]', 2000, 1000, 1500, '192.0.2.1', NULL),
		('t2', 'old', '', 'bbbbbbbb', x'02', '[]', '[]', 3000, 1000, 0, '', 2500)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, "INSERT INTO http_tokens(id, name, prefix, secret_hash, expires_at, created_at) VALUES ('t3', 'n', 'cccccccc', x'03', NULL, 1)"); err == nil {
		t.Fatal("NULL expires_at accepted before the migration")
	}
	_ = w.Close()

	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	type row struct {
		name, desc, prefix, grants, cidrs, ip string
		hash                                  []byte
		exp                                   sql.NullInt64
		created, used                         int64
		revoked                               sql.NullInt64
	}
	read := func(id string) row {
		var r row
		if err := db.R().QueryRowContext(ctx, `SELECT name, description, prefix, grants, cidrs, last_used_ip, secret_hash, expires_at,
			created_at, last_used_at, revoked_at FROM http_tokens WHERE id = ?`, id).Scan(&r.name, &r.desc, &r.prefix, &r.grants, &r.cidrs, &r.ip,
			&r.hash, &r.exp, &r.created, &r.used, &r.revoked); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return r
	}
	if r := read("t1"); r.name != "ci" || r.desc != "d" || r.prefix != "aaaaaaaa" || r.grants != `[{"action":"publish","subject":"evt.ci.>"}]` ||
		r.cidrs != `["192.0.2.0/24"]` || r.ip != "192.0.2.1" || string(r.hash) != "\x01" || r.exp.Int64 != 2000 || !r.exp.Valid ||
		r.created != 1000 || r.used != 1500 || r.revoked.Valid {
		t.Fatalf("t1 after migration: %+v", r)
	}
	if r := read("t2"); r.exp.Int64 != 3000 || r.revoked.Int64 != 2500 {
		t.Fatalf("t2 after migration: %+v", r)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO http_tokens(id, name, prefix, secret_hash, expires_at, created_at) VALUES ('t3', 'n', 'cccccccc', x'03', NULL, 1)")
		return err
	}); err != nil {
		t.Fatalf("NULL expires_at after the migration: %v", err)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO http_tokens(id, name, prefix, secret_hash, expires_at, created_at) VALUES ('t4', 'ci', 'dddddddd', x'04', 1, 1)")
		return err
	}); err == nil {
		t.Fatal("unique name constraint lost")
	}
}

// TestMigrationStates: migration 0011 applies on a database that already holds data (tokens, audit entries), leaves it
// untouched, creates the six States tables, and cascades deletes from a state to its value, windows, buckets and keys.
func TestMigrationStates(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pulse.db")
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	const before = 10 // schema version before 0011
	if len(ms) <= before || ms[before].name != "states" {
		t.Fatalf("migration 0011 not found: %d migrations", len(ms))
	}
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:before] {
		if _, err := w.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("%04d: %v", m.version, err)
		}
		if _, err := w.ExecContext(ctx, "INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 0)", m.version, m.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO http_tokens(id, name, prefix, secret_hash, grants, expires_at, created_at)
		VALUES ('t1', 'ci', 'aaaaaaaa', x'01', '[]', NULL, 1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO audit(ts, actor, action, target, ip, result) VALUES (1, 'admin', 'token.create', 't1', '192.0.2.1', 'ok')`); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM http_tokens").Scan(&n); err != nil || n != 1 {
		t.Fatalf("tokens: %d %v", n, err)
	}
	if err := db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM audit").Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit: %d %v", n, err)
	}
	if err := db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = 11 AND name = 'states'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("version row: %d %v", n, err)
	}
	for _, tbl := range []string{"states", "state_values", "state_engine", "state_windows", "state_window_buckets", "state_window_keys"} {
		if err := db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d %v", tbl, n, err)
		}
	}

	exec := func(q string, args ...any) error {
		return db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q, args...); return err })
	}
	must := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO states(id, name, filters, set_expr, created_at, updated_at) VALUES ('s1', 'car.driving', '["evt.car.>"]', 'true', 1, 1)`)
	var vis, backfill, initial string
	var ce, ver int
	if err := db.R().QueryRowContext(ctx, "SELECT visibility, backfill, initial, change_events, version FROM states").Scan(&vis, &backfill, &initial, &ce, &ver); err != nil ||
		vis != "protected" || backfill != "last" || initial != "null" || ce != 1 || ver != 1 {
		t.Fatalf("defaults: %s %s %s %d %d %v", vis, backfill, initial, ce, ver, err)
	}
	if err := exec(`INSERT INTO states(id, name, filters, set_expr, visibility, created_at, updated_at) VALUES ('s2', 'x', '[]', 'true', 'secret', 1, 1)`); err == nil {
		t.Error("bad visibility accepted")
	}
	if err := exec(`INSERT INTO states(id, name, filters, set_expr, created_at, updated_at) VALUES ('s3', 'car.driving', '[]', 'true', 1, 1)`); err == nil {
		t.Error("duplicate name accepted")
	}
	must(`INSERT INTO state_engine(id, last_seq, updated_at) VALUES (1, 0, 0)`)
	if err := exec(`INSERT INTO state_engine(id, last_seq, updated_at) VALUES (2, 0, 0)`); err == nil {
		t.Error("second engine row accepted")
	}
	if err := exec(`INSERT INTO state_values(state_id, active, value) VALUES ('nope', 0, 'null')`); err == nil {
		t.Error("value for a missing state accepted")
	}
	must(`INSERT INTO state_values(state_id, active, value) VALUES ('s1', 0, 'null')`)
	must(`INSERT INTO state_windows(state_id, window, def_hash, width_ms, complete_from) VALUES ('s1', 'w', 'h', 10000, 0)`)
	must(`INSERT INTO state_window_buckets(state_id, window, bucket, count, sum) VALUES ('s1', 'w', 1, 1, 1.5)`)
	must(`INSERT INTO state_window_keys(state_id, window, key, last_seen) VALUES ('s1', 'w', 'k', 1)`)
	if err := exec(`INSERT INTO state_window_buckets(state_id, window, bucket, count, sum) VALUES ('s1', 'other', 1, 1, 1)`); err == nil {
		t.Error("bucket for an unknown window accepted")
	}
	must(`DELETE FROM states WHERE id = 's1'`)
	for _, tbl := range []string{"state_values", "state_windows", "state_window_buckets", "state_window_keys"} {
		if err := db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s kept %d rows after the state was deleted (%v)", tbl, n, err)
		}
	}
}

// TestMigrationStateCause: migration 0012 adds state_values.cause to existing rows with the default ”.
func TestMigrationStateCause(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pulse.db")
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	const before = 11 // schema version before 0012
	if len(ms) <= before || ms[before].name != "state_cause" {
		t.Fatalf("migration 0012 not found: %d migrations", len(ms))
	}
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:before] {
		if _, err := w.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("%04d: %v", m.version, err)
		}
		if _, err := w.ExecContext(ctx, "INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 0)", m.version, m.name); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO states(id, name, filters, set_expr, created_at, updated_at) VALUES ('s1', 'car.driving', '["evt.car.>"]', 'true', 1, 1)`,
		`INSERT INTO state_values(state_id, active, value, revision) VALUES ('s1', 1, 'true', 3)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()
	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cause string
	var rev int
	if err := db.R().QueryRowContext(ctx, "SELECT cause, revision FROM state_values WHERE state_id = 's1'").Scan(&cause, &rev); err != nil || cause != "" || rev != 3 {
		t.Fatalf("cause %q revision %d: %v", cause, rev, err)
	}
}

// TestMigrationStateBackfills: migration 0014 adds state_backfills (removed with its state) and the backfill outcome
// columns of state_values, with defaults for existing rows.
func TestMigrationStateBackfills(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pulse.db")
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	const before = 13 // schema version before 0014
	if len(ms) <= before || ms[before].name != "state_backfills" {
		t.Fatalf("migration 0014 not found: %d migrations", len(ms))
	}
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:before] {
		if _, err := w.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("%04d: %v", m.version, err)
		}
		if _, err := w.ExecContext(ctx, "INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 0)", m.version, m.name); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO states(id, name, filters, set_expr, created_at, updated_at) VALUES ('s1', 'car.driving', '["evt.car.>"]', 'true', 1, 1)`,
		`INSERT INTO state_values(state_id, active, value, revision) VALUES ('s1', 1, 'true', 3)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()
	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var note string
	var at sql.NullInt64
	if err := db.R().QueryRowContext(ctx, "SELECT backfill_note, backfill_at FROM state_values WHERE state_id = 's1'").Scan(&note, &at); err != nil || note != "" || at.Valid {
		t.Fatalf("backfill_note %q backfill_at %v: %v", note, at, err)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO state_backfills(state_id, gen, rederive, reason, requested_at) VALUES ('s1', 1, 1, 'create', 1)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO state_backfills(state_id, gen, rederive, reason, requested_at) VALUES ('nope', 1, 1, 'create', 1)")
		return err
	}); err == nil {
		t.Error("backfill for an unknown state accepted")
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM states WHERE id = 's1'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM state_backfills").Scan(&n); err != nil || n != 0 {
		t.Fatalf("state_backfills kept %d rows after the state was deleted (%v)", n, err)
	}
}
