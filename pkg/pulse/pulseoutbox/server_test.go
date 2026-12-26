package pulseoutbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"
)

// maxPayload is small so that a test can exceed it.
const maxPayload = 8 << 10

// testServer is an in-process nats-server in operator mode, with keys made for the test, one JetStream account and a
// stream that captures evt.test.>.
type testServer struct {
	srv     *server.Server
	account nkeys.KeyPair
	stream  jetstream.Stream
	js      jetstream.JetStream
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func startServer(t *testing.T) *testServer {
	t.Helper()
	str := must[string](t)
	key := must[nkeys.KeyPair](t)

	op, sys, acc := key(nkeys.CreateOperator()), key(nkeys.CreateAccount()), key(nkeys.CreateAccount())
	opClaims := jwt.NewOperatorClaims(str(op.PublicKey()))
	opClaims.SystemAccount = str(sys.PublicKey())
	decoded := must[*jwt.OperatorClaims](t)(jwt.DecodeOperatorClaims(str(opClaims.Encode(op))))

	resolver := &server.MemAccResolver{}
	for _, kp := range []nkeys.KeyPair{sys, acc} {
		claims := jwt.NewAccountClaims(str(kp.PublicKey()))
		if kp == acc {
			claims.Limits.JetStreamLimits = jwt.JetStreamLimits{MemoryStorage: -1, DiskStorage: -1, Streams: -1, Consumer: -1}
		}
		if err := resolver.Store(claims.Subject, str(claims.Encode(op))); err != nil {
			t.Fatal(err)
		}
	}
	srv := must[*server.Server](t)(server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(), MaxPayload: maxPayload,
		TrustedOperators: []*jwt.OperatorClaims{decoded}, AccountResolver: resolver,
		SystemAccount: str(sys.PublicKey()),
	}))
	srv.Start()
	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server did not start")
	}
	s := &testServer{srv: srv, account: acc}

	nc := s.natsConn(t)
	s.js = must[jetstream.JetStream](t)(jetstream.New(nc))
	s.stream = must[jetstream.Stream](t)(s.js.CreateStream(context.Background(), jetstream.StreamConfig{
		Name: pulse.DefaultStream, Subjects: []string{"evt.test.>"}, Storage: jetstream.MemoryStorage,
		Duplicates: 2 * time.Minute,
	}))
	return s
}

// user makes a user JWT and seed; deny lists subjects the user may not publish to.
func (s *testServer) user(t *testing.T, deny ...string) (token, seed string) {
	t.Helper()
	str := must[string](t)
	kp := must[nkeys.KeyPair](t)(nkeys.CreateUser())
	claims := jwt.NewUserClaims(str(kp.PublicKey()))
	claims.Tags.Add("pulse-client:test")
	claims.Pub.Deny.Add(deny...)
	return str(claims.Encode(s.account)), string(must[[]byte](t)(kp.Seed()))
}

func (s *testServer) creds(t *testing.T, deny ...string) []byte {
	t.Helper()
	token, seed := s.user(t, deny...)
	return must[[]byte](t)(jwt.FormatUserConfig(token, []byte(seed)))
}

// natsConn is a plain connection that the test owns.
func (s *testServer) natsConn(t *testing.T, opts ...nats.Option) *nats.Conn {
	t.Helper()
	token, seed := s.user(t)
	opts = append([]nats.Option{nats.UserJWTAndSeed(token, seed), nats.CustomInboxPrefix("_INBOX_test")}, opts...)
	nc := must[*nats.Conn](t)(nats.Connect(s.srv.ClientURL(), opts...))
	t.Cleanup(nc.Close)
	return nc
}

// last is the newest message of the stream.
func (s *testServer) last(t *testing.T) *jetstream.RawStreamMsg {
	t.Helper()
	info := must[*jetstream.StreamInfo](t)(s.stream.Info(context.Background()))
	return must[*jetstream.RawStreamMsg](t)(s.stream.GetMsg(context.Background(), info.State.LastSeq))
}

func (s *testServer) count(t *testing.T) uint64 {
	t.Helper()
	return must[*jetstream.StreamInfo](t)(s.stream.Info(context.Background())).State.Msgs
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
