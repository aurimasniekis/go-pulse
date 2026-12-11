package states

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/store"
)

// The dispatcher (ADR-0054): oldest first, order kept per target, retries with the sink's delay, paused hooks hold,
// gone and dead rows are dropped, alert rows commit with their history.

func dispatchFixture(t *testing.T) (*store.DB, *Service, map[string]*Action) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "pulse.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc, err := New(db, defaults)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.Create(ctx, frontDoorDef(), admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		for _, id := range []string{"h1", "h2"} {
			if _, err := tx.Exec("INSERT INTO hooks_out(id, name, filter, url, secret_enc, created_at, updated_at) VALUES (?, ?, 'evt.>', 'https://example.com', x'00', 0, 0)", id, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	acts := map[string]*Action{}
	for _, in := range []ActionInput{
		{Name: "w1", Trigger: TriggerSet, Target: TargetWebhook, HookID: "h1", Enabled: true},
		{Name: "w2", Trigger: TriggerSet, Target: TargetWebhook, HookID: "h2", Enabled: true},
		{Name: "al", Trigger: TriggerSet, Target: TargetAlert, Severity: "critical", Enabled: true},
	} {
		a, err := svc.CreateAction(ctx, st.ID, in, admin)
		if err != nil {
			t.Fatal(err)
		}
		acts[in.Name] = a
	}
	return db, svc, acts
}

func enqueue(t *testing.T, db *store.DB, a *Action, eventID, kind, payload string) {
	t.Helper()
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO state_action_outbox(action_id, target, hook_id, event_id, kind, payload, created_at, next_at)
			VALUES (?, ?, ?, ?, ?, ?, 0, 0)`, a.ID, a.Target, a.HookID, eventID, kind, payload)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestActionDispatch(t *testing.T) {
	db, svc, acts := dispatchFixture(t)
	doc := `{"action":{"id":"x","name":"al","trigger":"held"},"state":{"name":"home.door.front","active":true,"value":"alice","revision":1,"cause":"event"},"held_seconds":600,"fired_at":"2026-12-11T08:00:00Z","severity":"critical"}`
	enqueue(t, db, acts["w1"], "e1", "firing", doc) // fails once, then delivered
	enqueue(t, db, acts["w1"], "e2", "firing", doc) // waits for e1: order per hook
	enqueue(t, db, acts["w2"], "e3", "firing", doc) // another hook is not held up by h1
	enqueue(t, db, acts["al"], "e4", "firing", doc)
	enqueue(t, db, acts["al"], "e5", "resolved", doc)

	var mu sync.Mutex
	var calls []string
	var alerts []StateAlert
	tries := map[string]int{}
	sinks := ActionSinks{
		Webhook: func(_ context.Context, hookID string, d ActionDelivery) (string, time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, hookID+":"+d.EventID)
			tries[d.EventID]++
			if d.Subject != "evt.pulse.state.action.home.door.front" || d.Type != ActionType || d.Attempt != tries[d.EventID] {
				t.Errorf("delivery: %+v", d)
			}
			if d.EventID == "e1" && d.Attempt == 1 {
				return DeliveryRetry, 100 * time.Millisecond
			}
			return DeliveryDelivered, 0
		},
		Alert: func(ctx context.Context, tx *sql.Tx, a StateAlert) (func(), error) {
			if _, err := tx.ExecContext(ctx, "INSERT INTO alert_history(ts, rule_id, rule_name, key, state, severity, summary) VALUES (0, ?, ?, ?, ?, ?, ?)",
				AlertRulePrefix+a.ActionID, a.ActionName, a.State, a.Kind, a.Severity, a.Summary); err != nil {
				return nil, err
			}
			return func() { mu.Lock(); alerts = append(alerts, a); mu.Unlock() }, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.RunActions(ctx, sinks); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		items, _ := svc.outbox(context.Background())
		if len(items) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("outbox not drained: %+v", items)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls, []string{"h1:e1", "h2:e3", "h1:e1", "h1:e2"}) {
		t.Fatalf("webhook calls: %v", calls)
	}
	if len(alerts) != 2 || alerts[0].Kind != "firing" || alerts[1].Kind != "resolved" || alerts[0].Severity != "critical" ||
		alerts[0].State != "home.door.front" || alerts[0].Summary != `home.door.front has held its value for 10m0s: "alice"` ||
		alerts[1].Summary != "home.door.front: resolved (the state changed)" {
		t.Fatalf("alerts: %+v", alerts)
	}
	var n int
	_ = db.R().QueryRow("SELECT COUNT(*) FROM alert_history WHERE rule_id = ?", AlertRulePrefix+acts["al"].ID).Scan(&n)
	if n != 2 {
		t.Fatalf("alert history rows: %d", n)
	}
}

func TestActionDispatchPausedAndGone(t *testing.T) {
	db, svc, acts := dispatchFixture(t)
	enqueue(t, db, acts["w1"], "p1", "firing", "{}")
	enqueue(t, db, acts["w2"], "g1", "firing", "{}")
	var mu sync.Mutex
	paused := true
	sinks := ActionSinks{Webhook: func(_ context.Context, hookID string, _ ActionDelivery) (string, time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		if hookID == "h2" {
			return DeliveryGone, 0
		}
		if paused {
			return DeliveryPaused, 0
		}
		return DeliveryDelivered, 0
	}}
	if _, err := svc.dispatchOnce(context.Background(), sinks, slogDiscard()); err != nil {
		t.Fatal(err)
	}
	items, _ := svc.outbox(context.Background())
	if len(items) != 1 || items[0].eventID != "p1" || items[0].attempts != 0 || items[0].nextAt == 0 {
		t.Fatalf("after a paused and a gone delivery: %+v", items)
	}
	mu.Lock()
	paused = false
	mu.Unlock()
	sinks.Now = func() time.Time { return time.Now().Add(time.Minute) }
	if _, err := svc.dispatchOnce(context.Background(), sinks, slogDiscard()); err != nil {
		t.Fatal(err)
	}
	if items, _ := svc.outbox(context.Background()); len(items) != 0 {
		t.Fatalf("after resume: %+v", items)
	}
	// Deleting an action drops its queued deliveries.
	enqueue(t, db, acts["w1"], "d1", "firing", "{}")
	st, _ := svc.GetByName(context.Background(), "home.door.front")
	if err := svc.DeleteAction(context.Background(), st.ID, acts["w1"].ID, admin); err != nil {
		t.Fatal(err)
	}
	if items, _ := svc.outbox(context.Background()); len(items) != 0 {
		t.Fatalf("after delete: %+v", items)
	}
}

// A paused hook holding more rows than a round looks at neither starves another hook and the alerts nor makes the
// dispatcher spin: a round without progress waits until the earliest next_at.
func TestActionDispatchPausedHookDoesNotStarve(t *testing.T) {
	db, svc, acts := dispatchFixture(t)
	ctx := context.Background()
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		for i := 0; i < 3*dispatchBatch/2; i++ {
			if _, err := tx.Exec(`INSERT INTO state_action_outbox(action_id, target, hook_id, event_id, kind, payload, created_at, next_at)
				VALUES (?, 'webhook', 'h1', ?, 'firing', '{}', 0, 0)`, acts["w1"].ID, "p"+itoa(i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	enqueue(t, db, acts["w2"], "other", "firing", "{}")
	enqueue(t, db, acts["al"], "alert", "firing", `{"state":{"name":"s"}}`)
	var mu sync.Mutex
	calls := map[string]int{}
	alerts := 0
	sinks := ActionSinks{
		Webhook: func(_ context.Context, hookID string, _ ActionDelivery) (string, time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			calls[hookID]++
			if hookID == "h1" {
				return DeliveryPaused, 0
			}
			return DeliveryDelivered, 0
		},
		Alert: func(context.Context, *sql.Tx, StateAlert) (func(), error) { alerts++; return nil, nil },
	}
	wait, err := svc.dispatchOnce(ctx, sinks, slogDiscard())
	if err != nil {
		t.Fatal(err)
	}
	if calls["h2"] != 1 || alerts != 1 || calls["h1"] != 1 {
		t.Fatalf("first round: calls %v alerts %d", calls, alerts)
	}
	if wait != 0 {
		t.Fatalf("a round with progress should go on at once, got %v", wait)
	}
	// Nothing but the paused hook is left: no progress, so it sleeps until the hook is due instead of spinning.
	wait, err = svc.dispatchOnce(ctx, sinks, slogDiscard())
	if err != nil {
		t.Fatal(err)
	}
	if wait < time.Second || wait > pausedRetry+time.Second || calls["h1"] != 1 {
		t.Fatalf("second round: wait %v, h1 calls %d", wait, calls["h1"])
	}
	// The loop itself stays quiet.
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { svc.RunActions(rctx, sinks); close(done) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if calls["h1"] != 1 || calls["h2"] != 1 {
		t.Fatalf("the loop retried a paused hook: %v", calls)
	}
}

func slogDiscard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
