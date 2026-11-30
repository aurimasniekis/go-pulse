//go:build interop

package sdktest

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/clients"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// TestStateChangeVerification: against a real server, an SDK subscription delivers a genuine signed change event and
// drops a tampered one, a forged one and an unsigned one; the opt-out delivers all of them.
func TestStateChangeVerification(t *testing.T) {
	ctx := context.Background()
	env := natstest.Start(t)
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "pulse.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := clients.New(db, env.Keys, sysapi.New(env.SysConn()), nil)
	if _, err := svc.Sync(ctx, false); err != nil {
		t.Fatal(err)
	}
	ajs, _ := jetstream.New(env.AppConn())
	if _, err := streams.EnsureEvents(ctx, ajs, 256<<20, false, nil); err != nil {
		t.Fatal(err)
	}
	_, creds, err := svc.Create(ctx, clients.CreateInput{Name: "statereader",
		Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.pulse.state.>"}}}, audit.Actor{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := pulse.Connect(env.ClientURL, pulse.WithCreds(creds), pulse.WithCA([]byte(env.Keys.CACert)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	signer, err := env.Keys.StateSigner()
	if err != nil {
		t.Fatal(err)
	}
	other, err := statesig.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	// What pulsed publishes (genuine), and three copies a writer of EVENTS could produce.
	publish := func(subject, id, body string, sign func(*nats.Msg)) {
		t.Helper()
		m := &nats.Msg{Subject: subject, Data: []byte(body), Header: nats.Header{}}
		m.Header.Set("Nats-Msg-Id", id)
		if sign != nil {
			sign(m)
		}
		if _, err := ajs.PublishMsg(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	publish("evt.pulse.state.changed.door", "genuine-1", `{"name":"door","value":1}`, signer.SignMsg)
	publish("evt.pulse.state.changed.door", "unsigned-1", `{"name":"door","value":2}`, nil)
	publish("evt.pulse.state.changed.door", "forged-1", `{"name":"door","value":3}`, other.SignMsg)
	tampered := &nats.Msg{Subject: "evt.pulse.state.changed.door", Data: []byte(`{"name":"door","value":4}`), Header: nats.Header{}}
	tampered.Header.Set("Nats-Msg-Id", "tampered-1")
	signer.SignMsg(tampered)
	tampered.Data = []byte(`{"name":"door","value":5}`) // signed for another body
	if _, err := ajs.PublishMsg(ctx, tampered); err != nil {
		t.Fatal(err)
	}
	publish("evt.pulse.state.changed.door", "genuine-2", `{"name":"door","value":6}`, signer.SignMsg)

	collect := func(total int, opts ...pulse.SubOption) (ids []string, errs []error) {
		t.Helper()
		got := make(chan pulse.Event, 16)
		errCh := make(chan error, 16)
		opts = append(opts, pulse.Since(time.Now().Add(-time.Minute)), pulse.OnError(func(_ pulse.Event, err error) { errCh <- err }))
		sub, err := c.Subscribe(ctx, "evt.pulse.state.>", func(_ context.Context, e pulse.Event) error { got <- e; return nil }, opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Stop()
		deadline := time.After(10 * time.Second)
		for len(ids)+len(errs) < total {
			select {
			case e := <-got:
				ids = append(ids, e.ID)
			case err := <-errCh:
				errs = append(errs, err)
			case <-deadline:
				t.Fatalf("timed out: delivered %v, errors %v", ids, errs)
			}
		}
		return ids, errs
	}

	ids, errs := collect(5, pulse.StateKeys(signer.Key()))
	if len(ids) != 2 || ids[0] != "genuine-1" || ids[1] != "genuine-2" || len(errs) != 3 {
		t.Fatalf("verified: delivered %v, errors %v", ids, errs)
	}
	for _, err := range errs {
		if !errors.Is(err, pulse.ErrStateUnverified) {
			t.Fatalf("error %v is not ErrStateUnverified", err)
		}
	}
	// Keys from a source (the keys endpoint in production).
	fetch := func(context.Context) ([]pulse.StateKey, error) { return []pulse.StateKey{signer.Key()}, nil }
	if ids, errs = collect(5, pulse.StateKeysFunc(fetch)); len(ids) != 2 || len(errs) != 3 {
		t.Fatalf("keys func: delivered %v, errors %v", ids, errs)
	}
	// No keys configured: nothing is delivered, and ErrStateKeysMissing is reported once, not per event.
	if ids, errs = collect(1); len(ids) != 0 || len(errs) != 1 || !errors.Is(errs[0], pulse.ErrStateKeysMissing) {
		t.Fatalf("no keys: delivered %v, errors %v", ids, errs)
	}
	// Opt-out delivers everything.
	if ids, errs = collect(5, pulse.UnverifiedStateChanges()); len(ids) != 5 || len(errs) != 0 {
		t.Fatalf("opt-out: delivered %v, errors %v", ids, errs)
	}
}
