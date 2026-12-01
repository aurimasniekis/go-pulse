package states

import "time"

// PaceBackfill makes every message a backfill's catch-up applies take at least d longer, so that callers' tests (the
// admin API's) can observe a state while it is being backfilled. It has no use in production.
func (o *EngineOptions) PaceBackfill(d time.Duration) { o.backfillMsg = func() { time.Sleep(d) } }
