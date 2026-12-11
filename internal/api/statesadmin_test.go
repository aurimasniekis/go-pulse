package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/users"
)

// stateAdmin starts the States service and engine under the harness and returns the admin API's /states URL.
func (h *harness) stateAdmin(t *testing.T) string {
	t.Helper()
	return h.stateAdminWith(t, states.Limits{MaxStates: 20, MaxWindows: 8, Public: true}, states.EngineOptions{})
}

func (h *harness) stateAdminWith(t *testing.T, l states.Limits, o states.EngineOptions) string {
	t.Helper()
	svc, err := states.New(h.db, l)
	if err != nil {
		t.Fatal(err)
	}
	eng := states.NewEngine(svc, h.deps.JS, h.deps.NC, o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = eng.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	h.deps.StateSvc, h.deps.States = svc, eng
	return h.admin.URL + AdminPrefix + "/states"
}

var jsonH = map[string]string{"Content-Type": "application/json"}

func stateBody(name string, extra string) string {
	return fmt.Sprintf(`{"name":%q,"filters":["evt.cars.>"],"set":"type == 'car.started'","clear":"type == 'car.stopped'","value":"{'driving': true}","initial":{"driving":false}%s}`, name, extra)
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return v
}

func TestStatesAdminCRUD(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)

	resp, body := do(t, "POST", base, stateBody("car.driving", ""), jsonH)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	st := decode[AdminState](t, body)
	if st.ID == "" || st.Version != 1 || st.Visibility != states.Protected || !st.ChangeEvents || !st.Enabled {
		t.Fatalf("created: %+v", st.State)
	}
	if auditCount(t, h, "state.create", st.ID) != 1 {
		t.Fatal("no state.create audit entry")
	}

	// 409: the name is taken. 422: the compiler's message, a limit, a public state is allowed (the switch is on).
	if resp, body = do(t, "POST", base, stateBody("car.driving", ""), jsonH); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", resp.StatusCode, body)
	}
	bad := strings.Replace(stateBody("car.bad", ""), "type == 'car.started'", "nope(", 1)
	if resp, body = do(t, "POST", base, bad, jsonH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "set") {
		t.Fatalf("invalid expression: %d %s", resp.StatusCode, body)
	}
	if resp, body = do(t, "POST", base, stateBody("pulse.mine", ""), jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("reserved name: %d %s", resp.StatusCode, body)
	}
	if resp, body = do(t, "POST", base, strings.Replace(stateBody("car.pat", ""), "evt.cars.>", "evt.pulse.state.>", 1), jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("change event filter: %d %s", resp.StatusCode, body)
	}
	// A regular expression that is not a literal is refused by the sandbox (R-07), as a 422.
	if resp, body = do(t, "POST", base, strings.Replace(stateBody("car.re", ""), "type == 'car.started'", "type matches source", 1), jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("regex limits: %d %s", resp.StatusCode, body)
	}

	// get-state: the document with its window aggregates.
	resp, body = do(t, "GET", base+"/"+st.ID, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get: %d %s", resp.StatusCode, body)
	}
	if resp, _ = do(t, "GET", base+"/nope1234", "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing: %d", resp.StatusCode)
	}

	// update-state: a stale version is 412, the current one replaces the definition and bumps the version.
	upd := strings.Replace(stateBody("car.driving", `,"description":"is the car moving"`), "{", `{"version":1,`, 1)
	if resp, body = do(t, "PUT", base+"/"+st.ID, strings.Replace(upd, `"version":1`, `"version":7`, 1), jsonH); resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("stale version: %d %s", resp.StatusCode, body)
	}
	if resp, body = do(t, "PUT", base+"/"+st.ID, upd, jsonH); resp.StatusCode != http.StatusOK {
		t.Fatalf("update: %d %s", resp.StatusCode, body)
	}
	if got := decode[AdminState](t, body); got.Version != 2 || got.Description != "is the car moving" {
		t.Fatalf("updated: %+v", got.State)
	}
	if auditCount(t, h, "state.update", st.ID) != 1 {
		t.Fatal("no state.update audit entry")
	}
	other := do2(t, "POST", base, stateBody("car.other", ""))
	if resp, body = do(t, "PUT", base+"/"+st.ID, strings.Replace(strings.Replace(upd, `"version":1`, `"version":2`, 1), "car.driving", other.Name, 1), jsonH); resp.StatusCode != http.StatusConflict {
		t.Fatalf("rename onto a taken name: %d %s", resp.StatusCode, body)
	}

	// reset-state and backfill-state.
	if resp, body = do(t, "POST", base+"/"+st.ID+"/reset", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("reset: %d %s", resp.StatusCode, body)
	}
	if auditCount(t, h, "state.reset", st.ID) != 1 {
		t.Fatal("no state.reset audit entry")
	}
	if resp, body = do(t, "POST", base+"/"+st.ID+"/backfill", "", nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("backfill: %d %s", resp.StatusCode, body)
	}
	if auditCount(t, h, "state.backfill", st.ID) != 1 {
		t.Fatal("no state.backfill audit entry")
	}

	// delete-state needs the name.
	if resp, _ = do(t, "DELETE", base+"/"+st.ID, "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete without confirm: %d", resp.StatusCode)
	}
	if resp, _ = do(t, "DELETE", base+"/"+st.ID+"?confirm=car.other", "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete with the wrong name: %d", resp.StatusCode)
	}
	if resp, body = do(t, "DELETE", base+"/"+st.ID+"?confirm=car.driving", "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d %s", resp.StatusCode, body)
	}
	if auditCount(t, h, "state.delete", st.ID) != 1 {
		t.Fatal("no state.delete audit entry")
	}
	if resp, _ = do(t, "GET", base+"/"+st.ID, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted: %d", resp.StatusCode)
	}
}

// do2 creates a state and returns it.
func do2(t *testing.T, method, url, body string) states.State {
	t.Helper()
	resp, out := do(t, method, url, body, jsonH)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("%s: %d %s", url, resp.StatusCode, out)
	}
	return decode[AdminState](t, out).State
}

func TestStatesAdminLimitsAndPublic(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	for i := range 20 {
		do2(t, "POST", base, stateBody(fmt.Sprintf("n.s%02d", i), ""))
	}
	if resp, body := do(t, "POST", base, stateBody("n.over", ""), jsonH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "PULSE_STATES_MAX") {
		t.Fatalf("state limit: %d %s", resp.StatusCode, body)
	}
	// Paged: 20 states, 8 per page, in name order, with the configured limits.
	var names []string
	cursor := ""
	for range 5 {
		resp, body := do(t, "GET", base+"?limit=8&cursor="+cursor, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list: %d %s", resp.StatusCode, body)
		}
		page := decode[StatesPage](t, body)
		if page.Limits.States != 20 || page.Limits.MaxStates != 20 || page.Limits.MaxWindows != 8 || !page.Limits.Public {
			t.Fatalf("limits: %+v", page.Limits)
		}
		for _, s := range page.States {
			names = append(names, s.Name)
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if len(names) != 20 || names[0] != "n.s00" || names[19] != "n.s19" {
		t.Fatalf("pages: %v", names)
	}
	if resp, _ := do(t, "GET", base+"?cursor=!!", "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d", resp.StatusCode)
	}
}

// Making a state public needs recent authentication; creating or editing a protected one does not.
func TestStatesAdminPublicNeedsReauth(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	prot := do2(t, "POST", base, stateBody("car.prot", ""))
	pub := do2(t, "POST", base, stateBody("car.pub", `,"visibility":"public"`))
	if pub.Visibility != states.Public {
		t.Fatalf("visibility: %s", pub.Visibility)
	}
	// Sessions older than the re-authentication window are refused for a public result only.
	keys, err := users.DeriveKeys(h.env.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	h.deps.Users = users.New(h.db, keys, users.Options{MFARequiredRoles: []string{}, ReauthWindow: time.Minute, SessionIdle: 48 * time.Hour, SessionAbsolute: 72 * time.Hour, Now: func() time.Time { return time.Now().Add(time.Hour) }})
	h.deps.ReauthWindow = time.Minute
	if resp, body := do(t, "POST", base, stateBody("car.pub2", `,"visibility":"public"`), jsonH); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "reauth_required") {
		t.Fatalf("create public with a stale session: %d %s", resp.StatusCode, body)
	}
	upd := func(st states.State, extra string) string {
		return strings.Replace(stateBody(st.Name, extra), "{", fmt.Sprintf(`{"version":%d,`, st.Version), 1)
	}
	if resp, body := do(t, "PUT", base+"/"+prot.ID, upd(prot, `,"visibility":"public"`), jsonH); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("make public with a stale session: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, "PUT", base+"/"+pub.ID, upd(pub, ""), jsonH); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("make protected with a stale session (visibility changes): %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, "PUT", base+"/"+prot.ID, upd(prot, `,"description":"x"`), jsonH); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit a protected state: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, "POST", base, stateBody("car.prot2", ""), jsonH); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create protected with a stale session: %d %s", resp.StatusCode, body)
	}
}

// With PULSE_STATES_PUBLIC off a public state is a 422.
func TestStatesAdminPublicSwitchOff(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	svc, err := states.New(h.db, states.Limits{MaxStates: 20, MaxWindows: 8})
	if err != nil {
		t.Fatal(err)
	}
	h.deps.StateSvc = svc
	if resp, body := do(t, "POST", base, stateBody("car.pub", `,"visibility":"public"`), jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("public with the switch off: %d %s", resp.StatusCode, body)
	}
}

func TestStateErrMapping(t *testing.T) {
	d := &Deps{}
	for err, want := range map[error]int{states.ErrNotFound: 404, states.ErrConflict: 409, states.ErrBackfilling: 409, states.ErrVersion: 412,
		states.ErrInvalid: 422, states.ErrLimit: 500, states.ErrNoEngine: 503, errors.New("x"): 500} {
		var he interface{ GetStatus() int }
		if !errors.As(stateErr(d, "op", fmt.Errorf("wrapped: %w", err)), &he) || he.GetStatus() != want {
			t.Errorf("%v: %v, want %d", err, stateErr(d, "op", err), want)
		}
	}
}

// Roles: states.read for every role, states.write for operators and administrators (§7).
func TestStatesRoles(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	viewer := h.signInAs(t, "v@example.com", users.RoleViewer)
	auditor := h.signInAs(t, "a@example.com", users.RoleAuditor)
	operator := h.signInAs(t, "o@example.com", users.RoleOperator)
	nobody := h.signInAs(t, "n@example.com")
	path := strings.TrimPrefix(base, h.admin.URL+AdminPrefix)
	test := `{"definition":` + stateBody("car.t", "") + `,"event":{"subject":"evt.cars.door.opened","type":"car.started"}}`
	st := do2(t, "POST", base, stateBody("car.seed", ""))
	for _, c := range []struct {
		who          *client
		method, path string
		body         string
		want         int
	}{
		{viewer, "GET", path, "", 200}, {auditor, "GET", path, "", 200}, {operator, "GET", path, "", 200}, {nobody, "GET", path, "", 403},
		{viewer, "GET", path + "/" + st.ID, "", 200}, {nobody, "GET", path + "/" + st.ID, "", 403},
		{viewer, "POST", path + "/test", test, 200}, {auditor, "POST", path + "/test", test, 200}, {nobody, "POST", path + "/test", test, 403},
		{viewer, "POST", path, stateBody("car.v", ""), 403}, {auditor, "POST", path, stateBody("car.a", ""), 403},
		{viewer, "POST", path + "/" + st.ID + "/reset", "", 403}, {viewer, "POST", path + "/" + st.ID + "/backfill", "", 403},
		{auditor, "DELETE", path + "/" + st.ID + "?confirm=car.seed", "", 403},
		{viewer, "PUT", path + "/" + st.ID, strings.Replace(stateBody("car.seed", ""), "{", `{"version":1,`, 1), 403},
		{operator, "POST", path, stateBody("car.o", ""), 201},
		{operator, "POST", path + "/" + st.ID + "/reset", "", 200},
		{operator, "POST", path + "/" + st.ID + "/backfill", "", 202},
		{operator, "DELETE", path + "/" + st.ID + "?confirm=car.seed", "", 204},
	} {
		if code, out := c.who.do(c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, code, c.want, out)
		}
	}
	for role, perms := range map[string][]rbac.Permission{users.RoleViewer: {rbac.StatesRead}, users.RoleAuditor: {rbac.StatesRead},
		users.RoleOperator: {rbac.StatesRead, rbac.StatesWrite}, users.RoleAdministrator: {rbac.StatesRead, rbac.StatesWrite}} {
		for _, p := range perms {
			if !rbac.Has([]string{role}, p) {
				t.Errorf("%s lacks %s", role, p)
			}
		}
	}
	for _, role := range []string{users.RoleViewer, users.RoleAuditor} {
		if rbac.Has([]string{role}, rbac.StatesWrite) {
			t.Errorf("%s holds states.write", role)
		}
	}
}

// The dry run: a sample event, the newest stored events, windows per event and the simulated tick, errors per event, and
// no side effects.
func TestStatesDryRun(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	post := func(body string) (int, string) {
		resp, out := do(t, "POST", base+"/test", body, jsonH)
		return resp.StatusCode, out
	}
	def := stateBody("car.t", `,"windows":[{"name":"starts","duration_seconds":60,"where":"type == 'car.started'"}]`)
	def = strings.Replace(def, "{'driving': true}", "{'driving': true, 'starts': window.starts.count}", 1)
	sample := func(typ string) string {
		return `{"definition":` + def + `,"event":{"subject":"evt.cars.door.opened","type":"` + typ + `","time":"2026-11-30T10:00:00Z"}}`
	}
	postOK := func(body string) string {
		t.Helper()
		code, out := post(body)
		if code != http.StatusOK {
			t.Fatalf("%d %s", code, out)
		}
		return out
	}
	code, out := post(sample("car.started"))
	if code != http.StatusOK {
		t.Fatalf("sample: %d %s", code, out)
	}
	res := decode[StateTestResult](t, out)
	if res.Source != "sample" || len(res.Steps) != 1 || res.Steps[0].Outcome != states.OutcomeSet || !res.Steps[0].Active ||
		res.Steps[0].Windows[0].Count != 1 || !strings.Contains(string(res.Steps[0].Value), `"starts":1`) {
		t.Fatalf("sample result: %s", out)
	}
	// The tick: a minute later the window is empty and the value follows.
	if len(res.Ticks) != 1 || res.Ticks[0].Window != "starts" || res.Ticks[0].Windows[0].Count != 0 || !strings.Contains(string(res.Ticks[0].Value), `"starts":0`) {
		t.Fatalf("tick: %s", out)
	}
	if res = decode[StateTestResult](t, postOK(sample("car.stopped"))); res.Steps[0].Outcome != states.OutcomeCleared || res.Steps[0].Active {
		t.Fatalf("clear: %+v", res.Steps)
	}
	if res = decode[StateTestResult](t, postOK(sample("car.other"))); res.Steps[0].Outcome != states.OutcomeIgnored {
		t.Fatalf("ignored: %+v", res.Steps)
	}
	// A subject outside the filters is not evaluated; an expression error is reported per event, without payload data.
	noMatch := strings.Replace(sample("car.started"), "evt.cars.door.opened", "evt.other.door.opened", 1)
	if res = decode[StateTestResult](t, postOK(noMatch)); res.Steps[0].Outcome != states.OutcomeNoMatch {
		t.Fatalf("no match: %+v", res.Steps)
	}
	boom := strings.Replace(sample("car.started"), "type == 'car.started'", "int(payload.n) > 0", 1)
	boom = strings.Replace(boom, `"type":"car.started"`, `"data":"{\"n\":\"secret-value\"}","content_type":"application/json"`, 1)
	if res = decode[StateTestResult](t, postOK(boom)); res.Steps[0].Outcome != states.OutcomeError || res.Steps[0].Error == "" || strings.Contains(res.Steps[0].Error, "secret-value") {
		t.Fatalf("error step: %+v", res.Steps[0])
	}
	// 422: the same validation as a create.
	if code, out = post(strings.Replace(sample("x"), "type == 'car.started'", "nope(", 1)); code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid definition: %d %s", code, out)
	}
	if code, out = post(strings.Replace(sample("x"), "evt.cars.door.opened", "evt.cars.>", 1)); code != http.StatusUnprocessableEntity {
		t.Fatalf("wildcard sample subject: %d %s", code, out)
	}

	// The newest stored events matching the filters, oldest first, with their stream sequence.
	for _, typ := range []string{"car.started", "car.stopped", "car.started"} {
		if _, err := h.app.Publish(context.Background(), "evt.cars.door.opened", typ, map[string]int{"n": 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.app.Publish(context.Background(), "evt.other.door.opened", "car.started", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	latest := `{"definition":` + def + `}`
	res = decode[StateTestResult](t, postOK(latest))
	if res.Source != "latest" || len(res.Steps) != 3 || res.Steps[0].Seq >= res.Steps[1].Seq || res.Steps[0].Outcome != states.OutcomeSet ||
		res.Steps[1].Outcome != states.OutcomeCleared || res.Steps[2].Outcome != states.OutcomeSet || res.Steps[2].Windows[0].Count != 2 {
		t.Fatalf("latest: %+v", res.Steps)
	}
	if res = decode[StateTestResult](t, postOK(`{"definition":`+def+`,"limit":1}`)); len(res.Steps) != 1 || res.Steps[0].Outcome != states.OutcomeSet {
		t.Fatalf("limit 1: %+v", res.Steps)
	}

	// No side effects: nothing stored, nothing audited.
	var n int
	if err := h.db.R().QueryRow("SELECT COUNT(*) FROM states").Scan(&n); err != nil || n != 0 {
		t.Fatalf("states stored: %d %v", n, err)
	}
	if err := h.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action LIKE 'state.%'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("audit entries: %d %v", n, err)
	}
}

// get-state carries the aggregates of each window, and the backfill state.
func TestStatesAdminWindowStatus(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	st := do2(t, "POST", base, stateBody("car.w", `,"windows":[{"name":"starts","duration_seconds":600,"where":"type == 'car.started'"}]`))
	if _, err := h.app.Publish(context.Background(), "evt.cars.door.opened", "car.started", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the window counts the event", func() bool {
		_, body := do(t, "GET", base+"/"+st.ID, "", nil)
		doc := decode[AdminState](t, body)
		return !doc.Backfilling && len(doc.WindowStatus) == 1 && doc.WindowStatus[0].Live && doc.WindowStatus[0].Count == 1
	})
	_, body := do(t, "GET", base+"/"+st.ID, "", nil)
	if w := decode[AdminState](t, body).WindowStatus[0]; w.Name != "starts" || w.DurationSeconds != 600 {
		t.Fatalf("window: %+v", w)
	}
}

// optionalRunes is n distinct optional runes in a row: a pattern that compiles cheaply for its size, but whose one-pass
// analysis is quadratic.
func optionalRunes(n int) string {
	var sb strings.Builder
	for i := range n {
		sb.WriteString(string(rune(0x4e00+2*i)) + "?")
	}
	return sb.String()
}

func matchesBody(name string, patterns ...string) string {
	var parts []string
	for _, p := range patterns {
		parts = append(parts, "type matches '"+p+"'")
	}
	return strings.Replace(stateBody(name, ""), "type == 'car.started'", strings.Join(parts, " || "), 1)
}

// A reset while the state's backfill runs is a 409, and works once the backfill has finished. The catch-up goroutine is held
// after its first message until the 409 was seen, so the backfill cannot finish first on a slow machine.
func TestStatesAdminResetWhileBackfilling(t *testing.T) {
	h := newHarness(t)
	var o states.EngineOptions
	release := make(chan struct{})
	var once sync.Once
	unhold := func() { once.Do(func() { close(release) }) }
	o.HoldBackfill(release)
	base := h.stateAdminWith(t, states.Limits{MaxStates: 20, MaxWindows: 8, Public: true}, o)
	t.Cleanup(unhold) // runs before the engine's cleanup stops it
	h.publish(t, 100)
	st := do2(t, "POST", base, strings.Replace(stateBody("test.thing", ""), "evt.cars.>", "evt.test.>", 1)[:len(stateBody("test.thing", ""))-1]+`,"backfill":"replay"}`)
	var code int
	var body string
	waitUntil(t, "the backfill is running", func() bool {
		var resp *http.Response
		resp, body = do(t, "POST", base+"/"+st.ID+"/reset", "", nil)
		code = resp.StatusCode
		return code == http.StatusConflict
	})
	if !strings.Contains(body, "backfilled") {
		t.Fatalf("409 body: %s", body)
	}
	unhold()
	waitUntil(t, "the reset after the backfill", func() bool {
		resp, b := do(t, "POST", base+"/"+st.ID+"/reset", "", nil)
		code, body = resp.StatusCode, b
		return code != http.StatusConflict
	})
	if code != http.StatusOK {
		t.Fatalf("reset after the backfill: %d %s", code, body)
	}
}

// The program budget and the regular expression limits are 422s with the reason.
func TestStatesAdminCompileLimits(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdminWith(t, states.Limits{MaxStates: 20, MaxWindows: 8, Public: true, MaxProgramBytes: 1024}, states.EngineOptions{})
	resp, body := do(t, "POST", base, stateBody("car.big", ""), jsonH)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "PULSE_STATES_MAX_PROGRAM_BYTES") {
		t.Fatalf("program budget: %d %s", resp.StatusCode, body)
	}

	h = newHarness(t)
	base = h.stateAdmin(t)
	// One pattern refused for its compile cost, and a few that are fine alone but not together.
	edge := optionalRunes(77) + `\\\\pN`
	over := optionalRunes(200) + `\\\\pN`
	if resp, body = do(t, "POST", base, matchesBody("car.cost", "^"+over+"$"), jsonH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "too costly") {
		t.Fatalf("costly pattern: %d %s", resp.StatusCode, body)
	}
	if resp, body = do(t, "POST", base, matchesBody("car.edge", "^"+edge+"$"), jsonH); resp.StatusCode != http.StatusCreated {
		t.Fatalf("one pattern at the edge: %d %s", resp.StatusCode, body)
	}
	three := matchesBody("car.total", "^"+edge+"$", "^"+edge+"$", "^"+edge+"$")
	three = strings.Replace(three, "type == 'car.stopped'", "source matches '^"+edge+"$'", 1)
	for name, b := range map[string]string{"create": three} {
		if resp, body = do(t, "POST", base, b, jsonH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "together") {
			t.Fatalf("%s over the definition budget: %d %s", name, resp.StatusCode, body)
		}
	}
	// The same limit on an update.
	st := do2(t, "POST", base, stateBody("car.upd", ""))
	upd := strings.Replace(strings.Replace(three, "car.total", "car.upd", 1), "{", `{"version":1,`, 1)
	if resp, body = do(t, "PUT", base+"/"+st.ID, upd, jsonH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "together") {
		t.Fatalf("update over the definition budget: %d %s", resp.StatusCode, body)
	}
	// And on the dry run.
	if resp, body = do(t, "POST", base+"/test", `{"definition":`+three+`,"event":{"subject":"evt.cars.a","type":"x"}}`, jsonH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("dry run over the definition budget: %d %s", resp.StatusCode, body)
	}
}

// Dry runs are bounded in number: with the gate full the answer is 429 with Retry-After, and it frees up again.
func TestStatesDryRunConcurrency(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	body := `{"definition":` + stateBody("car.t", "") + `,"event":{"subject":"evt.cars.door.opened","type":"car.started"}}`
	for range cap(dryGate) {
		dryGate <- struct{}{}
	}
	resp, out := do(t, "POST", base+"/test", body, jsonH)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("gate full: %d %v %s", resp.StatusCode, resp.Header, out)
	}
	for range cap(dryGate) {
		<-dryGate
	}
	if resp, out = do(t, "POST", base+"/test", body, jsonH); resp.StatusCode != http.StatusOK {
		t.Fatalf("gate free: %d %s", resp.StatusCode, out)
	}
	if len(dryGate) != 0 {
		t.Fatalf("%d dry runs still hold the gate", len(dryGate))
	}
}

// The dry run says when the explorer's budget ended the read of the stored events early.
func TestStatesDryRunReadPartial(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	h.deps.Query = query.New(h.deps.JS, 4, query.Budget{MaxMsgs: 100, MaxBytes: 64 << 20, MaxTime: 3 * time.Second})
	// One matching event, then more than a scan window of others: with two filters the explorer scans them all, and its
	// message budget ends the read before it reaches the matching one.
	if _, err := h.app.Publish(context.Background(), "evt.cars.door.opened", "car.started", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	h.publish(t, 300)
	def := strings.Replace(stateBody("car.t", ""), `["evt.cars.>"]`, `["evt.cars.>","evt.garage.>"]`, 1)
	resp, out := do(t, "POST", base+"/test", `{"definition":`+def+`}`, jsonH)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if res := decode[StateTestResult](t, out); !res.ReadPartial || len(res.Steps) != 0 {
		t.Fatalf("read_partial: %+v", res)
	}
}
