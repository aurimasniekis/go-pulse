package slowconsumers_test

import (
	"context"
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
	eng.Evaluate(ctx) // the baseline sample of the slow_consumers rule

	pub := env.AppConn()
	payload := []byte(strings.Repeat("x", 512*1024))
	deadline := time.Now().Add(20 * time.Second)
	var evs []slowconsumers.Event
	for len(evs) == 0 && time.Now().Before(deadline) {
		for range 20 {
			_ = pub.Publish("evt.big.one", payload)
		}
		_ = pub.Flush()
		time.Sleep(100 * time.Millisecond)
		if evs, err = tr.Recent(ctx, time.Time{}, 0, 0, true); err != nil {
			t.Fatal(err)
		}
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
	eng.Evaluate(ctx)
	var m dto.Metric
	if err := metrics.SlowConsumerDisconnects.WithLabelValues("media-indexer").Write(&m); err != nil {
		t.Fatal(err)
	}
	if got := m.GetCounter().GetValue(); got != 1 {
		t.Errorf("counter = %v, want 1 (the first slow consumer after start-up)", got)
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
