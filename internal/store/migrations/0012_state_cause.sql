-- States (docs/design/states.md §3, §5.6): the cause of a state's last change (event, tick, ttl, reset, backfill), so
-- a change event republished after a restart carries it. '' for states that never changed.
ALTER TABLE state_values ADD COLUMN cause TEXT NOT NULL DEFAULT '';
