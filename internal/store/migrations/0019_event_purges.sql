-- Deleting events by subject filter (ADR-0056). A row is one planned batch of an event deletion: the idempotent purge
-- requests and the rollup and subject index corrections of the messages it deletes. It is written before the purge and
-- deleted in the transaction that applies the corrections, so a crash in between finishes the batch exactly once at
-- the next start, before the stream's rollup worker counts again. At most one batch per stream is in flight.
CREATE TABLE event_purge_batches (
  stream     TEXT PRIMARY KEY,
  batch      TEXT NOT NULL, -- JSON: purge requests (subject, sequence bound) and the corrections
  created_at INTEGER NOT NULL
);
