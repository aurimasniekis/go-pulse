-- States (docs/design/states.md §5.5): the estimated size of a state's compiled expressions, kept with the state so the
-- PULSE_STATES_MAX_PROGRAM_BYTES budget is a SUM in the write transaction instead of a re-parse. The service refills
-- it for every state when it starts (the estimate may change between versions), so 0 here is only a placeholder.
ALTER TABLE states ADD COLUMN program_bytes INTEGER NOT NULL DEFAULT 0;
