package pulseoutbox_test

import (
	"context"
	"database/sql"
	"log"

	"github.com/aurimasniekis/go-x/natsoutbox"
	"github.com/aurimasniekis/go-x/outbox"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/pulseoutbox"
)

// settings is what the application stores about its Pulse connection.
type settings struct {
	URL   string
	Creds []byte
}

// A Switch follows the application's settings and is the publisher of its outbox relay.
func Example() {
	ctx := context.Background()
	var db *sql.DB // the application's database, with the outbox table
	var current settings

	sw, err := natsoutbox.NewSwitch(func(ctx context.Context, s settings) (natsoutbox.Conn, error) {
		return pulseoutbox.Connect(ctx, s.URL, pulse.WithCreds(s.Creds), pulse.WithSource("shop"))
	})
	if err != nil {
		log.Print(err)
		return
	}
	defer sw.Close()
	// Apply before the relay runs, and again whenever the settings change.
	if err := sw.Apply(ctx, current); err != nil {
		log.Print(err)
		return
	}

	// In the transaction of the business change.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		log.Print(err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := outbox.Enqueue(ctx, tx, outbox.Message{
		Subject: "evt.shop.order.created",
		Type:    "shop.order.created.v1",
		Payload: []byte(`{"order":42}`),
	}); err != nil {
		log.Print(err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Print(err)
		return
	}

	relay, err := outbox.NewRelay(db, sw)
	if err != nil {
		log.Print(err)
		return
	}
	if err := relay.Run(ctx); err != nil {
		log.Print(err)
	}
}
