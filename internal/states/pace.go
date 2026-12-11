package states

// HoldBackfill makes a backfill's catch-up goroutine block, after it has applied a message, until release is closed, so
// that callers' tests (the admin API's) can observe a state while it is being backfilled, however slow the machine.
// Only the catch-up goroutine is held, never the engine's loop (the hand-over's own reads do not hold): the goroutine
// is what asks for the hand-over, so the catch-up cannot reach it while held, and the loop keeps serving requests.
// Close release before stopping the engine: a held catch-up does not see the engine's cancel. It has no use in
// production.
func (o *EngineOptions) HoldBackfill(release <-chan struct{}) { o.backfillHold = release }
