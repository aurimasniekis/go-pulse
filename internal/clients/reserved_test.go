package clients

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/natsauth"
)

// State change events (docs/design/states.md §5.6) are published only by pulsed: a client with an evt.> publish grant
// is refused under evt.pulse.state.> by the fixed deny, which existing clients receive with the next account push.
func TestReservedStateEventsDenied(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "wide", Grants: []natsauth.Grant{
		{Action: natsauth.ActPublish, Subject: "evt.>"},
	}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if err := nc.Publish("evt.car.driving.started", nil); err != nil {
		t.Fatal(err)
	}
	expectNoViolation(t, errs)
	_ = nc.Publish("evt.pulse.state.changed.car.driving", nil)
	expectViolation(t, errs, "evt.pulse.state.changed.car.driving")
}

// New grants inside the reserved subjects are refused (422); patterns that only overlap them stay allowed.
func TestReservedStateGrantsRefused(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, g := range []natsauth.Grant{
		{Action: natsauth.ActPublish, Subject: "evt.pulse.state.changed.car.driving"},
		{Action: natsauth.ActPublish, Subject: "evt.pulse.state.>"},
		{Action: natsauth.ActRequest, Subject: "evt.pulse.state.*.x"},
		{Action: natsauth.ActReply, Subject: "evt.pulse.state.changed.>"},
	} {
		if _, _, err := f.svc.Create(ctx, CreateInput{Name: "reserved", Grants: []natsauth.Grant{g}}, admin); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: got %v, want ErrInvalid", g, err)
		}
	}
	c, _, err := f.svc.Create(ctx, CreateInput{Name: "reader", Grants: []natsauth.Grant{
		{Action: natsauth.ActSubscribe, Subject: "evt.pulse.state.>"},
		{Action: natsauth.ActPublish, Subject: "evt.pulse.*.x"},
	}}, admin)
	if err != nil {
		t.Fatalf("subscribe and overlapping grants must stay allowed: %v", err)
	}
	if _, err := f.svc.UpdateGrants(ctx, c.ID, []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "evt.pulse.state.x"}}, c.Version, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update: got %v, want ErrInvalid", err)
	}
}

// A grant stored before the reservation does not break the account push; the deny makes it inert.
func TestReservedLegacyGrantStillPushes(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "legacy", Grants: []natsauth.Grant{
		{Action: natsauth.ActPublish, Subject: "evt.car.>"},
	}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE clients SET grants = ? WHERE id = ?",
			`[{"action":"publish","subject":"evt.car.>"},{"action":"publish","subject":"evt.pulse.state.>"}]`, c.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Sync(ctx, true); err != nil {
		t.Fatalf("push with a legacy reserved grant: %v", err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.Publish("evt.pulse.state.changed.x", nil)
	expectViolation(t, errs, "evt.pulse.state.changed.x")
}

// _sys.alert.> is subscribe-only: publish, request and reply grants are refused on create and update, subscribe stays
// allowed, and a grant stored before the restriction still pushes but cannot publish.
func TestReservedAlertGrants(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, a := range []natsauth.Action{natsauth.ActPublish, natsauth.ActRequest, natsauth.ActReply} {
		g := natsauth.Grant{Action: a, Subject: "_sys.alert.>"}
		if _, _, err := f.svc.Create(ctx, CreateInput{Name: "forger", Grants: []natsauth.Grant{g}}, admin); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: got %v, want ErrInvalid", g, err)
		}
	}
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "alerts", Grants: []natsauth.Grant{
		{Action: natsauth.ActSubscribe, Subject: "_sys.alert.>"},
	}}, admin)
	if err != nil {
		t.Fatalf("subscribe must stay allowed: %v", err)
	}
	if _, err := f.svc.UpdateGrants(ctx, c.ID, []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "_sys.alert.x"}}, c.Version, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update: got %v, want ErrInvalid", err)
	}
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE clients SET grants = ? WHERE id = ?",
			`[{"action":"subscribe","subject":"_sys.alert.>"},{"action":"publish","subject":"_sys.alert.>"}]`, c.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Sync(ctx, true); err != nil {
		t.Fatalf("push with a stored publish grant on _sys.alert.>: %v", err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.Publish("_sys.alert.forged", nil)
	expectViolation(t, errs, "_sys.alert.forged")
}

// _sys.state.> (state change notifications) is subscribe-only for clients: publish, request and reply grants are
// refused on create and update, subscribe stays allowed, and publishing there is a violation.
func TestReservedStateNotifyGrants(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, a := range []natsauth.Action{natsauth.ActPublish, natsauth.ActRequest, natsauth.ActReply} {
		for _, s := range []string{"_sys.state.>", "_sys.state.car.driving"} {
			g := natsauth.Grant{Action: a, Subject: s}
			if _, _, err := f.svc.Create(ctx, CreateInput{Name: "forger", Grants: []natsauth.Grant{g}}, admin); !errors.Is(err, ErrInvalid) {
				t.Errorf("%+v: got %v, want ErrInvalid", g, err)
			}
		}
	}
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "states", Grants: []natsauth.Grant{
		{Action: natsauth.ActSubscribe, Subject: "_sys.state.>"},
	}}, admin)
	if err != nil {
		t.Fatalf("subscribe must be allowed: %v", err)
	}
	if _, err := f.svc.UpdateGrants(ctx, c.ID, []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "_sys.state.x"}}, c.Version, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update: got %v, want ErrInvalid", err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	sub, err := nc.SubscribeSync("_sys.state.>")
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	expectNoViolation(t, errs)
	_ = sub.Unsubscribe()
	_ = nc.Publish("_sys.state.car.driving", nil)
	expectViolation(t, errs, "_sys.state.car.driving")
}

// A client whose publish grants are as broad as the service lets them be (evt.>, plus a grant on _sys.state.> stored
// before the restriction; a bare ">" is not a valid client grant) still cannot publish to the reserved state and alert
// subjects: the fixed denies win over the allow (PL-AUTH-006).
func TestBroadPublishClientKeepsFixedDenies(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	c, creds, err := f.svc.Create(ctx, CreateInput{Name: "everything", Grants: []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "evt.>"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE clients SET grants = ? WHERE id = ?",
			`[{"action":"publish","subject":"evt.>"},{"action":"publish","subject":"_sys.state.>"},{"action":"publish","subject":"_sys.alert.>"}]`, c.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Sync(ctx, true); err != nil {
		t.Fatalf("push with stored publish grants on reserved subjects: %v", err)
	}
	eh, errs := errCollector()
	nc, err := f.env.ConnectCreds(creds, eh, nats.CustomInboxPrefix(c.InboxPrefix()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.Publish("evt.x.y.z", nil) // the rest of evt.> is allowed
	_ = nc.Flush()
	expectNoViolation(t, errs)
	for _, s := range []string{"_sys.state.car.driving", "_sys.alert.forged", "evt.pulse.state.changed.car.driving"} {
		_ = nc.Publish(s, nil)
		expectViolation(t, errs, s)
	}
}

// State grants are for HTTP tokens only: clients refuse them (states have no NATS read path).
func TestStateGrantRefusedOnClients(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, _, err := f.svc.Create(ctx, CreateInput{Name: "reader", Grants: []natsauth.Grant{{Action: natsauth.ActState, Subject: "car.driving"}}}, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create: got %v, want ErrInvalid", err)
	}
	c, _, err := f.svc.Create(ctx, CreateInput{Name: "plain", Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.>"}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UpdateGrants(ctx, c.ID, []natsauth.Grant{{Action: natsauth.ActState, Subject: ">"}}, c.Version, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update: got %v, want ErrInvalid", err)
	}
}
