package pulseoutbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/goleak"

	"github.com/aurimasniekis/go-x/backoff"
	"github.com/aurimasniekis/go-x/natsoutbox"
	"github.com/aurimasniekis/go-x/outbox"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/pulseoutbox"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func (s *testServer) connect(t *testing.T, creds []byte) natsoutbox.Conn {
	t.Helper()
	c, err := pulseoutbox.Connect(context.Background(), s.srv.ClientURL(), pulse.WithCreds(creds), pulse.WithSource("shop"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func message(id string) outbox.Message {
	return outbox.Message{ID: id, Subject: "evt.test.order.created", Type: "shop.order.created.v1", Payload: []byte(`{"order":42}`)}
}

func TestPublishMapping(t *testing.T) {
	s := startServer(t)
	c := s.connect(t, s.creds(t))
	when := "2026-01-02T03:04:05.123456789+02:00"

	for _, tt := range []struct {
		name    string
		typ     string
		payload string
		headers map[string]string
		want    map[string]string // header -> value; "" means absent
	}{
		{name: "json", typ: "shop.order.created.v1", payload: `{"order":42}`, want: map[string]string{
			envelope.HeaderContentType: envelope.ContentJSON, envelope.HeaderType: "shop.order.created.v1", envelope.HeaderSource: "shop",
		}},
		{name: "binary, untyped", payload: "\x00\x01{", want: map[string]string{
			envelope.HeaderContentType: envelope.ContentBinary, envelope.HeaderType: "",
		}},
		{name: "empty payload", want: map[string]string{envelope.HeaderContentType: envelope.ContentBinary}},
		{name: "envelope headers", payload: `{}`, headers: map[string]string{
			"Content-Type": "text/csv", "CE-Source": "billing", "Ce-Time": when,
			"nats-msg-id": "other", "Nats-Msg-Id": "other", "Ce-Type": "other.v1", "X-Trace": "abc",
		}, want: map[string]string{
			envelope.HeaderContentType: "text/csv", envelope.HeaderSource: "billing",
			envelope.HeaderTime: "2026-01-02T01:04:05.123456789Z", envelope.HeaderType: "",
			"X-Trace": "abc", "Content-Type": "", "CE-Source": "", "Ce-Time": "", "nats-msg-id": "", "Ce-Type": "",
		}},
		{name: "empty envelope headers", payload: `1`, headers: map[string]string{"content-type": "", "ce-source": "", "ce-time": ""},
			want: map[string]string{envelope.HeaderContentType: envelope.ContentJSON, envelope.HeaderSource: "shop"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := outbox.Message{ID: "evt_" + tt.name, Subject: "evt.test.order.created", Type: tt.typ, Payload: []byte(tt.payload), Headers: tt.headers}
			headers := maps.Clone(tt.headers)
			before := time.Now()
			if err := c.Publish(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			got := s.last(t)
			if got.Subject != m.Subject || string(got.Data) != tt.payload || got.Header.Get(envelope.HeaderID) != m.ID {
				t.Fatalf("got %s %q %v", got.Subject, got.Data, got.Header)
			}
			for k, v := range tt.want {
				if have := strings.Join(got.Header[k], ","); have != v {
					t.Errorf("header %s = %q, want %q", k, have, v)
				}
			}
			if tt.headers["Ce-Time"] == "" {
				sent, err := time.Parse(envelope.TimeFormat, got.Header.Get(envelope.HeaderTime))
				if err != nil || sent.Before(before.Add(-time.Second)) {
					t.Errorf("ce-time = %v (%v), want the publish time", sent, err)
				}
			}
			if !maps.Equal(headers, m.Headers) || string(m.Payload) != tt.payload {
				t.Error("the message was changed")
			}
		})
	}

	// A second publish of one ID is a success and stores nothing.
	n := s.count(t)
	for range 2 {
		if err := c.Publish(context.Background(), message("evt_dup")); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.count(t); got != n+1 {
		t.Fatalf("stored %d events, want 1", got-n)
	}
}

func checkPermanent(t *testing.T, err error, permanent bool, targets ...error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	if backoff.IsPermanent(err) != permanent || natsoutbox.IsPermanent(err) != permanent {
		t.Errorf("permanent = %v, want %v: %v", !permanent, permanent, err)
	}
	for _, target := range targets {
		if !errors.Is(err, target) {
			t.Errorf("errors.Is(%v, %v) = false", err, target)
		}
	}
}

func TestPermanentErrors(t *testing.T) {
	s := startServer(t)
	c := s.connect(t, s.creds(t))

	for _, tt := range []struct {
		name   string
		change func(*outbox.Message)
		want   error
	}{
		{"subject", func(m *outbox.Message) { m.Subject = "orders.created" }, natsoutbox.ErrInvalidSubject},
		{"wildcard", func(m *outbox.Message) { m.Subject = "evt.test.order.*" }, envelope.ErrSubject},
		{"no ID", func(m *outbox.Message) { m.ID = "" }, natsoutbox.ErrInvalidMessage},
		{"ID with a newline", func(m *outbox.Message) { m.ID = "a\nb" }, natsoutbox.ErrInvalidMessage},
		{"ID with a space around", func(m *outbox.Message) { m.ID = " a" }, natsoutbox.ErrInvalidMessage},
		{"type", func(m *outbox.Message) { m.Type = "a\r\nb" }, natsoutbox.ErrInvalidMessage},
		{"header name", func(m *outbox.Message) { m.Headers = map[string]string{"a b": "c"} }, natsoutbox.ErrInvalidMessage},
		{"header value", func(m *outbox.Message) { m.Headers = map[string]string{"a": "b\nc"} }, natsoutbox.ErrInvalidMessage},
		{"ce-time", func(m *outbox.Message) { m.Headers = map[string]string{"ce-time": "yesterday"} }, natsoutbox.ErrInvalidMessage},
		{"ce-time twice", func(m *outbox.Message) {
			m.Headers = map[string]string{"ce-time": "2026-01-02T03:04:05Z", "CE-Time": "2026-01-02T03:04:05Z"}
		}, natsoutbox.ErrInvalidMessage},
		{"blob", func(m *outbox.Message) { m.Headers = map[string]string{"Pulse-Blob": "b/n"} }, natsoutbox.ErrInvalidMessage},
		{"max_payload", func(m *outbox.Message) { m.Payload = make([]byte, maxPayload+1) }, natsoutbox.ErrPayloadTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := message("evt_1")
			tt.change(&m)
			checkPermanent(t, c.Publish(context.Background(), m), true, tt.want)
		})
	}
	if n := s.count(t); n != 0 {
		t.Fatalf("stored %d events", n)
	}
}

func TestStreamErrors(t *testing.T) {
	s := startServer(t)
	c := s.connect(t, s.creds(t))
	ctx := context.Background()
	update := func(cfg jetstream.StreamConfig) {
		cfg.Name, cfg.Subjects, cfg.Storage = pulse.DefaultStream, []string{"evt.test.>"}, jetstream.MemoryStorage
		cfg.Duplicates = 2 * time.Minute
		if _, err := s.js.UpdateStream(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}

	// Above the stream's max_msg_size.
	update(jetstream.StreamConfig{MaxMsgSize: 256})
	m := message("evt_big")
	m.Payload = make([]byte, 1024)
	checkPermanent(t, c.Publish(ctx, m), true, natsoutbox.ErrPayloadTooLarge)

	// A full stream may have room again.
	update(jetstream.StreamConfig{MaxMsgs: 1, Discard: jetstream.DiscardNew})
	if err := c.Publish(ctx, message("evt_a")); err != nil {
		t.Fatal(err)
	}
	checkPermanent(t, c.Publish(ctx, message("evt_b")), false)

	// No stream captures the subject.
	m = message("evt_c")
	m.Subject = "evt.other.order.created"
	checkPermanent(t, c.Publish(ctx, m), false, jetstream.ErrNoStreamResponse)

	// The caller gave up.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	checkPermanent(t, c.Publish(cancelled, message("evt_d")), false, context.Canceled)
}

func TestPublishDeniedTimesOut(t *testing.T) {
	s := startServer(t)
	c := s.connect(t, s.creds(t, "evt.test.>"))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	checkPermanent(t, c.Publish(ctx, message("evt_1")), false, context.DeadlineExceeded)
}

func TestConnectedAndClose(t *testing.T) {
	s := startServer(t)
	c := s.connect(t, s.creds(t))
	if !c.Connected() {
		t.Fatal("not connected")
	}
	c.Close()
	c.Close()
	if c.Connected() {
		t.Fatal("connected after Close")
	}
	checkPermanent(t, c.Publish(context.Background(), message("evt_1")), false, nats.ErrConnectionClosed)
	eventually(t, "the connections to go", func() bool { return s.srv.NumClients() == 1 }) // the test's own
}

func TestCloseWhileReconnecting(t *testing.T) {
	s := startServer(t)
	c := s.connect(t, s.creds(t))
	s.srv.Shutdown()
	s.srv.WaitForShutdown()
	eventually(t, "the loss of the connection", func() bool { return !c.Connected() })

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	checkPermanent(t, c.Publish(ctx, message("evt_1")), false)
	c.Close()
	c.Close()
	checkPermanent(t, c.Publish(context.Background(), message("evt_1")), false, nats.ErrConnectionClosed)
}

func TestNewLeavesAForeignConnectionOpen(t *testing.T) {
	s := startServer(t)
	nc := s.natsConn(t)
	client, err := pulse.New(nc, "shop")
	if err != nil {
		t.Fatal(err)
	}
	c := pulseoutbox.New(client)
	if err := c.Publish(context.Background(), message("evt_1")); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c.Close()
	if !c.Connected() || nc.IsClosed() || nc.IsDraining() {
		t.Fatal("Close closed a connection the client does not own")
	}
}

func TestSwitch(t *testing.T) {
	s := startServer(t)
	sw, err := natsoutbox.NewSwitch(func(ctx context.Context, creds []byte) (natsoutbox.Conn, error) {
		return pulseoutbox.Connect(ctx, s.srv.ClientURL(), pulse.WithCreds(creds))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sw.Close()
	if err := sw.Apply(context.Background(), []byte("not creds")); err == nil {
		t.Fatal("applied bad creds")
	}
	if err := sw.Apply(context.Background(), s.creds(t)); err != nil {
		t.Fatal(err)
	}
	if err := sw.Publish(context.Background(), message("evt_1")); err != nil {
		t.Fatal(err)
	}
	if st := sw.Status(); st.State != natsoutbox.StateConnected {
		t.Fatalf("state %v", st.State)
	}
}

// gate is a proxy that holds connections back until it is opened.
func gate(t *testing.T, target string) (addr string, accepted <-chan struct{}, open func()) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen, release := make(chan struct{}, 1), make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			seen <- struct{}{}
			<-release
			out, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, in, out)
			mu.Unlock()
			for _, p := range [][2]net.Conn{{in, out}, {out, in}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = io.Copy(p[0], p[1])
					_ = p[0].Close()
					_ = p[1].Close()
				}()
			}
		}
	}()
	open = sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		open()
		_ = l.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return l.Addr().String(), seen, open
}

// flakyProxy forwards to target. After breakIt it drops its connections and answers each new one with an INFO that
// allows no payload, then closes it; attempts gets a value for each of those. After mend it forwards again.
func flakyProxy(t *testing.T, target string) (addr string, breakIt, mend func(), attempts <-chan struct{}) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu     sync.Mutex
		broken bool
		conns  []net.Conn
		wg     sync.WaitGroup
	)
	seen := make(chan struct{}, 8)
	drop := func() {
		for _, c := range conns {
			_ = c.Close()
		}
		conns = nil
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if broken {
				_, _ = io.WriteString(in, "INFO {\"headers\":true,\"max_payload\":0}\r\n")
				_ = in.Close()
				select {
				case seen <- struct{}{}:
				default:
				}
				mu.Unlock()
				continue
			}
			out, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", target)
			if err != nil {
				_ = in.Close()
				mu.Unlock()
				continue
			}
			conns = append(conns, in, out)
			mu.Unlock()
			for _, p := range [][2]net.Conn{{in, out}, {out, in}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = io.Copy(p[0], p[1])
					_ = p[0].Close()
					_ = p[1].Close()
				}()
			}
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		drop()
		mu.Unlock()
		wg.Wait()
	})
	set := func(v bool) {
		mu.Lock()
		defer mu.Unlock()
		broken = v
		if v {
			drop()
		}
	}
	return l.Addr().String(), func() { set(true) }, func() { set(false) }, seen
}

func TestPublishStaleMaxPayload(t *testing.T) {
	s := startServer(t)
	addr, breakIt, mend, attempts := flakyProxy(t, s.srv.Addr().String())
	c, err := pulseoutbox.Connect(context.Background(), "nats://"+addr, pulse.WithCreds(s.creds(t)),
		pulse.WithNATSOptions(nats.ReconnectWait(10*time.Millisecond), nats.ReconnectJitter(0, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	breakIt()
	// By the second attempt the client has read the INFO of the first.
	<-attempts
	<-attempts
	err = c.Publish(ctx, message("evt_stale"))
	checkPermanent(t, err, false, natsoutbox.ErrNotConnected)
	if errors.Is(err, nats.ErrMaxPayload) {
		t.Errorf("the error still says max_payload: %v", err)
	}

	mend()
	eventually(t, "the reconnect", c.Connected)
	if err := c.Publish(ctx, message("evt_stale")); err != nil {
		t.Fatal(err)
	}
	if n := s.count(t); n != 1 {
		t.Fatalf("stored %d messages", n)
	}

	large := message("evt_large")
	large.Payload = make([]byte, maxPayload+1)
	checkPermanent(t, c.Publish(ctx, large), true, natsoutbox.ErrPayloadTooLarge)
}

func TestConnectContext(t *testing.T) {
	s := startServer(t)

	t.Run("nil options are skipped", func(t *testing.T) {
		c, err := pulseoutbox.Connect(context.Background(), s.srv.ClientURL(), nil, pulse.WithCreds(s.creds(t)), nil)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
	})

	t.Run("already ended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c, err := pulseoutbox.Connect(ctx, s.srv.ClientURL(), pulse.WithCreds(s.creds(t)))
		if c != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("%v %v", c, err)
		}
	})

	t.Run("a late connection is closed", func(t *testing.T) {
		addr, accepted, open := gate(t, s.srv.Addr().String())
		before := s.srv.NumClients()
		var closed sync.WaitGroup
		closed.Add(1)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-accepted
			cancel()
		}()
		c, err := pulseoutbox.Connect(ctx, "nats://"+addr, pulse.WithCreds(s.creds(t)),
			pulse.WithNATSOptions(nats.Timeout(10*time.Second), nats.ClosedHandler(func(*nats.Conn) { closed.Done() })))
		if c != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("%v %v", c, err)
		}
		open()
		closed.Wait()
		eventually(t, "the late connection to go", func() bool { return s.srv.NumClients() == before })
	})

	t.Run("the connection outlives the context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		c, err := pulseoutbox.Connect(ctx, s.srv.ClientURL(), pulse.WithCreds(s.creds(t)))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		cancel()
		if err := c.Publish(context.Background(), message("evt_1")); err != nil || !c.Connected() {
			t.Fatal(err)
		}
	})
}

// printed is everything an error and what it wraps print.
func printed(err error) string {
	if err == nil {
		return ""
	}
	out := fmt.Sprintf("%v\n%+v\n%#v\n", err, err, err)
	switch e := err.(type) { //nolint:errorlint // walks the tree node by node
	case interface{ Unwrap() error }:
		out += printed(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, w := range e.Unwrap() {
			out += printed(w)
		}
	}
	return out
}

func TestConnectErrorsHideSecrets(t *testing.T) {
	s := startServer(t)
	token, seed := s.user(t)
	creds := s.creds(t)
	const secret = "hunter2secret"

	for _, tt := range []struct {
		name string
		url  string
		opts []pulse.Option
		want error
	}{
		{name: "unparsable port", url: "nats://alice:" + secret + "/x@events.example.com:4222"},
		{name: "bad escape", url: "nats://alice:" + secret + "%zz@events.example.com:4222"},
		{name: "space", url: "nats://alice:pa " + secret + "@events example:4222"},
		{name: "no scheme", url: "alice:" + secret + "@127.0.0.1:1", want: nats.ErrNoServers},
		{name: "unreachable with a token", url: "nats://" + secret + "@127.0.0.1:1", want: nats.ErrNoServers},
		{name: "secrets in an option error", url: s.srv.ClientURL(), want: errDial, opts: []pulse.Option{
			pulse.WithNATSOptions(nats.SetCustomDialer(dialError(
				fmt.Errorf("proxy nats://alice:%s@proxy.example.com refused %s %s: %w", secret, token, seed, errDial)))),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := pulseoutbox.Connect(context.Background(), tt.url, append([]pulse.Option{pulse.WithCreds(creds)}, tt.opts...)...)
			if c != nil || err == nil {
				t.Fatalf("%v %v", c, err)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.want)
			}
			for _, bad := range []string{secret, "alice:", token, seed} {
				if strings.Contains(printed(err), bad) {
					t.Errorf("the error holds a secret: %v", err)
				}
			}
		})
	}
}

var errDial = errors.New("dial refused")

type dialer struct{ err error }

func (d dialer) Dial(string, string) (net.Conn, error) { return nil, d.err }

func dialError(err error) nats.CustomDialer { return dialer{err} }
