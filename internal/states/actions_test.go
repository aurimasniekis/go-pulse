package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// State actions (ADR-0054): which changes fire, exactly once over restarts and crashes, never for backfills or a
// backlog, held timers from the sweep, cooldown and conditions.

func frontDoorDef() Input {
	return Input{Name: "home.door.front", Filters: []string{"evt.home.door.*"}, Set: "tokens[3] == 'opened'", Clear: "tokens[3] == 'closed'",
		Value: "payload?.who ?? 'someone'", Initial: json.RawMessage("null"), ChangeEvents: true, Backfill: BackfillNone}
}

func (f *efx) action(t *testing.T, stateID string, in ActionInput) *Action {
	t.Helper()
	in.Enabled = true
	if in.Target == "" {
		in.Target = TargetAlert
	}
	a, err := f.svc.CreateAction(context.Background(), stateID, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// fired returns the event IDs in the outbox, oldest first.
func fired(t *testing.T, svc *Service) []string {
	t.Helper()
	items, err := svc.outbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, it := range items {
		out = append(out, it.eventID)
	}
	return out
}

func actionByID(t *testing.T, svc *Service, stateID, id string) *Action {
	t.Helper()
	a, err := svc.GetAction(context.Background(), stateID, id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func eid(a *Action, rev int, suffix string) string {
	return "act-" + a.ID + "-" + itoa(rev) + suffix
}

func itoa(n int) string { return strconv.Itoa(n) }

func waitFired(t *testing.T, f *efx, want []string) {
	t.Helper()
	var got []string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		got = fired(t, f.svc)
		if slices.Equal(got, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("outbox\n got %v\nwant %v", got, want)
}

func TestActionTriggers(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	onSet := f.action(t, door.ID, ActionInput{Name: "on-set", Trigger: TriggerSet, IncludeValue: true})
	onClear := f.action(t, door.ID, ActionInput{Name: "on-clear", Trigger: TriggerClear})
	onChange := f.action(t, door.ID, ActionInput{Name: "on-change", Trigger: TriggerChange, Severity: "info"})
	bob := f.action(t, door.ID, ActionInput{Name: "bob", Trigger: TriggerChange, Condition: "state.active && state.value == 'bob' && prev.value == 'alice'"})
	broken := f.action(t, door.ID, ActionInput{Name: "broken", Trigger: TriggerSet, Condition: "int(state.value) > 1"})
	off := f.action(t, door.ID, ActionInput{Name: "off", Trigger: TriggerChange})
	in := ActionInput{Name: "off", Trigger: TriggerChange, Target: TargetAlert}
	if _, err := f.svc.UpdateAction(context.Background(), door.ID, off.ID, in, admin); err != nil { // Enabled false
		t.Fatal(err)
	}
	r := f.run(t, f.svc, EngineOptions{})

	f.pub(t, "evt.home.door.opened", `{"who":"alice"}`) // rev 1: set + change
	f.pub(t, "evt.home.door.opened", `{"who":"alice"}`) // no change
	f.pub(t, "evt.home.door.opened", `{"who":"bob"}`)   // rev 2: change (bob), resolves on-set's alert
	s := f.pub(t, "evt.home.door.closed", "")           // rev 3: clear + change
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{
		eid(onChange, 1, ""), eid(onSet, 1, ""),
		eid(bob, 2, ""), eid(onChange, 2, ""), eid(onSet, 1, "-resolved"), // actions run in name order
		eid(onChange, 3, ""), eid(onClear, 3, ""),
	})
	if a := actionByID(t, f.svc, door.ID, broken.ID); a.Errors != 1 || a.Fired != 0 || !strings.HasPrefix(a.LastError, "condition: ") {
		t.Fatalf("broken condition: %+v", a)
	}
	if a := actionByID(t, f.svc, door.ID, onSet.ID); a.Fired != 1 || a.AlertFiring || a.Pending != 2 {
		t.Fatalf("on-set: %+v", a)
	}
	if a := actionByID(t, f.svc, door.ID, off.ID); a.Fired != 0 {
		t.Fatalf("a disabled action fired: %+v", a)
	}
	// The document: the state after the change, the previous value, the severity of an alert action.
	items, _ := f.svc.outbox(context.Background())
	var doc ActionDoc
	if err := json.Unmarshal(items[1].payload, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Action.Trigger != TriggerSet || doc.State.Name != "home.door.front" || !doc.State.Active || string(doc.State.Value) != `"alice"` ||
		doc.State.Revision != 1 || doc.State.Cause != CauseEvent || doc.State.Seq == 0 || doc.Previous == nil || doc.Previous.Active ||
		string(doc.Previous.Value) != "null" || doc.Severity != "warning" || doc.FiredAt.IsZero() {
		t.Fatalf("document: %s", items[1].payload)
	}
	// include_value off leaves the values out.
	doc = ActionDoc{}
	if err := json.Unmarshal(items[0].payload, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.State.Value != nil || doc.Previous.Value != nil || doc.Severity != "info" || strings.Contains(string(items[0].payload), "alice") {
		t.Fatalf("include_value off: %s", items[0].payload)
	}
}

func TestActionCooldown(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	a := f.action(t, door.ID, ActionInput{Name: "flap", Trigger: TriggerChange, CooldownSeconds: 3600})
	r := f.run(t, f.svc, EngineOptions{})
	f.pub(t, "evt.home.door.opened", "")
	f.pub(t, "evt.home.door.closed", "")
	s := f.pub(t, "evt.home.door.opened", "")
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(a, 1, "")})
	f.waitFor(t, "suppressed counted", func() bool { x := actionByID(t, f.svc, door.ID, a.ID); return x.Suppressed == 2 && x.Fired == 1 })
}

// A held action fires once per revision when the hold passes, from the TTL sweep, and again for a new revision.
func TestActionHeld(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	held := f.action(t, door.ID, ActionInput{Name: "open-long", Trigger: TriggerHeld, HeldSeconds: 10, Condition: "state.value != 'cat'"})
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.home.door.opened", `{"who":"alice"}`)
	f.caughtUp(t, r, s)
	time.Sleep(200 * time.Millisecond) // several sweeps: the hold has not passed
	if got := fired(t, f.svc); len(got) != 0 {
		t.Fatalf("fired before the hold passed: %v", got)
	}
	f.clock.Add(12 * time.Second)
	waitFired(t, f, []string{eid(held, 1, "-held")})
	time.Sleep(200 * time.Millisecond) // more sweeps: still once
	if got := fired(t, f.svc); len(got) != 1 {
		t.Fatalf("held fired again: %v", got)
	}
	s = f.pub(t, "evt.home.door.opened", `{"who":"bob"}`) // rev 2: a new hold starts
	f.caughtUp(t, r, s)
	f.clock.Add(12 * time.Second)
	// An alert action's held alert resolves at the state's next change.
	waitFired(t, f, []string{eid(held, 1, "-held"), eid(held, 1, "-resolved"), eid(held, 2, "-held")})
	// The condition is false for this value: the hold is checked once and nothing fires.
	s = f.pub(t, "evt.home.door.opened", `{"who":"cat"}`) // rev 3
	f.caughtUp(t, r, s)
	f.clock.Add(12 * time.Second)
	f.waitFor(t, "held checked rev 3", func() bool {
		var rev int64
		_ = f.db.R().QueryRow("SELECT held_rev FROM state_actions WHERE id = ?", held.ID).Scan(&rev)
		return rev == 3
	})
	if got := fired(t, f.svc); len(got) != 4 { // rev 2's alert resolved at rev 3
		t.Fatalf("fired for a false condition: %v", got)
	}
	// A cleared state never holds.
	s = f.pub(t, "evt.home.door.closed", "")
	f.caughtUp(t, r, s)
	f.clock.Add(12 * time.Second)
	time.Sleep(200 * time.Millisecond)
	if got := fired(t, f.svc); len(got) != 4 {
		t.Fatalf("fired while cleared: %v", got)
	}
}

// A hold that passes while pulsed is down fires once at the first sweep after the start; firings committed before a
// restart are not queued again.
func TestActionRestart(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	set := f.action(t, door.ID, ActionInput{Name: "on-set", Trigger: TriggerSet})
	held := f.action(t, door.ID, ActionInput{Name: "open-long", Trigger: TriggerHeld, HeldSeconds: 30})
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.home.door.opened", "")
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(set, 1, "")})
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Minute) // down for a minute: the hold passed meanwhile
	r = f.run(t, f.svc, EngineOptions{})
	waitFired(t, f, []string{eid(set, 1, ""), eid(held, 1, "-held")})
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	r = f.run(t, f.svc, EngineOptions{})
	time.Sleep(300 * time.Millisecond)
	if got := fired(t, f.svc); len(got) != 2 {
		t.Fatalf("queued again after a restart: %v", got)
	}
	_ = r
}

// A crash before the commit loses the firing with the value; the replay queues it exactly once.
func TestActionCrashExactlyOnce(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	a := f.action(t, door.ID, ActionInput{Name: "on-change", Trigger: TriggerChange})
	var armed atomic.Bool
	r := f.run(t, f.svc, EngineOptions{crash: func(p string) bool { return armed.Load() && p == "commit:events" }})
	armed.Store(true)
	s := f.pub(t, "evt.home.door.opened", "")
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	if got := fired(t, f.svc); len(got) != 0 {
		t.Fatalf("queued before the commit: %v", got)
	}
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(a, 1, "")})
	// The crash point after the commit: the firing is committed, the replay does not queue it again.
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	var after atomic.Bool
	r = f.run(t, f.svc, EngineOptions{crash: func(p string) bool { return after.Load() && p == "after-commit" }})
	after.Store(true)
	s = f.pub(t, "evt.home.door.closed", "")
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	time.Sleep(200 * time.Millisecond)
	waitFired(t, f, []string{eid(a, 1, ""), eid(a, 2, "")})
}

// A backfill (create, re-derive) never fires, and a held action does not arm for the value it installed.
func TestActionBackfillDoesNotFire(t *testing.T) {
	f := setupEngine(t)
	f.pub(t, "evt.home.door.opened", `{"who":"alice"}`)
	def := frontDoorDef()
	def.Backfill = BackfillLast
	door := f.create(t, f.svc, def)
	set := f.action(t, door.ID, ActionInput{Name: "on-set", Trigger: TriggerSet})
	change := f.action(t, door.ID, ActionInput{Name: "on-change", Trigger: TriggerChange})
	held := f.action(t, door.ID, ActionInput{Name: "open-long", Trigger: TriggerHeld, HeldSeconds: 10})
	startFrom(t, f.db, lastSeq(t, f))
	r := f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "backfill", func() bool {
		st, _ := f.svc.Get(context.Background(), door.ID)
		return !st.Backfilling && st.Current.Active
	})
	f.clock.Add(15 * time.Second)
	time.Sleep(300 * time.Millisecond)
	if got := fired(t, f.svc); len(got) != 0 {
		t.Fatalf("a backfill fired: %v", got)
	}
	// Reset is a live change (clear); the re-derivation that sets the state again fires nothing.
	if _, err := f.svc.Reset(context.Background(), door.ID, admin); err != nil {
		t.Fatal(err)
	}
	waitFired(t, f, []string{eid(change, 2, "")})
	if _, err := f.svc.Backfill(context.Background(), door.ID, admin); err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, "re-derived", func() bool {
		st, _ := f.svc.Get(context.Background(), door.ID)
		return !st.Backfilling && st.Current.Active
	})
	f.clock.Add(15 * time.Second)
	time.Sleep(300 * time.Millisecond)
	if got := fired(t, f.svc); len(got) != 1 {
		t.Fatalf("a re-derivation fired: %v", got)
	}
	// Live changes fire again.
	s := f.pub(t, "evt.home.door.closed", "")
	f.caughtUp(t, r, s)
	s = f.pub(t, "evt.home.door.opened", "")
	f.caughtUp(t, r, s)
	// The wall clock is 30 s ahead of the stream now, so the new hold has passed at once.
	waitFired(t, f, []string{eid(change, 2, ""), eid(change, 4, ""), eid(change, 5, ""), eid(set, 5, ""), eid(held, 5, "-held")})
}

// A backlog processed after downtime is history: its changes are skipped, not sent.
func TestActionBacklogSkipped(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	a := f.action(t, door.ID, ActionInput{Name: "on-change", Trigger: TriggerChange})
	r := f.run(t, f.svc, EngineOptions{})
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	s := f.pub(t, "evt.home.door.opened", "")
	f.clock.Add(10 * time.Minute) // pulsed comes back ten minutes later
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	f.waitFor(t, "skipped", func() bool { return actionByID(t, f.svc, door.ID, a.ID).Skipped == 1 })
	if got := fired(t, f.svc); len(got) != 0 {
		t.Fatalf("a backlog fired: %v", got)
	}
	f.clock.Add(-10 * time.Minute) // live again: the wall clock matches the stream
	s = f.pub(t, "evt.home.door.closed", "")
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(a, 2, "")})
}

func TestActionValidation(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	ctx := context.Background()
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO hooks_out(id, name, filter, url, secret_enc, created_at, updated_at) VALUES ('hook1', 'h', 'evt.>', 'https://example.com', x'00', 0, 0)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ok := ActionInput{Name: "a", Trigger: TriggerSet, Target: TargetWebhook, HookID: "hook1", Enabled: true}
	for name, mut := range map[string]func(*ActionInput){
		"name":            func(in *ActionInput) { in.Name = "Bad Name" },
		"trigger":         func(in *ActionInput) { in.Trigger = "sometimes" },
		"held seconds":    func(in *ActionInput) { in.HeldSeconds = 30 },
		"held too short":  func(in *ActionInput) { in.Trigger, in.HeldSeconds = TriggerHeld, 5 },
		"held too long":   func(in *ActionInput) { in.Trigger, in.HeldSeconds = TriggerHeld, MaxHeldSeconds+1 },
		"cooldown":        func(in *ActionInput) { in.CooldownSeconds = -1 },
		"condition":       func(in *ActionInput) { in.Condition = "state.nope ==" },
		"condition event": func(in *ActionInput) { in.Condition = "payload.x == 1" },
		"condition type":  func(in *ActionInput) { in.Condition = "'yes'" },
		"target":          func(in *ActionInput) { in.Target = "email" },
		"no hook":         func(in *ActionInput) { in.HookID = "" },
		"unknown hook":    func(in *ActionInput) { in.HookID = "nope" },
		"severity":        func(in *ActionInput) { in.Target, in.Severity = TargetAlert, "loud" },
	} {
		in := ok
		mut(&in)
		if _, err := f.svc.CreateAction(ctx, door.ID, in, admin); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%s: %v", name, err)
		}
	}
	a, err := f.svc.CreateAction(ctx, door.ID, ok, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateAction(ctx, door.ID, ok, admin); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err := f.svc.CreateAction(ctx, "nope00", ok, admin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown state: %v", err)
	}
	for i := 1; i < MaxActionsPerState; i++ {
		in := ok
		in.Name = "a" + itoa(i)
		if _, err := f.svc.CreateAction(ctx, door.ID, in, admin); err != nil {
			t.Fatal(err)
		}
	}
	in := ok
	in.Name = "one-too-many"
	if _, err := f.svc.CreateAction(ctx, door.ID, in, admin); err == nil {
		t.Fatal("limit not enforced")
	}
	// Deleting the state deletes its actions.
	if err := f.svc.Delete(ctx, door.ID, admin); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = f.db.R().QueryRow("SELECT COUNT(*) FROM state_actions WHERE id = ?", a.ID).Scan(&n)
	if n != 0 {
		t.Fatal("actions outlived their state")
	}
	// Every change was audited with the condition.
	var details string
	if err := f.db.R().QueryRow("SELECT details FROM audit WHERE action = 'state.action.create' ORDER BY id LIMIT 1").Scan(&details); err != nil || !strings.Contains(details, "hook1") {
		t.Fatalf("audit: %q %v", details, err)
	}
}

// A change from before the action was armed never fires, even when it is processed afterwards (the guard in fire),
// and a hold that began before arming does not fire for the deadline that passed (the guard in checkHeld).
func TestActionArmedAtGuards(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	r := f.run(t, f.svc, EngineOptions{}) // a first start begins at the end of the stream
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	s := f.pub(t, "evt.home.door.opened", `{"who":"alice"}`) // the engine is not running: processed after the actions exist
	time.Sleep(20 * time.Millisecond)
	change := f.action(t, door.ID, ActionInput{Name: "on-change", Trigger: TriggerChange})
	held := f.action(t, door.ID, ActionInput{Name: "open-long", Trigger: TriggerHeld, HeldSeconds: 10})
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	f.clock.Add(30 * time.Second)
	time.Sleep(300 * time.Millisecond)
	if got := fired(t, f.svc); len(got) != 0 {
		t.Fatalf("fired for a change from before the actions were armed: %v", got)
	}
	if a := actionByID(t, f.svc, door.ID, change.ID); a.Fired != 0 || a.Skipped != 0 {
		t.Fatalf("change action: %+v", a)
	}
	// Later changes and holds do fire.
	s = f.pub(t, "evt.home.door.opened", `{"who":"bob"}`)
	f.caughtUp(t, r, s)
	f.clock.Add(30 * time.Second)
	waitFired(t, f, []string{eid(change, 2, ""), eid(held, 2, "-held")})
}

// A cleared state that reports a changed initial value (reconcileInitial) is not a change that fires, and neither
// does a held action arm for a value a backfill installed after the action was armed.
func TestActionBackfillCauseGuards(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	change := f.action(t, door.ID, ActionInput{Name: "on-change", Trigger: TriggerChange})
	set := f.action(t, door.ID, ActionInput{Name: "on-set", Trigger: TriggerSet})
	// A new initial value is applied by the engine's start (cause backfill).
	in := frontDoorDef()
	in.Initial = json.RawMessage(`"unknown"`)
	in.Version = door.Version
	if _, err := f.svc.Update(context.Background(), door.ID, in, admin); err != nil {
		t.Fatal(err)
	}
	settle(t, f.db)
	r := f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "initial applied", func() bool {
		st, _ := f.svc.Get(context.Background(), door.ID)
		return st != nil && string(st.Current.Value) == `"unknown"`
	})
	time.Sleep(200 * time.Millisecond)
	if got := fired(t, f.svc); len(got) != 0 {
		t.Fatalf("a reconciled initial value fired: %v", got)
	}
	_, _ = change, set
	_ = r

	// A value installed by a backfill after the held action was armed: its hold never starts.
	g := setupEngine(t)
	def := frontDoorDef()
	def.Backfill = BackfillLast
	d2 := g.create(t, g.svc, def)
	held := g.action(t, d2.ID, ActionInput{Name: "open-long", Trigger: TriggerHeld, HeldSeconds: 10})
	time.Sleep(20 * time.Millisecond)
	g.pub(t, "evt.home.door.opened", `{"who":"alice"}`) // after the arming
	startFrom(t, g.db, lastSeq(t, g))
	g.run(t, g.svc, EngineOptions{})
	g.waitFor(t, "backfill", func() bool {
		st, _ := g.svc.Get(context.Background(), d2.ID)
		return !st.Backfilling && st.Current.Active
	})
	g.clock.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	if got := fired(t, g.svc); len(got) != 0 {
		t.Fatalf("a held action fired for a backfilled value: %v", got)
	}
	_ = held
}

// A full outbox drops firings: they are counted as dropped, not as fired, set no cooldown and leave no alert firing;
// a resolution is never dropped.
func TestActionOutboxCap(t *testing.T) {
	old := maxOutbox
	maxOutbox = 1
	oldAlert := maxAlertOutbox
	maxAlertOutbox = 1
	t.Cleanup(func() { maxOutbox, maxAlertOutbox = old, oldAlert })
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	first := f.action(t, door.ID, ActionInput{Name: "a-set", Trigger: TriggerSet, CooldownSeconds: 3600})
	second := f.action(t, door.ID, ActionInput{Name: "b-change", Trigger: TriggerChange, CooldownSeconds: 3600})
	third := f.action(t, door.ID, ActionInput{Name: "c-set", Trigger: TriggerSet})
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.home.door.opened", "")
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(first, 1, "")})
	f.waitFor(t, "dropped counted", func() bool { return actionByID(t, f.svc, door.ID, third.ID).Dropped == 1 })
	if a := actionByID(t, f.svc, door.ID, first.ID); a.Fired != 1 || a.Dropped != 0 || !a.AlertFiring {
		t.Fatalf("queued action: %+v", a)
	}
	if a := actionByID(t, f.svc, door.ID, second.ID); a.Fired != 0 || a.Dropped != 1 || !a.LastFiredAt.IsZero() {
		t.Fatalf("dropped change action: %+v", a)
	}
	if a := actionByID(t, f.svc, door.ID, third.ID); a.Fired != 0 || a.Dropped != 1 || a.AlertFiring {
		t.Fatalf("dropped alert action: %+v", a)
	}
	// The outbox is still full: the clear drops b-change again (the cooldown was not started by the dropped
	// firing), and a-set's resolution is queued regardless.
	s = f.pub(t, "evt.home.door.closed", "")
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(first, 1, ""), eid(first, 1, "-resolved")})
	f.waitFor(t, "second drop", func() bool { return actionByID(t, f.svc, door.ID, second.ID).Dropped == 2 })
	if a := actionByID(t, f.svc, door.ID, first.ID); a.AlertFiring || a.Suppressed != 0 {
		t.Fatalf("resolved action: %+v", a)
	}
}

// The engine's commit never brings back an alert the service ended meanwhile (disable, re-arm, other trigger).
func TestActionAlertRevNotResurrected(t *testing.T) {
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	a := f.action(t, door.ID, ActionInput{Name: "on-set", Trigger: TriggerSet})
	ctx := context.Background()
	e := NewEngine(f.svc, f.js, f.nc, EngineOptions{Now: f.clock.Now})
	if err := e.loadActions(ctx); err != nil {
		t.Fatal(err)
	}
	rule := e.actions[door.ID][0]
	rule.alertRev, rule.fired = 5, 1 // the engine fired an alert that is not committed yet
	e.actDirty[a.ID] = true
	if _, err := f.svc.UpdateAction(ctx, door.ID, a.ID, ActionInput{Name: "on-set", Trigger: TriggerSet, Target: TargetAlert}, admin); err != nil { // disabled
		t.Fatal(err)
	}
	if err := f.db.Write(ctx, func(tx *sql.Tx) error { _, err := e.writeActions(ctx, tx); return err }); err != nil {
		t.Fatal(err)
	}
	var rev, fired int64
	if err := f.db.R().QueryRow("SELECT alert_rev, fired FROM state_actions WHERE id = ?", a.ID).Scan(&rev, &fired); err != nil || rev != 0 || fired != 1 {
		t.Fatalf("alert_rev %d fired %d: %v", rev, fired, err)
	}
}

// Flapping against a full outbox: a firing that is dropped queues no resolution either, however many set and clear
// events land in one batch, so the outbox stays bounded and holds no orphan resolution.
func TestActionOutboxCapFlapping(t *testing.T) {
	oldAlert := maxAlertOutbox
	maxAlertOutbox = 1
	t.Cleanup(func() { maxAlertOutbox = oldAlert })
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	first := f.action(t, door.ID, ActionInput{Name: "a-set", Trigger: TriggerSet})
	second := f.action(t, door.ID, ActionInput{Name: "b-set", Trigger: TriggerSet})
	r := f.run(t, f.svc, EngineOptions{})
	var s uint64
	for i := 0; i < 200; i++ {
		f.pub(t, "evt.home.door.opened", "")
		s = f.pub(t, "evt.home.door.closed", "")
	}
	f.caughtUp(t, r, s)
	f.waitFor(t, "drops counted", func() bool { return actionByID(t, f.svc, door.ID, second.ID).Dropped > 0 })
	got := fired(t, f.svc)
	for _, id := range got {
		if strings.Contains(id, second.ID) {
			t.Fatalf("a dropped action left an outbox row: %v", id)
		}
	}
	if len(got) > 2 {
		t.Fatalf("outbox grew to %d rows: %v", len(got), got)
	}
	if a := actionByID(t, f.svc, door.ID, second.ID); a.Fired != 0 || a.AlertFiring {
		t.Fatalf("dropped alert action: %+v", a)
	}
	_ = first
}

// A webhook outbox filled by a paused hook does not stop alert actions.
func TestActionAlertBudgetSeparate(t *testing.T) {
	old := maxOutbox
	maxOutbox = 0
	t.Cleanup(func() { maxOutbox = old })
	f := setupEngine(t)
	door := f.create(t, f.svc, frontDoorDef())
	settle(t, f.db)
	alert := f.action(t, door.ID, ActionInput{Name: "a-set", Trigger: TriggerSet})
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.home.door.opened", "")
	f.caughtUp(t, r, s)
	waitFired(t, f, []string{eid(alert, 1, "")})
}

// Dropped firings are undone newest first, so the rule's last firing time ends where it started.
func TestRuleRuntimeDropReverse(t *testing.T) {
	rt := ruleRuntime{lastFiredAt: 300, fired: 2}
	a := outboxRow{kind: "firing", at: 200, prevLastFired: 100}
	b := outboxRow{kind: "firing", at: 300, prevLastFired: 200}
	rt.fired = 3
	rt.lastFiredAt = 300
	rt.drop(b)
	rt.drop(a)
	if rt.lastFiredAt != 100 || rt.fired != 1 || rt.dropped != 2 {
		t.Fatalf("runtime after undo: %+v", rt)
	}
}
