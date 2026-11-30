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
