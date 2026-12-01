package sysapi_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
)

// A restarted nats-server has a new ID: per-server requests must follow it after the connection reconnects.
func TestServerIDRefreshedAfterRestart(t *testing.T) {
	env := natstest.Start(t)
	nc := env.SysConn()
	c := sysapi.New(nc)
	ctx := context.Background()

	v, err := c.Varz(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldID := v.ID

	env.Restart()

	deadline := time.Now().Add(30 * time.Second)
	for {
		v, err = c.Varz(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("varz after restart: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if v.ID == oldID {
		t.Fatalf("server ID unchanged after restart: %s", v.ID)
	}
}
