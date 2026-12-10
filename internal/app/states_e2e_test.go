package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
	"github.com/aurimasniekis/go-pulse/internal/tokens"
	"github.com/aurimasniekis/go-pulse/pkg/pulse"
)

// TestStatesCarDrivingEndToEnd is the States use case end to end against a real pulsed (docs/design/states.md): a car
// publishes start and stop events and the value is read back over HTTP, protected (a token with a narrow state grant;
// 404 without one) and public (PULSE_STATES_PUBLIC on), with an active counter and a windowed count, and the change
// is observed as an ordinary event in EVENTS. Every wait polls with a deadline.
func TestStatesCarDrivingEndToEnd(t *testing.T) {
	env := natstest.Start(t)
	cfg := testConfig(t, env)
	cfg.StatesPublic = true
	ctx := context.Background()
	a, err := Start(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Shutdown(ctx)

	const started, stopped = "evt.car.driving.started", "evt.car.driving.stopped"
	toggle := func(name, vis string) states.Input {
		return states.Input{Name: name, Filters: []string{started, stopped},
			Set: "subject == '" + started + "'", Clear: "subject == '" + stopped + "'", Value: "true",
			Initial: json.RawMessage("false"), Visibility: vis, ChangeEvents: true, Enabled: true}
	}
	counter := states.Input{Name: "car.trips", Filters: []string{started}, Set: "true", Value: "state.value + 1",
		Initial: json.RawMessage("0"), Visibility: states.Protected, Backfill: "none", Enabled: true}
	windowed := states.Input{Name: "car.recent", Filters: []string{started}, Set: "true", Value: "window.w.count",
		Initial: json.RawMessage("0"), Visibility: states.Protected, Backfill: "none", Enabled: true,
		Windows: []states.Window{{Name: "w", DurationSeconds: 60}}}
	for _, in := range []states.Input{toggle("car.driving", states.Public), toggle("car.engine", states.Protected), counter, windowed} {
		if _, err := a.States.Create(ctx, in, audit.System); err != nil {
			t.Fatalf("create %s: %v", in.Name, err)
		}
	}
	a.StateEng.Reload()
	// Wait until the engine has taken over every create request (§5.4 skip point) and finished it. Create only
	// signals the engine; until it rereads the definitions, an event is already behind the skip point it will record.
	// car.recent has backfill "none", so its rules never see such an event (its rebuilt window does), and its value
	// would stay at the initial 0.
	for deadline := time.Now().Add(10 * time.Second); ; {
		pending := ""
		for _, name := range []string{"car.driving", "car.engine", "car.trips", "car.recent"} {
			st, err := a.States.GetByName(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			if st.Backfilling {
				pending = name
				break
			}
		}
		if pending == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: create backfill not finished within 10s", pending)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A token for the protected car states only: a narrow wildcard state grant, no publish.
	_, secret, err := tokens.New(a.DB).Create(ctx, tokens.CreateInput{Name: "car-widget", ExpiresIn: time.Hour,
		Grants: []natsauth.Grant{{Action: natsauth.ActState, Subject: "car.*"}}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := tokens.New(a.DB).Create(ctx, tokens.CreateInput{Name: "home-widget", ExpiresIn: time.Hour,
		Grants: []natsauth.Grant{{Action: natsauth.ActState, Subject: "home.*"}}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}

	base := "http://" + cfg.PublicAddr + "/api/v1/states/"
	read := func(name, token string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+name+"/value", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	// waitValue polls until the state reads as want.
	waitValue := func(name, token, want string, within time.Duration) {
		t.Helper()
		deadline := time.Now().Add(within)
		var code int
		var body, lastOK string
		for {
			code, body = read(name, token)
			if code == http.StatusOK {
				if body == want {
					return
				}
				lastOK = body
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: want %s within %s, last read %d %q, last successful read %q", name, want, within, code, body, lastOK)
			}
			// The public listener allows 20 requests/s per address (burst 40): poll below that or the polling itself gets 429.
			time.Sleep(100 * time.Millisecond)
		}
	}

	// The change events are read from EVENTS like any subscriber would (an ordered consumer, from now on).
	cons, err := a.JS.OrderedConsumer(ctx, streams.Events, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{"evt.pulse.state.changed.car.engine"}, DeliverPolicy: jetstream.DeliverNewPolicy})
	if err != nil {
		t.Fatal(err)
	}
	changes := make(chan states.ChangeDoc, 16)
	cc, err := cons.Consume(func(m jetstream.Msg) {
		var d states.ChangeDoc
		if json.Unmarshal(m.Data(), &d) == nil {
			if h := m.Headers().Get("type"); h != "" && h != states.ChangeType {
				return
			}
			changes <- d
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Stop()

	// Initial values; the engine has to have loaded the definitions.
	// Polling uses the token (tokenless reads have a small per-IP rate limit; a public state needs no grant to read);
	// single tokenless reads confirm what an anonymous caller sees.
	waitValue("car.driving", secret, "false", 10*time.Second)
	anon := func(name, want string) {
		t.Helper()
		if code, body := read(name, ""); code != http.StatusOK || body != want {
			t.Errorf("anonymous read of %s: %d %q, want %s", name, code, body, want)
		}
	}
	anon("car.driving", "false")
	waitValue("car.engine", secret, "false", 10*time.Second)
	waitValue("car.trips", secret, "0", 10*time.Second)

	pc, err := pulse.New(a.AppConn, "app-test")
	if err != nil {
		t.Fatal(err)
	}
	send := func(subject, typ string) {
		t.Helper()
		if _, err := pc.Publish(ctx, subject, typ, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Start: the public and the protected value flip within a second of the publish.
	sent := time.Now()
	send(started, "car.driving.started.v1")
	for _, name := range []string{"car.driving", "car.engine"} {
		waitValue(name, secret, "true", 5*time.Second)
		if since := time.Since(sent); since >= time.Second {
			t.Errorf("%s flipped %s after the publish on start, want under 1s", name, since)
		}
	}
	anon("car.driving", "true")
	waitValue("car.trips", secret, "1", 5*time.Second)
	waitValue("car.recent", secret, "1", 5*time.Second)

	// The change event in EVENTS.
	select {
	case d := <-changes:
		if d.Name != "car.engine" || !d.Active || string(d.Value) != "true" {
			t.Fatalf("change event: %+v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no evt.pulse.state.changed.car.engine event in EVENTS")
	}

	// Stop: both flip back within a second; counters keep their value.
	sent = time.Now()
	send(stopped, "car.driving.stopped.v1")
	for _, name := range []string{"car.driving", "car.engine"} {
		waitValue(name, secret, "false", 5*time.Second)
		if since := time.Since(sent); since >= time.Second {
			t.Errorf("%s flipped %s after the publish on stop, want under 1s", name, since)
		}
	}
	anon("car.driving", "false")
	select {
	case d := <-changes:
		if d.Name != "car.engine" || d.Active || string(d.Value) != "false" {
			t.Fatalf("stop change event: %+v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no change event for the stop")
	}

	// A second trip: the counter and the windowed count both reach 2.
	send(started, "car.driving.started.v1")
	waitValue("car.trips", secret, "2", 5*time.Second)
	waitValue("car.recent", secret, "2", 5*time.Second)

	// Protected reads need a token with a grant that covers the state: 404 (never 401 or 403) otherwise.
	for _, c := range []struct{ name, token string }{
		{"car.engine", ""}, {"car.trips", ""}, {"car.engine", other}} {
		if code, body := read(c.name, c.token); code != http.StatusNotFound {
			t.Errorf("%s with token %q: %d %q, want 404", c.name, c.token, code, body)
		}
	}
	// The public state stays readable without a token.
	anon("car.driving", "true")
	// A token that does not exist is the one 401, not a 404.
	if code, _ := read("car.engine", "not-a-token"); code != http.StatusUnauthorized {
		t.Errorf("unknown token: %d, want 401", code)
	}
}
