-- OAuth 2.1 authorization server for remote MCP apps (ADR-0049). Every app is a public client registered dynamically
-- (RFC 7591): none has a secret, every flow uses PKCE S256. Codes and tokens are stored only as SHA-256 hashes.

CREATE TABLE oauth_clients (
  id            TEXT PRIMARY KEY,                 -- the client_id the app sends
  name          TEXT NOT NULL,                    -- what the app calls itself (not verified)
  client_uri    TEXT NOT NULL DEFAULT '',
  redirect_uris TEXT NOT NULL,                    -- JSON array, matched exactly
  created_at    INTEGER NOT NULL,
  created_ip    TEXT NOT NULL DEFAULT '',
  last_used_at  INTEGER
) STRICT;

-- One authorization request, from /oauth/authorize through the operator's decision to the code exchange.
CREATE TABLE oauth_requests (
  id              TEXT PRIMARY KEY,
  handle_hash     BLOB NOT NULL UNIQUE,           -- the req parameter of the consent page
  client_id       TEXT NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
  redirect_uri    TEXT NOT NULL,
  scope           TEXT NOT NULL DEFAULT '',       -- as requested, space separated
  state           TEXT NOT NULL DEFAULT '',
  code_challenge  TEXT NOT NULL,
  resource        TEXT NOT NULL,
  status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'denied', 'used')),
  user_id         TEXT REFERENCES users (id) ON DELETE CASCADE,
  grants          TEXT NOT NULL DEFAULT '[]',     -- the grants the operator approved (JSON)
  code_hash       BLOB UNIQUE,
  code_expires_at INTEGER,
  grant_id        TEXT,                           -- set at the exchange, to revoke on a replayed code
  created_at      INTEGER NOT NULL,
  expires_at      INTEGER NOT NULL
) STRICT;
CREATE INDEX oauth_requests_expires ON oauth_requests (expires_at);

-- An operator's approval of an app: a connection with its own grants.
CREATE TABLE oauth_grants (
  id             TEXT PRIMARY KEY,
  client_id      TEXT NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
  user_id        TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  grants         TEXT NOT NULL,                   -- JSON array of natsauth grants
  scope          TEXT NOT NULL,                   -- granted scopes, space separated
  resource       TEXT NOT NULL,                   -- the MCP endpoint the tokens are bound to
  created_at     INTEGER NOT NULL,
  expires_at     INTEGER NOT NULL,
  last_used_at   INTEGER,
  last_used_ip   TEXT NOT NULL DEFAULT '',
  revoked_at     INTEGER,
  revoked_reason TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX oauth_grants_client ON oauth_grants (client_id);
CREATE INDEX oauth_grants_user ON oauth_grants (user_id);

-- Access and refresh tokens of a connection.
CREATE TABLE oauth_tokens (
  id         TEXT PRIMARY KEY,
  grant_id   TEXT NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
  kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
  token_hash BLOB NOT NULL UNIQUE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER                              -- refresh tokens: when it was exchanged
) STRICT;
CREATE INDEX oauth_tokens_grant ON oauth_tokens (grant_id);
CREATE INDEX oauth_tokens_expires ON oauth_tokens (expires_at);
