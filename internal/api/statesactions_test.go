package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/outbound"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/users"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// State actions and history over the admin API (ADR-0054).

func (h *harness) signedStateAdmin(t *testing.T) string {
	t.Helper()
	signer, err := h.env.Keys.StateSigner()
	if err != nil {
		t.Fatal(err)
	}
	return h.stateAdminWith(t, states.Limits{MaxStates: 20, MaxWindows: 8, Public: true},
		states.EngineOptions{Signer: signer, CommitEvery: 20 * time.Millisecond, ChangeEventEvery: 10 * time.Millisecond, SweepEvery: 50 * time.Millisecond})
}

func waitCaught(t *testing.T, h *harness, id string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := h.deps.StateSvc.Get(context.Background(), id); err == nil && !st.Backfilling {
			if eng, ok := h.deps.States.(*states.Engine); ok && eng.Status().CaughtUp {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("engine not caught up")
}

func publish(t *testing.T, h *harness, subject, typ string) {
	t.Helper()
	m := nats.NewMsg(subject)
	m.Header.Set(envelope.HeaderType, typ)
	m.Data = []byte("{}")
	if _, err := h.deps.JS.PublishMsg(context.Background(), m); err != nil {
		t.Fatal(err)
	}
}

func TestStateActionsAPI(t *testing.T) {
	h := newHarness(t)
	base := h.signedStateAdmin(t)
	ctx := context.Background()

	got := make(chan *http.Request, 10)
	bodies := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r
		bodies <- string(b)
	}))
	defer srv.Close()
	hook, secret, err := h.deps.Outbound.Create(ctx, outbound.Input{Name: "door", Filter: "evt.nothing.>", URL: srv.URL}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	// The dispatcher with the outbound service as its webhook sink, as pulsed wires it.
	dctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		h.deps.StateSvc.RunActions(dctx, states.ActionSinks{Webhook: func(ctx context.Context, id string, d states.ActionDelivery) (string, time.Duration) {
			return h.deps.Outbound.DeliverAction(ctx, id, outbound.ActionDelivery{EventID: d.EventID, Subject: d.Subject, Type: d.Type, Time: d.Time, Data: d.Data, Attempt: d.Attempt})
		}})
		close(done)
	}()
	defer func() { cancel(); <-done }()

	st := do2(t, "POST", base, stateBody("car.driving", `,"backfill":"none"`))
	acts := base + "/" + st.ID + "/actions"
	if resp, body := do(t, "POST", acts, `{"name":"bad","trigger":"set","target":"webhook","hook_id":"`+hook.ID+`","condition":"payload.x"}`, jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid condition: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, "POST", acts, `{"name":"bad","trigger":"set","target":"webhook","hook_id":"nope"}`, jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("unknown hook: %d %s", resp.StatusCode, body)
	}
	resp, body := do(t, "POST", acts, `{"name":"started","trigger":"set","target":"webhook","hook_id":"`+hook.ID+`","condition":"state.value.driving"}`, jsonH)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	a := decode[states.Action](t, body)
	if !a.Enabled || !a.IncludeValue || a.Trigger != "set" || a.HookID != hook.ID || auditCount(t, h, "state.action.create", a.ID) != 1 {
		t.Fatalf("created: %+v", a)
	}
	if resp, body = do(t, "POST", acts, `{"name":"started","trigger":"clear","target":"alert"}`, jsonH); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", resp.StatusCode, body)
	}
	waitCaught(t, h, st.ID)
	time.Sleep(100 * time.Millisecond) // the engine reloads the actions on its next step
	publish(t, h, "evt.cars.car1.started", "car.started")
	var r *http.Request
	select {
	case r = <-got:
	case <-time.After(15 * time.Second):
		t.Fatal("no webhook delivery")
	}
	b := <-bodies
	var doc states.ActionDoc
	if err := json.Unmarshal([]byte(b), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Action.ID != a.ID || doc.State.Name != "car.driving" || string(doc.State.Value) != `{"driving":true}` || r.Header.Get("Pulse-Event-Id") != "act-"+a.ID+"-1" ||
		r.Header.Get("Pulse-Event-Type") != states.ActionType {
		t.Fatalf("delivery: %s %v", b, r.Header)
	}
	sig := r.Header.Get("Pulse-Signature")
	tsec, err := strconv.ParseInt(strings.TrimPrefix(strings.Split(sig, ",")[0], "t="), 10, 64)
	if err != nil || sig != outbound.Sign([]byte(secret), []byte(b), time.Unix(tsec, 0)) {
		t.Fatalf("signature: %q", sig)
	}

	// list, update (disable), delete.
	resp, body = do(t, "GET", acts, "", nil)
	if l := decode[StateActionsList](t, body); resp.StatusCode != http.StatusOK || len(l.Actions) != 1 || l.Actions[0].Fired != 1 {
		t.Fatalf("list: %d %s", resp.StatusCode, body)
	}
	if resp, body = do(t, "PUT", acts+"/"+a.ID, `{"name":"started","enabled":false,"trigger":"set","target":"alert","severity":"critical"}`, jsonH); resp.StatusCode != http.StatusOK {
		t.Fatalf("update: %d %s", resp.StatusCode, body)
	}
	if u := decode[states.Action](t, body); u.Enabled || u.Target != "alert" || u.Severity != "critical" || u.HookID != "" {
		t.Fatalf("updated: %+v", u)
	}
	if resp, _ = do(t, "PUT", base+"/"+st.ID+"/actions/nope1234", `{"name":"x","trigger":"set","target":"alert"}`, jsonH); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing: %d", resp.StatusCode)
	}
	if resp, body = do(t, "DELETE", acts+"/"+a.ID, "", nil); resp.StatusCode != http.StatusNoContent || auditCount(t, h, "state.action.delete", a.ID) != 1 {
		t.Fatalf("delete: %d %s", resp.StatusCode, body)
	}
}

func TestStateActionsRoles(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	viewer := h.signInAs(t, "v@example.com", users.RoleViewer)
	operator := h.signInAs(t, "o@example.com", users.RoleOperator)
	st := do2(t, "POST", base, stateBody("car.seed", `,"backfill":"none"`))
	path := strings.TrimPrefix(base, h.admin.URL+AdminPrefix) + "/" + st.ID
	alert := `{"name":"a","trigger":"set","target":"alert"}`
	if code, out := viewer.do("GET", path+"/actions", ""); code != 200 {
		t.Fatalf("viewer list: %d %s", code, out)
	}
	if code, out := viewer.do("POST", path+"/actions", alert); code != 403 {
		t.Fatalf("viewer create: %d %s", code, out)
	}
	if code, out := operator.do("POST", path+"/actions", alert); code != 201 {
		t.Fatalf("operator create: %d %s", code, out)
	}
	if code, out := viewer.do("GET", path+"/history", ""); code != 200 {
		t.Fatalf("viewer history: %d %s", code, out)
	}
	// Changing an action also needs its target's write permission.
	p := &users.Principal{User: &users.User{Roles: []string{users.RoleViewer}}}
	ctx := context.WithValue(context.Background(), principalKey{}, p)
	if err := requireTargets(ctx, states.TargetWebhook); err == nil {
		t.Fatal("webhook action without webhooks.write")
	}
	if err := requireTargets(ctx, states.TargetAlert); err == nil {
		t.Fatal("alert action without alerts.write")
	}
	p.User.Roles = []string{users.RoleOperator}
	if err := requireTargets(ctx, states.TargetWebhook, states.TargetAlert); err != nil {
		t.Fatal(err)
	}
}

func TestStateHistoryAPI(t *testing.T) {
	h := newHarness(t)
	base := h.signedStateAdmin(t)
	st := do2(t, "POST", base, stateBody("car.driving", `,"backfill":"none"`))
	quiet := do2(t, "POST", base, stateBody("car.quiet", `,"backfill":"none","change_events":false`))
	waitCaught(t, h, st.ID)
	waitCaught(t, h, quiet.ID)
	for _, typ := range []string{"car.started", "car.stopped", "car.started"} {
		publish(t, h, "evt.cars.car1.x", typ)
		time.Sleep(300 * time.Millisecond) // changes within one commit, and change events within an interval, are coalesced
	}
	var hist StateHistory
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, body := do(t, "GET", base+"/"+st.ID+"/history?limit=2", "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("history: %d %s", resp.StatusCode, body)
		}
		hist = decode[StateHistory](t, body)
		if len(hist.Entries) == 2 && hist.Entries[0].Revision == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("history: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	e := hist.Entries
	if !hist.ChangeEvents || hist.Subject != "evt.pulse.state.changed.car.driving" || hist.Next == "" || !e[0].Verified || !e[0].Active ||
		string(e[0].Value) != `{"driving":true}` || e[1].Revision != 2 || e[1].Active || e[0].Cause != "event" || e[0].SourceSeq == 0 {
		t.Fatalf("history page: %+v", hist)
	}
	resp, body := do(t, "GET", base+"/"+st.ID+"/history?limit=2&cursor="+hist.Next, "", nil)
	if older := decode[StateHistory](t, body); resp.StatusCode != http.StatusOK || len(older.Entries) != 1 || older.Entries[0].Revision != 1 {
		t.Fatalf("older page: %s", body)
	}
	// A time range in the future holds nothing; a start after the end is refused.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	resp, body = do(t, "GET", base+"/"+st.ID+"/history?start_time="+future, "", nil)
	if r := decode[StateHistory](t, body); resp.StatusCode != http.StatusOK || len(r.Entries) != 0 {
		t.Fatalf("future range: %s", body)
	}
	if resp, _ = do(t, "GET", base+"/"+st.ID+"/history?start_time="+future+"&end_time=2020-01-01T00:00:00Z", "", nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("inverted range: %d", resp.StatusCode)
	}
	// With change events off, the page says so and stays empty.
	resp, body = do(t, "GET", base+"/"+quiet.ID+"/history", "", nil)
	if q := decode[StateHistory](t, body); resp.StatusCode != http.StatusOK || q.ChangeEvents || len(q.Entries) != 0 {
		t.Fatalf("change events off: %s", body)
	}
	// A new state with the name of a deleted one does not inherit its history.
	if resp, body = do(t, "DELETE", base+"/"+st.ID+"?confirm=car.driving", "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d %s", resp.StatusCode, body)
	}
	time.Sleep(5 * time.Millisecond)
	again := do2(t, "POST", base, stateBody("car.driving", `,"backfill":"none"`))
	resp, body = do(t, "GET", base+"/"+again.ID+"/history", "", nil)
	if r := decode[StateHistory](t, body); resp.StatusCode != http.StatusOK || len(r.Entries) != 0 {
		t.Fatalf("re-created state: %s", body)
	}
}

// denyPerm makes the inline permission checks of the state actions and history handlers refuse one permission.
func denyPerm(t *testing.T, denied rbac.Permission) {
	t.Helper()
	f := func(roles []string, p rbac.Permission) bool { return p != denied && rbac.Has(roles, p) }
	permCheck.Store(&f)
	t.Cleanup(func() { permCheck.Store(nil) })
}

// Changing an action needs the write permission of its current target as well as the new one, and the history needs
// events.read besides states.read.
func TestStateActionsPermissionChecks(t *testing.T) {
	h := newHarness(t)
	base := h.signedStateAdmin(t)
	ctx := context.Background()
	hook, _, err := h.deps.Outbound.Create(ctx, outbound.Input{Name: "door", Filter: "evt.nothing.>", URL: "https://example.com/hook"}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	st := do2(t, "POST", base, stateBody("car.driving", `,"backfill":"none"`))
	acts := base + "/" + st.ID + "/actions"
	resp, body := do(t, "POST", acts, `{"name":"w","trigger":"set","target":"webhook","hook_id":"`+hook.ID+`"}`, jsonH)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	a := decode[states.Action](t, body)

	denyPerm(t, rbac.WebhooksWrite)
	// Moving a webhook action to an alert takes only alerts.write on the new target: the webhook was the current one.
	if resp, body = do(t, "PUT", acts+"/"+a.ID, `{"name":"w","trigger":"set","target":"alert"}`, jsonH); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("update from a webhook without webhooks.write: %d %s", resp.StatusCode, body)
	}
	if resp, body = do(t, "DELETE", acts+"/"+a.ID, "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("delete without webhooks.write: %d %s", resp.StatusCode, body)
	}
	denyPerm(t, rbac.EventsRead)
	if resp, body = do(t, "GET", base+"/"+st.ID+"/history", "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("history without events.read: %d %s", resp.StatusCode, body)
	}
}

// An entry that is not signed by a state key, or that names another state, is shown as unverified.
func TestStateHistoryUnverified(t *testing.T) {
	h := newHarness(t)
	base := h.signedStateAdmin(t)
	st := do2(t, "POST", base, stateBody("car.driving", `,"backfill":"none"`))
	waitCaught(t, h, st.ID)
	for i, doc := range []string{
		`{"name":"car.driving","active":true,"value":{"forged":true},"revision":90}`,
		`{"name":"car.other","active":true,"value":1,"revision":91}`,
	} {
		m := nats.NewMsg("evt.pulse.state.changed.car.driving")
		m.Header.Set(envelope.HeaderType, "pulse.state.changed.v1")
		m.Data = []byte(doc)
		if _, err := h.deps.JS.PublishMsg(context.Background(), m); err != nil {
			t.Skipf("the test client cannot publish change events (%d): %v", i, err)
		}
	}
	var hist StateHistory
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, body := do(t, "GET", base+"/"+st.ID+"/history", "", nil)
		hist = decode[StateHistory](t, body)
		if len(hist.Entries) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("history: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, e := range hist.Entries {
		if e.Verified {
			t.Fatalf("an unsigned entry is verified: %+v", e)
		}
	}
}
