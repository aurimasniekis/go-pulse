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
