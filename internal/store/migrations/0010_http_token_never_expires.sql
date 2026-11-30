-- HTTP tokens without expiry (ADR-0042): expires_at becomes nullable; NULL means the token never expires. Only narrow
-- publish-only tokens can be created that way. SQLite cannot drop NOT NULL in place, so the table is rebuilt; existing
-- rows keep their expiry. Nothing references http_tokens.
CREATE TABLE http_tokens_new (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL UNIQUE,
  description  TEXT NOT NULL DEFAULT '',
  prefix       TEXT NOT NULL UNIQUE,
  secret_hash  BLOB NOT NULL,
  grants       TEXT NOT NULL DEFAULT '[]',
  cidrs        TEXT NOT NULL DEFAULT '[]',
  expires_at   INTEGER,
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  last_used_ip TEXT NOT NULL DEFAULT '',
  revoked_at   INTEGER
) STRICT;
INSERT INTO http_tokens_new(id, name, description, prefix, secret_hash, grants, cidrs, expires_at, created_at, last_used_at,
  last_used_ip, revoked_at)
  SELECT id, name, description, prefix, secret_hash, grants, cidrs, expires_at, created_at, last_used_at, last_used_ip, revoked_at
  FROM http_tokens;
DROP TABLE http_tokens;
ALTER TABLE http_tokens_new RENAME TO http_tokens;
