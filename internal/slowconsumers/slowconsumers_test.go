package slowconsumers_test

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	dto "github.com/prometheus/client_model/go"

	"github.com/aurimasniekis/go-pulse/internal/alerts"
	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/clients"
	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/slowconsumers"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
)

// stallConn is a TCP connection whose reads can be frozen: the server's writes then back up until it cuts the
// connection off as a slow consumer.
type stallConn struct {
	net.Conn
	stalled *atomic.Bool
}

func (c stallConn) Read(p []byte) (int, error) {
	for c.stalled.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	return c.Conn.Read(p)
}

type stallDialer struct{ stalled *atomic.Bool }

func (d stallDialer) Dial(network, addr string) (net.Conn, error) {
	c, err := net.DialTimeout(network, addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	return stallConn{Conn: c, stalled: d.stalled}, nil
}

// A subscriber that stops reading is disconnected by the real server; the tracker names it as its Pulse client.
func TestSlowConsumerIsNamed(t *testing.T) {
	env := natstest.Start(t, natstest.Options{MaxPending: 2 << 20})
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: env.Layout.DatabaseFile()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sys := sysapi.New(env.SysConn())
	svc := clients.New(db, env.Keys, sys, nil)
	c, creds, err := svc.Create(ctx, clients.CreateInput{Name: "media-indexer", Grants: []natsauth.Grant{
		{Action: natsauth.ActSubscribe, Subject: "evt.>"},
	}}, audit.Actor{Name: "admin", IP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, false); err != nil {
		t.Fatal(err)
	}

	var stalled atomic.Bool
	closed := make(chan struct{}, 1)
	nc, err := env.ConnectCreds(creds, nats.Name("indexer-worker-1"), nats.CustomInboxPrefix(c.InboxPrefix()),
		nats.SetCustomDialer(stallDialer{&stalled}), nats.ClosedHandler(func(*nats.Conn) { closed <- struct{}{} }),
		nats.DisconnectErrHandler(func(*nats.Conn, error) {}))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if _, err := nc.Subscribe("evt.big.*", func(*nats.Msg) {}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	stalled.Store(true)

	tr := slowconsumers.New(sys, func(ctx context.Context) (map[string]slowconsumers.ClientRef, error) {
		list, err := svc.List(ctx)
		if err != nil {
			return nil, err
		}
		m := map[string]slowconsumers.ClientRef{}
		for _, c := range list {
			m[c.UserKey] = slowconsumers.ClientRef{ID: c.ID, Name: c.Name}
		}
		return m, nil
	})
	eng := alerts.New(db, alerts.Providers{Sys: sys, Slow: tr}, alerts.Options{})
	if err := eng.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	// The slow_consumers rule is disabled: the counter must still follow the server without anyone reading Recent.
	eng.Evaluate(ctx) // the baseline sample of the enabled rule
	if err := setSlowRule(ctx, eng, false); err != nil {
		t.Fatal(err)
	}
	before := counterValue(t, "media-indexer")

	pub := env.AppConn()
	payload := []byte(strings.Repeat("x", 512*1024))
	deadline := time.Now().Add(20 * time.Second)
	for {
		v, err := sys.Varz(ctx) // wait for the close without the tracker
		if err != nil {
			t.Fatal(err)
		}
		if v.SlowConsumers > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no slow consumer disconnect within 20s")
		}
		for range 20 {
			_ = pub.Publish("evt.big.one", payload)
		}
		_ = pub.Flush()
		time.Sleep(100 * time.Millisecond)
	}
	for range 50 { // the closed entry is saved just after the server counts the close
		cz, err := sys.Connz(ctx, sysapi.ConnzOptions{State: sysapi.ConnClosed, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(cz.Conns) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	eng.Evaluate(ctx)
	if got := counterValue(t, "media-indexer") - before; got != 1 {
		t.Fatalf("counter delta = %v with the rule disabled and nobody calling Recent, want 1", got)
	}
	eng.Evaluate(ctx)
	if got := counterValue(t, "media-indexer") - before; got != 1 {
		t.Fatalf("counter delta = %v after another tick, want still 1", got)
	}
	evs, err := tr.Recent(ctx, time.Time{}, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("got %d slow consumer events, want 1", len(evs))
	}
	e := evs[0]
	if e.ClientName != "media-indexer" || e.ClientID != c.ID || e.ConnName != "indexer-worker-1" || e.Kind != "client" {
		t.Errorf("identity: %+v", e)
	}
	if !strings.HasPrefix(e.Reason, "Slow Consumer") || e.Pending <= 0 || e.Time.IsZero() {
		t.Errorf("reason/pending/time: %+v", e)
	}
	if len(e.Subjects) != 1 || e.Subjects[0] != "evt.big.*" {
		t.Errorf("subjects: %v", e.Subjects)
	}
	v, err := sys.Varz(ctx)
	if err != nil || v.SlowConsumers != 1 || v.SlowConsumerStats.Clients != 1 {
		t.Errorf("varz: %+v %v", v.SlowConsumerStats, err)
	}
	if got := slowconsumers.Summarize(evs, 5); !strings.HasPrefix(got, "media-indexer (client), 1 slow-consumer disconnect, pending ") {
		t.Errorf("summary: %q", got)
	}
	if err := setSlowRule(ctx, eng, true); err != nil {
		t.Fatal(err)
	}
	eng.Evaluate(ctx)
	if got := counterValue(t, "media-indexer") - before; got != 1 {
		t.Errorf("counter delta = %v after enabling the rule, want 1", got)
	}
	rules, err := eng.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var summary string
	for _, r := range rules {
		if r.Kind == alerts.KindSlowConsumers && len(r.Instances) == 1 {
			summary = r.Instances[0].Summary
		}
	}
	if want := "1 new slow consumers in the last 10 minutes: media-indexer (client), 1 slow-consumer disconnect, pending "; !strings.HasPrefix(summary, want) || strings.Contains(summary, "not attributed") {
		t.Errorf("alert summary %q, want prefix %q", summary, want)
	}
	if recent, _ := tr.Recent(ctx, time.Now().Add(time.Minute), 0, time.Minute, false); len(recent) != 0 {
		t.Errorf("since filter kept %d events", len(recent))
	}
}

func counterValue(t *testing.T, client string) float64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.SlowConsumerDisconnects.WithLabelValues(client).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func setSlowRule(ctx context.Context, eng *alerts.Engine, enabled bool) error {
	rules, err := eng.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range rules {
		if r.Kind == alerts.KindSlowConsumers {
			_, err := eng.Update(ctx, r.ID, alerts.RuleInput{Enabled: enabled, Severity: r.Severity, Params: r.Params, ForSeconds: r.ForSeconds},
				audit.Actor{Name: "admin", IP: "127.0.0.1"})
			return err
		}
	}
	return fmt.Errorf("no slow_consumers rule")
}
