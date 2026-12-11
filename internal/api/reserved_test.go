package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
)

// evt.pulse.state.> carries the States engine's change events and is reserved for pulsed (docs/design/states.md §5.6):
// HTTP publish (single and batch), the request bridge and the admin publish refuse it whatever the token's grants, and
// grants or inbound hooks inside it are refused.
func TestReservedStateSubjects(t *testing.T) {
	h := newHarness(t)
	pub := h.public.URL + PublicPrefix
	wide := h.token(t, `{"name":"wide","grants":[{"action":"publish","subject":"evt.>"},{"action":"request","subject":"evt.>"}]}`)
	reserved := "evt.pulse.state.changed.car.driving"

	if resp, _ := do(t, "POST", pub+"/publish/evt.car.driving.started", "{}", bearer(wide, nil)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("ordinary publish: %d", resp.StatusCode)
	}
	if resp, out := do(t, "POST", pub+"/publish/"+reserved, "{}", bearer(wide, nil)); resp.StatusCode != http.StatusForbidden || !strings.Contains(out, "reserved") {
		t.Fatalf("single publish under the reserved subjects: %d %s", resp.StatusCode, out)
	}
	batch := `{"events":[{"subject":"evt.car.driving.started"},{"subject":"` + reserved + `"}]}`
	_, before := do(t, "GET", h.admin.URL+AdminPrefix+"/events?limit=1", "", nil)
	if resp, _ := do(t, "POST", pub+"/publish", batch, bearer(wide, nil)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("batch with a reserved subject: %d", resp.StatusCode)
	}
	if _, after := do(t, "GET", h.admin.URL+AdminPrefix+"/events?limit=1", "", nil); after != before {
		t.Fatal("a refused batch published something")
	}

	// The request bridge sends on pulsed's own connection, so the client deny does not cover it: it must refuse too.
	got := make(chan struct{}, 1)
	sub, err := h.app.Conn().Subscribe(reserved, func(m *nats.Msg) { got <- struct{}{}; _ = m.Respond([]byte("forged")) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	_ = h.app.Conn().Flush()
	if resp, _ := do(t, "POST", pub+"/request/"+reserved+"?timeout_ms=300", "x", bearer(wide, nil)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("request bridge under the reserved subjects: %d", resp.StatusCode)
	}
	select {
	case <-got:
		t.Fatal("the request bridge sent a message under the reserved subjects")
	default:
	}
	// An invalid token still gets 401 first.
	if resp, _ := do(t, "POST", pub+"/publish/"+reserved, "{}", bearer(wide+"x", nil)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid token: %d", resp.StatusCode)
	}

	// The admin publish refuses too.
	if resp, _ := do(t, "POST", h.admin.URL+AdminPrefix+"/events", `{"subject":"`+reserved+`","data":"{}"}`, csrfH); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin publish under the reserved subjects: %d", resp.StatusCode)
	}

	// Grants and inbound hooks inside the reserved subjects: 422.
	for _, g := range []string{
		`{"action":"publish","subject":"evt.pulse.state.>"}`,
		`{"action":"request","subject":"evt.pulse.state.changed.x"}`,
	} {
		if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/tokens", `{"name":"bad","grants":[`+g+`]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("token grant %s: %d %s", g, resp.StatusCode, out)
		}
		if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/clients", `{"name":"bad","grants":[`+g+`]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("client grant %s: %d %s", g, resp.StatusCode, out)
		}
	}
	if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/clients", `{"name":"bad","grants":[{"action":"reply","subject":"evt.pulse.state.>"}]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("client reply grant: %d %s", resp.StatusCode, out)
	}
	if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/hooks/inbound", `{"name":"forge","kind":"github","subject":"evt.pulse.state.changed.x","enabled":true}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("inbound hook: %d %s", resp.StatusCode, out)
	}
	// Reading change events stays an ordinary subscribe grant.
	if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/tokens", `{"name":"reader","grants":[{"action":"subscribe","subject":"evt.pulse.state.>"}]}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Errorf("subscribe grant on the change events: %d %s", resp.StatusCode, out)
	}
}

// _sys.alert.> is subscribe-only: publish and request grants are refused (422) on tokens and clients, and the HTTP
// publish and the request bridge refuse the subjects whatever the token's grants.
func TestReservedAlertSubjects(t *testing.T) {
	h := newHarness(t)
	pub := h.public.URL + PublicPrefix
	for _, a := range []string{"publish", "request", "reply"} {
		g := `{"action":"` + a + `","subject":"_sys.alert.>"}`
		if a != "reply" { // tokens have no reply grant (only clients do), so the token half skips it
			if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/tokens", `{"name":"bad","grants":[`+g+`]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(out, "subscribe-only") {
				t.Errorf("token %s grant: %d %s", a, resp.StatusCode, out)
			}
		}
		if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/clients", `{"name":"bad","grants":[`+g+`]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(out, "subscribe-only") {
			t.Errorf("client %s grant: %d %s", a, resp.StatusCode, out)
		}
	}
	if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/tokens", `{"name":"reader","grants":[{"action":"subscribe","subject":"_sys.alert.>"}]}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Errorf("subscribe grant: %d %s", resp.StatusCode, out)
	}
	if resp, out := do(t, "POST", h.admin.URL+AdminPrefix+"/clients", `{"name":"reader","grants":[{"action":"subscribe","subject":"_sys.alert.>"}]}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Errorf("client subscribe grant: %d %s", resp.StatusCode, out)
	}
	wide := h.token(t, `{"name":"wide","grants":[{"action":"publish","subject":"evt.>"},{"action":"request","subject":"evt.>"}]}`)
	for _, s := range []string{"_sys.alert.cert_expiry", "_sys.alert.a.b"} {
		if resp, _ := do(t, "POST", pub+"/publish/"+s, "{}", bearer(wide, nil)); resp.StatusCode != http.StatusForbidden {
			t.Errorf("publish %s: %d", s, resp.StatusCode)
		}
		if resp, _ := do(t, "POST", pub+"/request/"+s+"?timeout_ms=300", "x", bearer(wide, nil)); resp.StatusCode != http.StatusForbidden {
			t.Errorf("request %s: %d", s, resp.StatusCode)
		}
	}
}
