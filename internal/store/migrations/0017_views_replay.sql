-- Explorer saved views, per user (ADR-0052), and replay jobs that re-send stored events to an outbound hook (ADR-0053).
CREATE TABLE explorer_views (
  id         TEXT PRIMARY KEY,
  user_id    TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  name       TEXT NOT NULL COLLATE NOCASE,
  query      TEXT NOT NULL,                       -- JSON: the Explorer filters
  preset     TEXT NOT NULL DEFAULT '',            -- relative range preset ("24h"); applying the view recomputes the start
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  UNIQUE (user_id, name)
) STRICT;

-- Deliveries made by a replay carry the job's id (empty: a normal, manual or test delivery).
ALTER TABLE deliveries ADD COLUMN replay_id TEXT NOT NULL DEFAULT '';

CREATE TABLE replay_jobs (
  id          TEXT PRIMARY KEY,
  hook_id     TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('running', 'completed', 'canceled', 'failed')),
  filter      TEXT NOT NULL,                      -- JSON: the event filter and time range
  max_events  INTEGER NOT NULL,
  rate        INTEGER NOT NULL,                   -- events per second
  scanned     INTEGER NOT NULL DEFAULT 0,
  sent        INTEGER NOT NULL DEFAULT 0,
  failed      INTEGER NOT NULL DEFAULT 0,
  skipped     INTEGER NOT NULL DEFAULT 0,
  reason      TEXT NOT NULL DEFAULT '',           -- why the job ended early: max_events, scanned, time, canceled, ...
  error       TEXT NOT NULL DEFAULT '',
  created_by  TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  finished_at INTEGER
) STRICT;
CREATE INDEX replay_jobs_hook ON replay_jobs (hook_id, created_at);
