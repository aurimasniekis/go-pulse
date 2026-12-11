package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/clients"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
	"github.com/aurimasniekis/go-pulse/pkg/pulse"
)

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Time{
		"2026-01-01T00:00:00Z": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		"24h":                  now.Add(-24 * time.Hour),
		"7d":                   now.Add(-7 * 24 * time.Hour),
		"2w":                   now.Add(-14 * 24 * time.Hour),
		"90m":                  now.Add(-90 * time.Minute),
	}
	for in, want := range cases {
		got, err := parseSince(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	if got, err := parseSince("2026-01-01", now); err != nil || got.Year() != 2026 || got.Month() != 1 {
		t.Errorf("date: %v %v", got, err)
	}
	// A date-only value is local midnight.
	if got, _ := parseSince("2026-01-02", now); !got.Equal(time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)) {
		t.Errorf("date-only is not local midnight: %v", got)
	}
	for _, bad := range []string{"", "yesterday", "-5h", "5x"} {
		if _, err := parseSince(bad, now); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSubUntilFlags(t *testing.T) {
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"sub", "evt.x.>", "--until", "soon"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--until") {
		t.Fatalf("bad until: %v", err)
	}
	cmd = newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"sub", "evt.x.>", "--since", "1h", "--until", "2h"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "after --until") {
		t.Fatalf("since after until: %v", err)
	}
}

func TestUntilDrained(t *testing.T) {
	cases := []struct {
		name                          string
		pending, delivered, processed uint64
		want                          bool
	}{
		{"caught up", 0, 7, 7, true},
		{"nothing delivered", 0, 0, 0, true},
		{"events still pending", 3, 7, 7, false},
		{"delivered but not yet handled (stalled state-key fetch)", 0, 8, 7, false},
	}
	for _, c := range cases {
		if got := untilDrained(c.pending, c.delivered, c.processed); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestSubUntilRejects(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"sub", "evt.x.>", "--until", "1h", "--durable", "d"}, "--durable"},
		{[]string{"sub", "evt.x.>", "--new", "--until", "1h"}, "--new"},
		{[]string{"sub", "evt.x.>", "--since", "soon"}, "--since"},
	} {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(c.args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v", c.args, err)
		}
	}
}

func run(t *testing.T, args ...string) string {
	t.Helper()
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("pulse %s: %v\n%s", strings.Join(args, " "), err, out.String())
	}
	return out.String()
}

// The manual flow from the plan: create a client, add a context, pub, replay with sub --since.
func TestCLIPubSubFlow(t *testing.T) {
	env := natstest.Start(t)
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: env.Layout.DatabaseFile()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := clients.New(db, env.Keys, sysapi.New(env.SysConn()), nil)
	if _, err := svc.Sync(ctx, false); err != nil {
		t.Fatal(err)
	}
	app, _ := pulse.New(env.AppConn(), "test")
	if _, err := streams.EnsureEvents(ctx, app.JetStream(), 256<<20, false, nil); err != nil {
		t.Fatal(err)
	}
	_, creds, err := svc.Create(ctx, clients.CreateInput{Name: "cli", Grants: []natsauth.Grant{
		{Action: natsauth.ActPublish, Subject: "evt.test.>"}, {Action: natsauth.ActSubscribe, Subject: "evt.test.>"},
	}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	credsPath, caPath := filepath.Join(dir, "cli.creds"), filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(credsPath, creds, 0o600)
	_ = os.WriteFile(caPath, []byte(env.Keys.CACert), 0o600)
	t.Setenv("PULSE_CONFIG", filepath.Join(dir, "config.json"))

	run(t, "context", "add", "local", "--url", env.ClientURL, "--creds", credsPath, "--ca", caPath)
	if out := run(t, "context", "ls"); !strings.Contains(out, "* ") || !strings.Contains(out, "local") {
		t.Fatalf("context ls: %s", out)
	}
	out := run(t, "pub", "evt.test.thing.created", `{"n":1}`, "-t", "test.thing.created.v1")
	if !strings.Contains(out, "seq=1") {
		t.Fatalf("pub: %s", out)
	}
	out = run(t, "sub", "evt.test.>", "--since", "1h", "-n", "1", "--json")
	var e jsonEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &e); err != nil {
		t.Fatalf("sub output %q: %v", out, err)
	}
	if e.Seq != 1 || e.Type != "test.thing.created.v1" || string(e.Data) != `{"n":1}` || e.Source != "pulse-cli" {
		t.Fatalf("%+v", e)
	}
	if out := run(t, "sub", "evt.test.>", "--seq", "1", "-n", "1"); !strings.HasPrefix(out, "1 ") {
		t.Fatalf("plain sub: %q", out)
	}

	// --until: a window in the past ends by itself (exit 0) without -n; a window that ends before the event is empty.
	out = run(t, "sub", "evt.test.>", "--since", "3h", "--until", "2h")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("until in the past: %q", out)
	}
	if out := run(t, "sub", "evt.test.>", "--since", "1h", "--until", time.Now().Add(time.Hour).Format(time.RFC3339Nano), "-n", "1"); !strings.HasPrefix(out, "1 ") {
		t.Fatalf("until in the future: %q", out)
	}
	run(t, "pub", "evt.test.thing.later", "{}")
	out = run(t, "sub", "evt.test.>", "--seq", "1", "--until", "0s")
	if strings.Count(out, "\n") != 2 {
		t.Fatalf("until now should print both events: %q", out)
	}

	// An event stored exactly at the bound is printed (inclusive); the first later one is not.
	var first jsonEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(run(t, "sub", "evt.test.>", "--seq", "1", "-n", "1", "--json"))), &first); err != nil {
		t.Fatal(err)
	}
	out = run(t, "sub", "evt.test.>", "--seq", "1", "--until", first.StreamTime.Format(time.RFC3339Nano))
	if strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "1 ") {
		t.Fatalf("until exactly at event 1: %q", out)
	}
}
