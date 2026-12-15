// Package natstest boots an embedded nats-server from the nats.conf that `pulsed init` generates (PL-TST-001).
package natstest

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/aurimasniekis/go-pulse/internal/bootstrap"
	"github.com/aurimasniekis/go-pulse/internal/certs"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/natsconn"
	"github.com/aurimasniekis/go-pulse/internal/secretbox"
)

// Env is a bootstrapped data layout plus a running server.
type Env struct {
	T         testing.TB
	Layout    bootstrap.Layout
	MasterKey []byte
	Keys      *bootstrap.KeySet
	Server    *server.Server // nil when running as a subprocess
	ClientURL string
	// InitOptions are the bootstrap options the environment was created with (re-run Init to re-render nats.conf).
	InitOptions bootstrap.Options
	proc        *exec.Cmd
	process     bool
	maxPending  int64
	WSPort      int
	port        int
	wsPort      int
	monPort     int
}

// RawHost is the public NATS hostname the environment is initialised with.
const RawHost = "r.pulse.test"

var (
	portMu   sync.Mutex
	portUsed = map[int]bool{}
)

// FreePort returns an unused TCP port on 127.0.0.1. It never returns the same port twice in a process and picks below
// the OS ephemeral range (32768 and up on Linux): a port the kernel just gave back from ":0" is a likely source port for
// a client connection of a parallel test, which then makes the server fail to listen ("nats server not ready").
func FreePort(t testing.TB) int {
	t.Helper()
	const lo, hi = 12000, 30000
	var lc net.ListenConfig
	portMu.Lock()
	defer portMu.Unlock()
	for range 200 {
		r, err := rand.Int(rand.Reader, big.NewInt(hi-lo))
		if err != nil {
			t.Fatal(err)
		}
		p := lo + int(r.Int64())
		if portUsed[p] {
			continue
		}
		l, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		_ = l.Close()
		portUsed[p] = true
		return p
	}
	t.Fatal("no free port found")
	return 0
}

// Options tweak Start.
type Options struct {
	NoWebsocket bool
	// Process runs a real nats-server binary (built from the pinned module) instead of the embedded server.
	// Use it for config RELOAD: the embedded server races internally during reload under -race (TEST_STRATEGY.md §3).
	Process bool
	// MaxPending overrides the server's max_pending (bytes queued per connection before it is cut off as a slow
	// consumer); embedded server only. 0 keeps the generated config's value.
	MaxPending int64
}

// Start runs bootstrap.Init into temp dirs and boots the server from the generated nats.conf.
func Start(t testing.TB, opts ...Options) *Env {
	t.Helper()
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	root := t.TempDir()
	master, err := secretbox.ParseMasterKey(secretbox.GenerateMasterKey())
	if err != nil {
		t.Fatal(err)
	}
	e := &Env{
		T:         t,
		Layout:    bootstrap.Layout{DataDir: root + "/pulsed", NATSDir: root + "/nats"},
		MasterKey: master,
		port:      FreePort(t),
		monPort:   FreePort(t),
		process:   o.Process,

		maxPending: o.MaxPending,
	}
	ws := ""
	if !o.NoWebsocket {
		e.wsPort = FreePort(t)
		e.WSPort = e.wsPort
		ws = fmt.Sprintf("127.0.0.1:%d", e.wsPort)
	}
	e.InitOptions = bootstrap.Options{
		Layout:          e.Layout,
		MasterKey:       master,
		RawHost:         RawHost,
		ClientListen:    fmt.Sprintf("127.0.0.1:%d", e.port),
		MonitorListen:   fmt.Sprintf("127.0.0.1:%d", e.monPort),
		WebsocketListen: ws,
	}
	if _, err := bootstrap.Init(e.InitOptions); err != nil {
		t.Fatal(err)
	}
	e.Keys, err = bootstrap.LoadKeySet(e.Layout.KeysFile(), master)
	if err != nil {
		t.Fatal(err)
	}
	e.ClientURL = fmt.Sprintf("tls://127.0.0.1:%d", e.port)
	e.boot()
	t.Cleanup(e.Shutdown)
	return e
}

func (e *Env) boot() {
	e.T.Helper()
	if e.process {
		e.bootProcess()
		return
	}
	opts, err := server.ProcessConfigFile(e.Layout.NATSConf())
	if err != nil {
		e.T.Fatalf("process generated nats.conf: %v", err)
	}
	opts.NoSigs = true
	if e.maxPending > 0 {
		opts.MaxPending = e.maxPending
	}
	opts.NoLog = os.Getenv("NATSTEST_LOG") == ""
	opts.Debug = os.Getenv("NATSTEST_LOG") == "debug"
	s, err := server.NewServer(opts)
	if err != nil {
		e.T.Fatalf("new server: %v", err)
	}
	if !opts.NoLog {
		s.ConfigureLogger()
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		s.Shutdown()
		e.T.Fatalf("nats server not ready: %s", e.probePorts())
	}
	e.Server = s
}

// probePorts says which of the server's ports another socket holds (EADDRINUSE), to tell a port collision from a slow
// start when the server does not become ready.
func (e *Env) probePorts() string {
	var lc net.ListenConfig
	var out []string
	for _, p := range []struct {
		name string
		port int
	}{{"client", e.port}, {"monitor", e.monPort}, {"websocket", e.wsPort}} {
		if p.port == 0 {
			continue
		}
		l, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", p.port))
		switch {
		case err == nil:
			_ = l.Close()
			out = append(out, fmt.Sprintf("%s port %d free", p.name, p.port))
		case errors.Is(err, syscall.EADDRINUSE):
			out = append(out, fmt.Sprintf("%s port %d in use (EADDRINUSE)", p.name, p.port))
		default:
			out = append(out, fmt.Sprintf("%s port %d: %v", p.name, p.port, err))
		}
	}
	return strings.Join(out, ", ")
}

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// serverBinary builds nats-server at the version pinned in go.mod (cached by the Go build cache).
func serverBinary(t testing.TB) string {
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "natstest-bin-")
		if err != nil {
			buildErr = err
			return
		}
		binPath = filepath.Join(dir, "nats-server")
		out, err := exec.CommandContext(context.Background(), "go", "build", "-o", binPath, "github.com/nats-io/nats-server/v2").CombinedOutput() //nolint:gosec // fixed args, temp path
		if err != nil {
			buildErr = fmt.Errorf("build nats-server: %w: %s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return binPath
}

func (e *Env) bootProcess() {
	e.T.Helper()
	cmd := exec.CommandContext(context.Background(), serverBinary(e.T), "-c", e.Layout.NATSConf()) //nolint:gosec // test binary
	if os.Getenv("NATSTEST_LOG") != "" {
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	}
	if err := cmd.Start(); err != nil {
		e.T.Fatal(err)
	}
	e.proc = cmd
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		d := net.Dialer{Timeout: 200 * time.Millisecond}
		if c, err := d.DialContext(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", e.port)); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.T.Fatal("nats-server process not ready")
}

// Shutdown stops the server.
func (e *Env) Shutdown() {
	if e.proc != nil {
		_ = e.proc.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = e.proc.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = e.proc.Process.Kill()
			<-done
		}
		e.proc = nil
	}
	if e.Server != nil {
		e.Server.Shutdown()
		e.Server.WaitForShutdown()
		e.Server = nil
	}
}

// Restart stops and restarts the server with the same config and store (simulates a container restart).
func (e *Env) Restart() {
	e.T.Helper()
	e.Shutdown()
	e.boot()
}

// ClientTLS trusts the internal CA and verifies the "nats" name (as pulsed does in compose).
func (e *Env) ClientTLS() *tls.Config {
	e.T.Helper()
	c, err := certs.ClientTLS("localhost", []byte(e.Keys.CACert))
	if err != nil {
		e.T.Fatal(err)
	}
	return c
}

// SysConn connects as pulsed's SYS user.
func (e *Env) SysConn() *nats.Conn {
	e.T.Helper()
	tok, seed, err := e.Keys.SysUser()
	if err != nil {
		e.T.Fatal(err)
	}
	return e.connect(tok, seed, "pulsed-sys-test", "")
}

// AppConn connects as pulsed's APP user. The APP account must have been pushed first.
func (e *Env) AppConn() *nats.Conn {
	e.T.Helper()
	tok, seed, err := e.Keys.AppUser()
	if err != nil {
		e.T.Fatal(err)
	}
	return e.connect(tok, seed, "pulsed-app-test", "")
}

// BridgeConn connects as pulsed's APP user with the request bridge's inbox prefix, as pulsed's bridge connection does.
func (e *Env) BridgeConn() *nats.Conn {
	e.T.Helper()
	tok, seed, err := e.Keys.AppUser()
	if err != nil {
		e.T.Fatal(err)
	}
	return e.connect(tok, seed, "pulsed-bridge-test", natsauth.BridgeInboxPrefix)
}

func (e *Env) connect(tok string, seed []byte, name, inboxPrefix string) *nats.Conn {
	e.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	nc, err := natsconn.Connect(ctx, natsconn.Options{URL: e.ClientURL, TLS: e.ClientTLS(), JWT: tok, Seed: seed, Name: name, InboxPrefix: inboxPrefix})
	if err != nil {
		e.T.Fatal(err)
	}
	e.T.Cleanup(nc.Close)
	return nc
}

// ConnectCreds connects with a .creds blob (as a tool would) and returns the error instead of failing.
func (e *Env) ConnectCreds(creds []byte, opts ...nats.Option) (*nats.Conn, error) {
	path := e.T.TempDir() + "/client.creds"
	if err := os.WriteFile(path, creds, 0o600); err != nil {
		return nil, err
	}
	all := append([]nats.Option{
		nats.UserCredentials(path),
		nats.Secure(e.ClientTLS()),
		nats.NoReconnect(),
		nats.Timeout(3 * time.Second),
	}, opts...)
	return nats.Connect(e.ClientURL, all...)
}

// IsAuthErr reports whether err is a NATS authorization failure.
func IsAuthErr(err error) bool {
	return err != nil && (strings.Contains(strings.ToLower(err.Error()), "authorization") ||
		strings.Contains(strings.ToLower(err.Error()), "authentication"))
}

// PublishMalformedHeaders stores a message whose header block is malformed (a line without a colon). The NATS client refuses to
// build such a block, so this speaks the protocol directly, as a publisher with a raw connection could.
func PublishMalformedHeaders(t testing.TB, env *Env, subject, payload string) {
	t.Helper()
	tok, seed, err := env.Keys.AppUser()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(context.Background(), "tcp", strings.TrimPrefix(env.ClientURL, "tls://"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(raw).ReadString('\n') // the INFO line is the first thing the server sends
	if err != nil || !strings.HasPrefix(line, "INFO ") {
		t.Fatalf("info: %q %v", line, err)
	}
	conn := tls.Client(raw, env.ClientTLS())
	if err := conn.HandshakeContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(conn)
	var info struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "INFO ")), &info); err != nil {
		t.Fatal(err)
	}
	kp, err := nkeys.FromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := kp.Sign([]byte(info.Nonce))
	pub, _ := kp.PublicKey()
	cn, _ := json.Marshal(map[string]any{"jwt": tok, "nkey": pub, "sig": base64.RawURLEncoding.EncodeToString(sig),
		"verbose": false, "pedantic": false, "headers": true, "protocol": 1, "tls_required": true})
	hdr := "NATS/1.0\r\nthis line has no colon\r\n\r\n"
	fmt.Fprintf(conn, "CONNECT %s\r\nHPUB %s %d %d\r\n%s%s\r\nPING\r\n", cn, subject, len(hdr), len(hdr)+len(payload), hdr, payload)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("publish: %v", err)
		}
		if strings.HasPrefix(line, "PONG") {
			return
		}
		if strings.HasPrefix(line, "-ERR") {
			t.Fatalf("publish refused: %s", line)
		}
	}
}
