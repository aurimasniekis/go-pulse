-- States (docs/design/states.md §3): definitions, current values, the shared consumer's checkpoint, and the
-- incremental window buckets and distinct keys. Nothing here references an existing table; deleting a state removes its
-- value, windows, buckets and keys.
CREATE TABLE states (
  id               TEXT PRIMARY KEY,
  name             TEXT NOT NULL UNIQUE,
  description      TEXT NOT NULL DEFAULT '',
  filters          TEXT NOT NULL,
  set_expr         TEXT NOT NULL,
  clear_expr       TEXT NOT NULL DEFAULT '',
  value_expr       TEXT NOT NULL DEFAULT '',
  initial          TEXT NOT NULL DEFAULT 'null',
  ttl_seconds      INTEGER NOT NULL DEFAULT 0,
  visibility       TEXT NOT NULL DEFAULT 'protected' CHECK (visibility IN ('protected', 'public')),
  public_times     INTEGER NOT NULL DEFAULT 0,
  windows          TEXT NOT NULL DEFAULT '[]',
  backfill         TEXT NOT NULL DEFAULT 'last' CHECK (backfill IN ('last', 'replay', 'none')),
  backfill_seconds INTEGER NOT NULL DEFAULT 0,
  change_events    INTEGER NOT NULL DEFAULT 1,
  enabled          INTEGER NOT NULL DEFAULT 1,
  version          INTEGER NOT NULL DEFAULT 1,
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL
) STRICT;

CREATE TABLE state_values (
  state_id        TEXT PRIMARY KEY REFERENCES states(id) ON DELETE CASCADE,
  active          INTEGER NOT NULL,
  value           TEXT NOT NULL,
  since           INTEGER,
  changed_at      INTEGER,
  expires_at      INTEGER,
  source_seq      INTEGER,
  source_subject  TEXT,
  source_event_id TEXT,
  matched         INTEGER NOT NULL DEFAULT 0,
  errors          INTEGER NOT NULL DEFAULT 0,
  last_error      TEXT,
  last_error_at   INTEGER,
  revision        INTEGER NOT NULL DEFAULT 0,
  published_rev   INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE state_engine (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  last_seq   INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE state_windows (
  state_id      TEXT NOT NULL REFERENCES states(id) ON DELETE CASCADE,
  window        TEXT NOT NULL,
  def_hash      TEXT NOT NULL,
  width_ms      INTEGER NOT NULL,
  complete_from INTEGER NOT NULL,
  overflow      INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (state_id, window)
) STRICT, WITHOUT ROWID;

-- bucket = floor(stream_ms / width_ms); 60 buckets per window (§5.7.1).
CREATE TABLE state_window_buckets (
  state_id TEXT NOT NULL,
  window   TEXT NOT NULL,
  bucket   INTEGER NOT NULL,
  count    INTEGER NOT NULL,
  sum      REAL NOT NULL,
  min      REAL,
  max      REAL,
  PRIMARY KEY (state_id, window, bucket),
  FOREIGN KEY (state_id, window) REFERENCES state_windows(state_id, window) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE state_window_keys (
  state_id  TEXT NOT NULL,
  window    TEXT NOT NULL,
  key       TEXT NOT NULL,
  last_seen INTEGER NOT NULL,
  PRIMARY KEY (state_id, window, key),
  FOREIGN KEY (state_id, window) REFERENCES state_windows(state_id, window) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
