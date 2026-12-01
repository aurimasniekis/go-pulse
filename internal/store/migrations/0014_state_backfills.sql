-- States (docs/design/states.md §5.4, §5.7.4): pending backfills. A row is written in the transaction that creates,
-- enables or changes a state (and by an admin backfill, or by the engine when its checkpoint is ahead of EVENTS), and
-- deleted in the engine commit that hands the re-derived value and the rebuilt windows over. A crash in between
-- leaves the row, so the backfill resumes at the next start instead of leaving the state at a stale or initial value.
CREATE TABLE state_backfills (
  state_id     TEXT PRIMARY KEY REFERENCES states(id) ON DELETE CASCADE,
  gen          INTEGER NOT NULL,  -- +1 per request; the hand-over deletes the row only at the gen it ran for
  rederive     INTEGER NOT NULL,  -- 1: re-derive the value per the state's backfill mode; 0: rebuild windows only
  skip_from    INTEGER,           -- last EVENTS sequence whose effects the stored value holds; the live engine skips
                                  -- the state after it. NULL until the engine has taken the request over.
  skip_from_ms INTEGER,           -- stream time from which the skipped events start (complete_from of a failed rebuild)
  reason       TEXT NOT NULL,
  requested_at INTEGER NOT NULL
) STRICT;

-- The outcome of the last backfill, for the admin API and the dashboard: '' when it was complete, otherwise why it was
-- partial or failed (subject cap, message cap, discarded history, time cap).
ALTER TABLE state_values ADD COLUMN backfill_note TEXT NOT NULL DEFAULT '';
ALTER TABLE state_values ADD COLUMN backfill_at INTEGER;
