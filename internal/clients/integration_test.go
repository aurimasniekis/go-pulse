package clients

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/certs"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/secretbox"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
)

type fixture struct {
	env *natstest.Env
	sys *sysapi.Client
	svc *Service
	db  *store.DB
}

func setup(t *testing.T, opts ...natstest.Options) *fixture {
	t.Helper()
	env := natstest.Start(t, opts...)
	db, err := store.Open(context.Background(), store.Options{Path: env.Layout.DatabaseFile()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sys := sysapi.New(env.SysConn())
	svc := New(db, env.Keys, sys, nil)
	if _, err := svc.Sync(context.Background(), false); err != nil {
		t.Fatalf("initial APP push: %v", err)
	}
	return &fixture{env: env, sys: sys, svc: svc, db: db}
}

var admin = audit.Actor{Name: "admin", IP: "127.0.0.1"}

func errCollector() (nats.Option, <-chan error) {
	ch := make(chan error, 16)
	return nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		select {
		case ch <- err:
		default:
		}
	}), ch
}

func expectViolation(t *testing.T, ch <-chan error, want string) {
	t.Helper()
	select {
	case err := <-ch:
		if !strings.Contains(err.Error(), "Permissions Violation") || !strings.Contains(err.Error(), want) {
			t.Fatalf("unexpected async error %v (want violation on %s)", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no permissions violation for %s", want)
	}
}

// drain discards the async errors received so far.
func drain(ch <-chan error) {
	for {
		select {
		case err := <-ch:
			_ = err
		default:
			return
		}
	}
}

func expectNoViolation(t *testing.T, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("unexpected async error: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
}

// PL-TST-003: creds connect with least privilege.
func TestCredsConnectAndLeastPrivilege(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "bot", Grants: []natsauth.Grant{
		{Action: natsauth.ActPublish, Subject: "evt.test.>"},
		{Action: natsauth.ActSubscribe, Subject: "evt.test.>"},
	}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(creds), "NATS USER JWT") || !strings.Contains(string(creds), "USER NKEY SEED") {
		t.Fatal("creds file malformed")
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()

	sub, err := nc.SubscribeSync("evt.test.>")
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Publish("evt.test.thing.created", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.NextMsg(2 * time.Second); err != nil {
		t.Fatalf("allowed pub/sub round trip: %v", err)
	}
	expectNoViolation(t, errs)

	_ = nc.Publish("evt.other.thing.created", nil)
	expectViolation(t, errs, "evt.other.thing.created")
	_ = nc.Publish("$JS.API.STREAM.DELETE.EVENTS", nil)
	expectViolation(t, errs, "$JS.API.STREAM.DELETE.EVENTS")
	_ = nc.Publish("$KV.anything.x", nil)
	expectViolation(t, errs, "$KV.anything.x")
	if _, err := nc.SubscribeSync("_INBOX.other.>"); err == nil {
		expectViolation(t, errs, "_INBOX.other.>")
	}

	// A client with no grants can connect but do nothing (PL-AUTH-003).
	_, creds2, err := f.svc.Create(ctx, CreateInput{Name: "empty"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	eh2, errs2 := errCollector()
	nc2, err := f.env.ConnectCreds(creds2, eh2)
	if err != nil {
		t.Fatal(err)
	}
	defer nc2.Close()
	_ = nc2.Publish("evt.test.thing.created", nil)
	expectViolation(t, errs2, "evt.test.thing.created")
}

// PL-TST-003 / PL-BAN-001: auth errors carry the client host.
func TestAuthErrorAdvisoryHasHost(t *testing.T) {
	f := setup(t)
	got := make(chan sysapi.Advisory, 4)
	sub, err := f.sys.Subscribe(sysapi.SubjAuthErr, func(a sysapi.Advisory) { got <- a })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	_ = f.env.SysConn().Flush()

	// A user claiming the APP account but signed by a key the account does not know must be rejected.
	stranger, _ := nkeys.CreateAccount()
	user, _ := nkeys.CreateUser()
	upub, _ := user.PublicKey()
	tok, _ := natsauth.UserJWT(upub, f.env.Keys.Pub(f.env.Keys.AppAccount), stranger, natsauth.UserOptions{Name: "intruder"})
	seed, _ := user.Seed()
	creds, _ := natsauth.Creds(tok, seed)
	if _, err := f.env.ConnectCreds(creds); !natstest.IsAuthErr(err) {
		t.Fatalf("stranger connected or wrong error: %v", err)
	}
	select {
	case a := <-got:
		if a.Client.Host != "127.0.0.1" {
			t.Fatalf("advisory host %q", a.Client.Host)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no CLIENT.AUTH.ERR advisory")
	}
}

// PL-AUTH-007 / G-2: revoke disconnects within 5 s and the creds stop working.
func TestRevokeDisconnects(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "doomed", Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.x.>"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	nc, err := f.env.ConnectCreds(creds, nats.ClosedHandler(func(*nats.Conn) { close(closed) }))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if conns, _ := f.svc.Connections(ctx, c.UserKey); len(conns) != 1 {
		t.Fatalf("connections before revoke: %d", len(conns))
	}
	start := time.Now()
	if err := f.svc.Revoke(ctx, c.ID, admin); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
		t.Logf("disconnected %v after revoke", time.Since(start))
	case <-time.After(5 * time.Second):
		t.Fatal("client still connected 5 s after revoke")
	}
	if _, err := f.env.ConnectCreds(creds); !natstest.IsAuthErr(err) {
		t.Fatalf("revoked creds: %v", err)
	}
	got, _ := f.svc.Get(ctx, c.ID)
	if got.Status != StatusRevoked {
		t.Fatalf("status %s", got.Status)
	}
	var n int
	_ = f.db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM audit WHERE action = 'client.revoke' AND target = ?", c.ID).Scan(&n)
	if n != 1 {
		t.Fatal("revoke not audited")
	}
}

// The APP account JWT has a size limit; updates over it are refused before anything is saved, and revocation still
// works.
func TestAccountJWTSizeGuard(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	grants := []natsauth.Grant{{Action: natsauth.ActReply, Subject: "svc.guard.>"}, {Action: natsauth.ActRequest, Subject: "svc.guard.>"}}
	a, credsA, err := f.svc.Create(ctx, CreateInput{Name: "guard-a", Grants: grants}, admin)
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := f.svc.AppAccountJWT(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SetMaxAccountJWT(len(jwt) + 16)

	// A create over the limit leaves no row.
	if _, _, err = f.svc.Create(ctx, CreateInput{Name: "guard-b", Grants: grants}, admin); !errors.Is(err, ErrAccountTooLarge) {
		t.Fatalf("create over the limit: %v", err)
	}
	var n int
	_ = f.db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM clients WHERE name = 'guard-b'").Scan(&n)
	if n != 0 {
		t.Fatalf("refused create left %d rows", n)
	}

	// A grant edit over the limit is refused and saves nothing.
	big := append([]natsauth.Grant{}, grants...)
	for i := range 40 {
		big = append(big, natsauth.Grant{Action: natsauth.ActPublish, Subject: fmt.Sprintf("evt.guard.big%d.>", i)})
	}
	if _, err := f.svc.UpdateGrants(ctx, a.ID, big, a.Version, admin); !errors.Is(err, ErrAccountTooLarge) {
		t.Fatalf("grant edit over the limit: %v", err)
	}
	got, err := f.svc.Get(ctx, a.ID)
	if err != nil || got.Version != a.Version || len(got.Grants) != len(grants) {
		t.Fatalf("grant edit changed the client: %+v %v", got, err)
	}

	// A rotation over the limit is refused; the old creds stay valid and the key unchanged.
	f.svc.SetMaxAccountJWT(len(jwt) - 1)
	if _, _, err := f.svc.Rotate(ctx, a.ID, 0, admin); !errors.Is(err, ErrAccountTooLarge) {
		t.Fatalf("rotate over the limit: %v", err)
	}
	got, err = f.svc.Get(ctx, a.ID)
	if err != nil || got.Version != a.Version || got.UserKey != a.UserKey {
		t.Fatalf("rotation changed the client: %+v %v", got, err)
	}
	closed := make(chan struct{})
	nc, err := f.env.ConnectCreds(credsA, nats.ClosedHandler(func(*nats.Conn) { close(closed) }))
	if err != nil {
		t.Fatalf("old creds after refused rotation: %v", err)
	}
	defer nc.Close()

	// Revocation shrinks the account, so it succeeds near the limit; the server learns of it and drops the client.
	f.svc.SetMaxAccountJWT(1)
	if err := f.svc.Revoke(ctx, a.ID, admin); err != nil {
		t.Fatalf("revoke over the limit: %v", err)
	}
	got, err = f.svc.Get(ctx, a.ID)
	if err != nil || got.Status != StatusRevoked {
		t.Fatalf("status after revoke: %v %v", got, err)
	}
	if _, err := f.env.ConnectCreds(credsA); !natstest.IsAuthErr(err) {
		t.Fatalf("revoked creds: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("client still connected 5 s after revoke")
	}
	// The sync loop does not get stuck on the over-limit state once the server holds the account.
	if _, err := f.svc.Sync(ctx, false); err != nil {
		t.Fatalf("sync after revoke: %v", err)
	}
}

// An account that is over the size limit can still shrink: when the server copy differs from the database (a
// revocation whose push did not happen) the sync loop applies it instead of failing on the guard forever.
func TestSyncAppliesShrinkOverLimit(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	grants := []natsauth.Grant{{Action: natsauth.ActReply, Subject: "svc.shrink.>"}, {Action: natsauth.ActRequest, Subject: "svc.shrink.>"}}
	a, credsA, err := f.svc.Create(ctx, CreateInput{Name: "shrink-a", Grants: grants}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Create(ctx, CreateInput{Name: "shrink-b", Grants: grants}, admin); err != nil {
		t.Fatal(err)
	}
	nc, err := f.env.ConnectCreds(credsA)
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()

	// Record the revocation in the database only, as if the push after it had failed.
	now := time.Now()
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE clients SET status = 'revoked', revoked_at = ?, updated_at = ?, version = version + 1 WHERE id = ?`,
			store.Ms(now), store.Ms(now), a.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO client_revocations(user_key, client_id, revoked_at, jwt_expires_at) VALUES (?, ?, ?, ?)`,
			a.UserKey, a.ID, store.Ms(now), store.Ms(a.ExpiresAt))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The server still holds the old copy and the database copy is over the limit.
	f.svc.SetMaxAccountJWT(1)
	if _, err := f.env.ConnectCreds(credsA); err != nil {
		t.Fatalf("creds before sync: %v", err)
	}
	pushed, err := f.svc.Sync(ctx, false)
	if err != nil || !pushed {
		t.Fatalf("sync over the limit: pushed=%v err=%v", pushed, err)
	}
	if _, err := f.env.ConnectCreds(credsA); !natstest.IsAuthErr(err) {
		t.Fatalf("revoked creds after sync: %v", err)
	}
}

// A blobs client can delete the ephemeral consumer an object-store read leaves behind, on the blobs stream only.
func TestBlobsClientConsumerDelete(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	appJS, err := jetstream.New(f.env.AppConn())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := streams.EnsureEvents(ctx, appJS, 256<<20, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := streams.EnsureBlobs(ctx, appJS); err != nil {
		t.Fatal(err)
	}
	// A consumer on EVENTS that is not the client's own.
	if _, err := appJS.CreateOrUpdateConsumer(ctx, streams.Events, jetstream.ConsumerConfig{Durable: "victim", AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
		t.Fatal(err)
	}
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "blobber", Grants: []natsauth.Grant{{Action: natsauth.ActBlobs}, {Action: natsauth.ActSubscribe, Subject: "evt.x.>"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := js.CreateConsumer(cctx, "OBJ_blobs", jetstream.ConsumerConfig{Name: "reader", FilterSubject: "$O.blobs.>", InactiveThreshold: time.Minute}); err != nil {
		t.Fatalf("create the read consumer: %v", err)
	}
	if err := js.DeleteConsumer(cctx, "OBJ_blobs", "reader"); err != nil {
		t.Fatalf("delete the read consumer: %v", err)
	}
	drain(errs)
	dctx, dcancel := context.WithTimeout(ctx, time.Second)
	defer dcancel()
	if err := js.DeleteConsumer(dctx, streams.Events, "victim"); err == nil {
		t.Fatal("deleted a consumer of EVENTS")
	}
	expectViolation(t, errs, "CONSUMER.DELETE.EVENTS.victim")
	if _, err := appJS.Consumer(ctx, streams.Events, "victim"); err != nil {
		t.Fatalf("the EVENTS consumer is gone: %v", err)
	}
}

// PL-AUTH-008: rotation invalidates the previous creds and issues working new ones.
func TestRotate(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, old, err := f.svc.Create(ctx, CreateInput{Name: "rot"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	_, fresh, err := f.svc.Rotate(ctx, c.ID, 0, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.ConnectCreds(old); !natstest.IsAuthErr(err) {
		t.Fatalf("old creds after rotate: %v", err)
	}
	nc, err := f.env.ConnectCreds(fresh)
	if err != nil {
		t.Fatalf("new creds: %v", err)
	}
	nc.Close()
}

// PL-TST-003: accounts persist over a server restart (resolver dir) without a re-push.
func TestAccountsPersistOverRestart(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	_, creds, err := f.svc.Create(ctx, CreateInput{Name: "survivor"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	f.env.Restart()
	nc, err := f.env.ConnectCreds(creds)
	if err != nil {
		t.Fatalf("connect after restart: %v", err)
	}
	nc.Close()
	sys := sysapi.New(f.env.SysConn())
	svc := New(f.db, f.env.Keys, sys, nil)
	pushed, err := svc.Sync(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if pushed {
		t.Fatal("account was considered stale after restart")
	}
}

// PL-AUTH-009 (behavior record): a grant edit is pushed through the scoped key; check what connected clients see.
func TestGrantEditAppliesWithoutNewCreds(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "editable"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UpdateGrants(ctx, c.ID, []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "evt.edit.>"}}, c.Version, admin); err != nil {
		t.Fatal(err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.Publish("evt.edit.a.b", nil)
	expectNoViolation(t, errs)
	// Stale version is rejected.
	if _, err := f.svc.UpdateGrants(ctx, c.ID, nil, c.Version, admin); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
}

// PL-TST-003: RELOAD with a new certificate is served to new connections.
func TestReloadServesNewCert(t *testing.T) {
	f := setup(t, natstest.Options{Process: true})
	ctx := context.Background()
	served := func() string {
		var serial string
		tc := f.env.ClientTLS()
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			serial = certs.SerialHex(cs.PeerCertificates[0])
			return nil
		}
		tok, seed, _ := f.env.Keys.SysUser()
		nc, err := nats.Connect(f.env.ClientURL, nats.Secure(tc), nats.UserJWTAndSeed(tok, string(seed)))
		if err != nil {
			t.Fatal(err)
		}
		nc.Close()
		return serial
	}
	before := served()
	ca, _ := f.env.Keys.CA()
	leaf, err := ca.IssueServer([]string{"localhost", "127.0.0.1"}, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := secretbox.WriteFileAtomic(f.env.Layout.ServerKey(), leaf.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := secretbox.WriteFileAtomic(f.env.Layout.ServerCert(), leaf.CertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.sys.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	after := served()
	if after == before || after != certs.SerialHex(leaf.Cert) {
		t.Fatalf("serial before %s after %s want %s", before, after, certs.SerialHex(leaf.Cert))
	}
}

// ADR-0025: a grant edit disconnects the client's current connections (the server drops users of a changed scoped
// signer); a reconnecting client comes back with the new permissions and keeps its creds.
func TestGrantEditReconnectsConnectedClient(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "live"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	eh, errs := errCollector()
	reconnected := make(chan struct{}, 1)
	allowReconnect := func(o *nats.Options) error {
		o.AllowReconnect, o.MaxReconnect, o.ReconnectWait = true, -1, 100*time.Millisecond
		return nil
	}
	nc, err := f.env.ConnectCreds(creds, eh, allowReconnect, nats.ReconnectHandler(func(*nats.Conn) { reconnected <- struct{}{} }))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.Publish("evt.live.a.b", nil)
	expectViolation(t, errs, "evt.live.a.b")
	if _, err := f.svc.UpdateGrants(ctx, c.ID, []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "evt.live.>"}}, c.Version, admin); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not reconnect after grant edit")
	}
	for len(errs) > 0 {
		t.Logf("async error around reconnect (expected): %v", <-errs)
	}
	_ = nc.Publish("evt.live.a.b", nil)
	expectNoViolation(t, errs)
}

// ADR-0044: a reply grant answers the inboxes of clients allowed to request the subject and the request bridge's
// inbox; any other reply subject is refused.
func TestResponsesReachRequesterInboxes(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	create := func(name string, gs ...natsauth.Grant) (*Client, []byte) {
		t.Helper()
		c, creds, err := f.svc.Create(ctx, CreateInput{Name: name, Grants: gs}, admin)
		if err != nil {
			t.Fatal(err)
		}
		return c, creds
	}
	_, rCreds := create("responder", natsauth.Grant{Action: natsauth.ActReply, Subject: "svc.echo.>"})
	q, qCreds := create("requester", natsauth.Grant{Action: natsauth.ActRequest, Subject: "svc.echo.ping"})
	p, pCreds := create("publisher", natsauth.Grant{Action: natsauth.ActPublish, Subject: "svc.*.ping"})
	o, _ := create("other", natsauth.Grant{Action: natsauth.ActRequest, Subject: "svc.other"})

	eh, errs := errCollector()
	rc, err := f.env.ConnectCreds(rCreds, eh)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if _, err := rc.Subscribe("svc.echo.>", func(m *nats.Msg) { _ = m.Respond(append([]byte("echo:"), m.Data...)) }); err != nil {
		t.Fatal(err)
	}
	if err := rc.Flush(); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		client *Client
		creds  []byte
	}{{q, qCreds}, {p, pCreds}} {
		nc, err := f.env.ConnectCreds(c.creds, nats.CustomInboxPrefix(c.client.InboxPrefix()))
		if err != nil {
			t.Fatal(err)
		}
		reply, err := nc.Request("svc.echo.ping", []byte(c.client.Name), 3*time.Second)
		nc.Close()
		if err != nil || string(reply.Data) != "echo:"+c.client.Name {
			t.Fatalf("%s: request: %v", c.client.Name, err)
		}
	}
	expectNoViolation(t, errs)

	bridge := f.env.BridgeConn()
	inbox := natsauth.BridgeInboxPrefix + ".0123456789abcdef"
	sub, err := bridge.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if err := bridge.PublishRequest("svc.echo.ping", inbox, []byte("bridge")); err != nil {
		t.Fatal(err)
	}
	if m, err := sub.NextMsg(3 * time.Second); err != nil || string(m.Data) != "echo:bridge" {
		t.Fatalf("bridge request: %v", err)
	}
	expectNoViolation(t, errs)

	// Reply subjects outside the authorized inboxes are refused, fixed denies included.
	pulsed := f.env.AppConn()
	for _, reply := range []string{o.InboxPrefix() + ".x", "_INBOX.x", "evt.other.x", "$KV.b.k", "$SYS.x"} {
		watch, err := pulsed.SubscribeSync(reply)
		if err != nil {
			t.Fatal(err)
		}
		_ = pulsed.Flush()
		if err := pulsed.PublishRequest("svc.echo.ping", reply, nil); err != nil {
			t.Fatal(err)
		}
		expectViolation(t, errs, reply)
		if m, err := watch.NextMsg(200 * time.Millisecond); err == nil {
			t.Fatalf("answer delivered to %s: %q", reply, m.Data)
		}
		_ = watch.Unsubscribe()
	}
}

// responseTargets lists every fixed publish deny as a concrete subject, plus one subject no grant covers.
func responseTargets(t *testing.T) []string {
	t.Helper()
	perms, err := natsauth.Permissions("abcdef", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range perms.Pub.Deny {
		switch {
		case !strings.HasSuffix(d, ".>"):
			out = append(out, d)
		case strings.HasPrefix(d, "$JS."):
			out = append(out, strings.TrimSuffix(d, ">")+"SCRATCH")
		default:
			out = append(out, strings.TrimSuffix(d, ">")+"b.k")
		}
	}
	// evt.pulse.state.changed.x: a concrete change event subject inside the reserved evt.pulse.state.> deny.
	return append(out, "evt.pulse.state.changed.x", "evt.other.x")
}

// ADR-0044: the fixed publish denies (PL-AUTH-006) and the allow list hold for answers too, whichever way the
// message reached the responder.
func TestResponsesHonourFixedDenies(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	pulsed := f.env.AppConn()
	js, err := jetstream.New(pulsed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := streams.EnsureEvents(ctx, js, 1<<30, false, nil); err != nil {
		t.Fatal(err)
	}
	scratch, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "SCRATCH", Subjects: []string{"scratch.>"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, "scratch.a", []byte("seed")); err != nil {
		t.Fatal(err)
	}
	count := func(name string) uint64 {
		t.Helper()
		s, err := js.Stream(ctx, name)
		if err != nil {
			t.Fatalf("stream %s: %v", name, err)
		}
		info, err := s.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return info.State.Msgs
	}
	scratchBefore, eventsBefore := count("SCRATCH"), count("EVENTS")
	_ = scratch

	create := func(name string, gs ...natsauth.Grant) (*Client, []byte) {
		t.Helper()
		c, creds, err := f.svc.Create(ctx, CreateInput{Name: name, Grants: gs}, admin)
		if err != nil {
			t.Fatal(err)
		}
		return c, creds
	}
	_, rCreds := create("responder",
		natsauth.Grant{Action: natsauth.ActReply, Subject: "svc.echo.>"},
		natsauth.Grant{Action: natsauth.ActRequest, Subject: "svc.echo.self"},
		natsauth.Grant{Action: natsauth.ActSubscribe, Subject: "svc.plain.>"})
	q, qCreds := create("requester",
		natsauth.Grant{Action: natsauth.ActRequest, Subject: "svc.echo.ping"},
		natsauth.Grant{Action: natsauth.ActPublish, Subject: "svc.plain.x"})

	eh, errs := errCollector()
	rc, err := f.env.ConnectCreds(rCreds, eh, nats.CustomInboxPrefix("_INBOX_responder"))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	answer := func(m *nats.Msg) { _ = m.Respond([]byte("answer")) }
	for _, s := range []string{"svc.echo.>", "svc.plain.>"} {
		if _, err := rc.Subscribe(s, answer); err != nil {
			t.Fatal(err)
		}
	}
	if err := rc.Flush(); err != nil {
		t.Fatal(err)
	}
	qeh, qerrs := errCollector()
	qc, err := f.env.ConnectCreds(qCreds, qeh, nats.CustomInboxPrefix(q.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer qc.Close()

	shapes := []struct {
		name string
		send func(reply string) error
	}{
		{"from another client", func(reply string) error { return qc.PublishRequest("svc.echo.ping", reply, nil) }},
		{"from the responder", func(reply string) error { return rc.PublishRequest("svc.echo.self", reply, nil) }},
		{"plain subscription", func(reply string) error { return qc.PublishRequest("svc.plain.x", reply, nil) }},
	}
	for _, target := range responseTargets(t) {
		watch, err := pulsed.SubscribeSync(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := pulsed.Flush(); err != nil {
			t.Fatal(err)
		}
		for _, sh := range shapes {
			drain(errs)
			drain(qerrs)
			if err := sh.send(target); err != nil {
				t.Fatal(err)
			}
			// Reserved JetStream subjects are refused at the sender (nats-server >= 2.15.3); every other target is
			// refused when the responder answers.
			violations := errs
			if strings.HasPrefix(target, "$JS.") {
				violations = qerrs
				if sh.name == "from the responder" {
					violations = errs
				}
			}
			expectViolation(t, violations, target)
			if m, err := watch.NextMsg(100 * time.Millisecond); err == nil {
				t.Fatalf("%s: %s: answer delivered: %q", target, sh.name, m.Data)
			}
		}
		_ = watch.Unsubscribe()
	}
	if got := count("SCRATCH"); got != scratchBefore {
		t.Fatalf("SCRATCH messages %d, want %d", got, scratchBefore)
	}
	if got := count("EVENTS"); got != eventsBefore {
		t.Fatalf("EVENTS messages %d, want %d", got, eventsBefore)
	}
}

// A client holding only read grants cannot name a reserved JetStream subject as the reply subject of its requests
// (nats-server >= 2.15.3).
func TestJetStreamReplySubjectsRefused(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	js, err := jetstream.New(f.env.AppConn())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := streams.EnsureEvents(ctx, js, 1<<30, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "SCRATCH", Subjects: []string{"scratch.>"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, "evt.test.seed", []byte("seed")); err != nil {
		t.Fatal(err)
	}
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "reader", Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.test.>"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	requests := []string{
		"$JS.API.INFO",
		"$JS.API.STREAM.INFO.EVENTS",
		"$JS.API.CONSUMER.CREATE.EVENTS.c1.evt.test.>",
		"$JS.API.CONSUMER.INFO.EVENTS.c1",
		"$JS.API.CONSUMER.MSG.NEXT.EVENTS.c1",
		"$JS.API.DIRECT.GET.EVENTS.evt.test.seed",
		"$JS.ACK.EVENTS.c1.1.1.1.1.0",
	}
	replies := []string{"$JS.API.STREAM.DELETE.SCRATCH", "$JS.API.STREAM.PURGE.SCRATCH", "$JS.API.INFO"}
	for _, req := range requests {
		for _, reply := range replies {
			drain(errs)
			if err := nc.PublishRequest(req, reply, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-errs:
				if !strings.Contains(err.Error(), "Permissions Violation for Publish with Reply") {
					t.Fatalf("%s reply %s: unexpected error %v", req, reply, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s reply %s: not refused", req, reply)
			}
		}
	}
	s, err := js.Stream(ctx, "SCRATCH")
	if err != nil {
		t.Fatalf("SCRATCH gone: %v", err)
	}
	if info, err := s.Info(ctx); err != nil || info.State.Msgs != 0 {
		t.Fatalf("SCRATCH info: %v", err)
	}
	if _, err := js.Stream(ctx, "EVENTS"); err != nil {
		t.Fatalf("EVENTS: %v", err)
	}
}

// PL-AUTH-009: a responder reconnects with new allows when the set of clients allowed to request from it changes.
func TestResponderReconnectsWhenRequestersChange(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	_, rCreds, err := f.svc.Create(ctx, CreateInput{Name: "responder", Grants: []natsauth.Grant{{Action: natsauth.ActReply, Subject: "svc.echo.>"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	eh, errs := errCollector()
	reconnected := make(chan struct{}, 4)
	rc, err := f.env.ConnectCreds(rCreds, eh,
		func(o *nats.Options) error {
			o.AllowReconnect, o.MaxReconnect, o.ReconnectWait = true, -1, 100*time.Millisecond
			return nil
		},
		nats.ReconnectHandler(func(*nats.Conn) { reconnected <- struct{}{} }))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if _, err := rc.Subscribe("svc.echo.>", func(m *nats.Msg) { _ = m.Respond([]byte("answer")) }); err != nil {
		t.Fatal(err)
	}
	waitReconnect := func(what string) {
		t.Helper()
		select {
		case <-reconnected:
		case <-time.After(5 * time.Second):
			t.Fatalf("responder did not reconnect after %s", what)
		}
		drain(errs)
		if err := rc.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	pulsed := f.env.AppConn()
	probe := func(inbox string) bool { // true when the responder's answer to inbox goes out
		t.Helper()
		sub, err := pulsed.SubscribeSync(inbox)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sub.Unsubscribe() }()
		_ = pulsed.Flush()
		if err := pulsed.PublishRequest("svc.echo.ping", inbox, nil); err != nil {
			t.Fatal(err)
		}
		_, err = sub.NextMsg(time.Second)
		return err == nil
	}

	q, _, err := f.svc.Create(ctx, CreateInput{Name: "requester", Grants: []natsauth.Grant{{Action: natsauth.ActRequest, Subject: "svc.echo.ping"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	waitReconnect("a requester was added")
	if !probe(q.InboxPrefix() + ".x") {
		t.Fatal("answer to the new requester's inbox was refused")
	}
	q, err = f.svc.UpdateGrants(ctx, q.ID, []natsauth.Grant{{Action: natsauth.ActRequest, Subject: "svc.other"}}, q.Version, admin)
	if err != nil {
		t.Fatal(err)
	}
	waitReconnect("a requester lost its grant")
	if probe(q.InboxPrefix() + ".x") {
		t.Fatal("answer to a client without a matching grant went out")
	}
	expectViolation(t, errs, q.InboxPrefix()+".x")
}

// A client may hold 256 grants (one durable per subscription): the user JWT carries no permissions (the scope
// template does), and the account JWT stays far below the push limit.
func TestMaxGrantsJWTSize(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	grants := make([]natsauth.Grant, 0, 256)
	for i := range 256 {
		grants = append(grants, natsauth.Grant{Action: natsauth.ActDurable, Subject: fmt.Sprintf("evt.sub%d.item.>", i), Name: fmt.Sprintf("sub%d", i)})
	}
	_, creds, err := f.svc.Create(ctx, CreateInput{Name: "many", Grants: grants}, admin)
	if err != nil {
		t.Fatalf("create with 256 durable grants: %v", err)
	}
	account, err := f.svc.AppAccountJWT(ctx)
	if err != nil {
		t.Fatal(err)
	}
	userJWT := ""
	lines := strings.Split(string(creds), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "-----BEGIN NATS USER JWT") && i+1 < len(lines) {
			userJWT = strings.TrimSpace(lines[i+1])
		}
	}
	if userJWT == "" {
		t.Fatal("no user JWT in the creds")
	}
	t.Logf("256 durable grants: user JWT %d bytes, account JWT %d bytes (push limit %d)", len(userJWT), len(account), DefaultMaxAccountJWT)
	if len(userJWT) > 4<<10 {
		t.Fatalf("user JWT %d bytes", len(userJWT))
	}
	if len(account) > DefaultMaxAccountJWT/4 {
		t.Fatalf("account JWT %d bytes is not well under the %d limit", len(account), DefaultMaxAccountJWT)
	}
}
