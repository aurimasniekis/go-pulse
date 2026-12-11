package states

// HoldBackfill makes a backfill's catch-up block in its backfillMsg hook, which runs after applyMsg has applied each message, until release is closed, so that
// callers' tests (the admin API's) can observe a state while it is being backfilled, however slow the machine. The
// catch-up never reaches its hand-over while held. Close release before stopping the engine: a held catch-up does
// not see the engine's cancel. It has no use in production.
func (o *EngineOptions) HoldBackfill(release <-chan struct{}) { o.backfillMsg = func() { <-release } }
