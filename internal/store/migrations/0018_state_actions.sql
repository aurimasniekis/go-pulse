-- State actions (ADR-0054): webhook and alert actions on state changes, and their transactional outbox. An outbox row
-- is written in the engine's commit transaction (exactly-once enqueue) and deleted by the dispatcher after its delivery
-- succeeded or gave up (at-least-once delivery). Deleting a state deletes its actions and their queued deliveries.
CREATE TABLE state_actions (
  id               TEXT PRIMARY KEY,
  state_id         TEXT NOT NULL REFERENCES states(id) ON DELETE CASCADE,
  name             TEXT NOT NULL,
  enabled          INTEGER NOT NULL DEFAULT 1,
  trigger          TEXT NOT NULL CHECK (trigger IN ('set', 'clear', 'change', 'held')),
  held_seconds     INTEGER NOT NULL DEFAULT 0,
  condition        TEXT NOT NULL DEFAULT '',
  target           TEXT NOT NULL CHECK (target IN ('webhook', 'alert')),
  hook_id          TEXT NOT NULL DEFAULT '',
  severity         TEXT NOT NULL DEFAULT '',
  include_value    INTEGER NOT NULL DEFAULT 1,
  cooldown_seconds INTEGER NOT NULL DEFAULT 0,
  -- Engine-owned runtime state, committed with the values and the outbox.
  armed_at         INTEGER NOT NULL,           -- created or last enabled (ms): earlier changes never fire
  last_fired_at    INTEGER NOT NULL DEFAULT 0, -- engine time of the last firing (cooldown)
  held_rev         INTEGER NOT NULL DEFAULT 0, -- the last revision a held action was checked for
  alert_rev        INTEGER NOT NULL DEFAULT 0, -- the revision whose alert is firing (set/held alert actions), 0 none
  fired            INTEGER NOT NULL DEFAULT 0,
  suppressed       INTEGER NOT NULL DEFAULT 0,
  skipped          INTEGER NOT NULL DEFAULT 0,
  errors           INTEGER NOT NULL DEFAULT 0,
  dropped          INTEGER NOT NULL DEFAULT 0, -- firings lost because the outbox was full (not counted in fired)
  last_error       TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL,
  UNIQUE (state_id, name)
) STRICT;

CREATE TABLE state_action_outbox (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  action_id  TEXT NOT NULL REFERENCES state_actions(id) ON DELETE CASCADE,
  target     TEXT NOT NULL CHECK (target IN ('webhook', 'alert')),
  hook_id    TEXT NOT NULL DEFAULT '',
  event_id   TEXT NOT NULL,
  kind       TEXT NOT NULL DEFAULT 'firing' CHECK (kind IN ('firing', 'resolved')),
  payload    TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  attempts   INTEGER NOT NULL DEFAULT 0,
  next_at    INTEGER NOT NULL
) STRICT;
CREATE INDEX state_action_outbox_action ON state_action_outbox (action_id);
