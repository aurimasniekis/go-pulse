-- MCP follow-ups (ADR-0055): per-app tool allowlists and tombstones for the tokens of deleted apps.

-- The MCP tools an app or an HTTP token may list and call, as a JSON array of tool names. NULL: every tool (the grants
-- still decide what each tool may read or publish). An allowlist only ever narrows.
ALTER TABLE oauth_clients ADD COLUMN tools TEXT;
ALTER TABLE http_tokens ADD COLUMN mcp_tools TEXT;

-- Deleting an app deletes its connections and token rows (ON DELETE CASCADE). The hashes of its tokens stay here until a
-- day after each token would have expired, so a deleted app that keeps calling is refused as a known token, not taken
-- for someone guessing tokens (which feeds the ban detector).
CREATE TABLE oauth_token_tombstones (
  token_hash BLOB PRIMARY KEY,
  client_id  TEXT NOT NULL,                       -- the deleted app (no foreign key: the row is gone)
  expires_at INTEGER NOT NULL,                    -- the token's own expiry
  deleted_at INTEGER NOT NULL
) STRICT;
CREATE INDEX oauth_token_tombstones_expires ON oauth_token_tombstones (expires_at);
