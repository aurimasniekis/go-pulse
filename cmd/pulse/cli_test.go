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

// runTimed runs the CLI and returns its output, run time and error, without failing the test.
func runTimed(args ...string) (string, time.Duration, error) {
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	err := cmd.ExecuteContext(ctx)
	return out.String(), time.Since(start), err
}

// --until ends on the subscription's pending count, which is in consumer sequences: windows with nothing to print,
// start positions past the end, filters that match nothing and events dropped by verification all end at once (exit
// 0), and a check that never succeeds fails at the backstop.
func TestCLISubUntilDrain(t *testing.T) {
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
		{Action: natsauth.ActSubscribe, Subject: "evt.other.>"}, {Action: natsauth.ActSubscribe, Subject: natsauth.ReservedStateEvents},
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

	for range 3 {
		run(t, "pub", "evt.test.thing.created", "{}")
	}
	var last jsonEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(run(t, "sub", "evt.test.>", "--seq", "3", "-n", "1", "--json"))), &last); err != nil {
		t.Fatal(err)
	}

	// Far below the 2-minute backstop: each of these used to wait for it.
	const quick = 10 * time.Second
	for _, c := range []struct {
		name  string
		args  []string
		lines int
	}{
		{"empty window, no later match", []string{"sub", "evt.test.>", "--since", last.StreamTime.Add(time.Nanosecond).Format(time.RFC3339Nano), "--until", "0s"}, 0},
		{"--seq past the end", []string{"sub", "evt.test.>", "--seq", "1000", "--until", "0s"}, 0},
		{"--seq 5 on three events", []string{"sub", "evt.test.>", "--seq", "5", "--until", "0s"}, 0},
		{"filter matching nothing, other subjects stored", []string{"sub", "evt.other.>", "--seq", "1", "--until", "0s"}, 0},
		{"whole window", []string{"sub", "evt.test.>", "--seq", "2", "--until", "0s"}, 2},
	} {
		out, took, err := runTimed(c.args...)
		if err != nil || took > quick || strings.Count(out, "\n") != c.lines {
			t.Errorf("%s: err %v after %s, output %q", c.name, err, took, out)
		}
	}

	// State change events this client cannot verify (it has no state keys) are dropped by the SDK: they still count as
	// finished, so a window whose last events are dropped ends at once too.
	for range 2 {
		if _, err := app.JetStream().Publish(ctx, "evt.pulse.state.door", []byte(`{"value":"open"}`)); err != nil {
			t.Fatal(err)
		}
	}
	out, took, err := runTimed("sub", "evt.pulse.state.>", "--seq", "1", "--until", "0s")
	if err != nil || took > quick || !strings.Contains(out, "error:") || strings.Contains(out, "evt.pulse.state.door") {
		t.Errorf("dropped state events: err %v after %s, output %q", err, took, out)
	}

	// Events the handler queues while the drain check runs must still be printed. The bound is an hour ahead and the
	// clock is moved past it, so events published by the check are stored in the window: the check publishes five,
	// waits until the subscription has finished them all (queued in the loop), then reports nothing pending.
	poll, backstop, pending, now := untilPoll, untilBackstop, untilPending, untilNow
	t.Cleanup(func() { untilPoll, untilBackstop, untilPending, untilNow = poll, backstop, pending, now })
	untilPoll = 10 * time.Millisecond
	untilNow = func() time.Time { return time.Now().Add(2 * time.Hour) }
	published := false
	untilPending = func(ctx context.Context, s *pulse.Subscription) (uint64, error) {
		if !published {
			published = true
			for range 5 {
				if _, err := app.Publish(ctx, "evt.test.late.created", "test.v1", map[string]int{}); err != nil {
					return 0, err
				}
			}
		}
		for {
			n, err := s.Pending(ctx)
			if err != nil || n == 0 {
				return 0, err
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	bound := time.Now().Add(time.Hour).Format(time.RFC3339)
	out, _, err = runTimed("sub", "evt.test.>", "--seq", "1", "--until", bound)
	if err != nil || strings.Count(out, "\n") != 8 {
		t.Fatalf("events queued during the check: err %v, output %q", err, out)
	}

	// A drain check that never succeeds fails at the backstop, non-zero.
	untilPoll, untilBackstop, untilNow = 20*time.Millisecond, 500*time.Millisecond, time.Now
	untilPending = func(context.Context, *pulse.Subscription) (uint64, error) { return 1, nil }
	out, took, err = runTimed("sub", "evt.test.>", "--seq", "1000", "--until", "0s") // nothing arrives: only the check can end it
	if err == nil || !strings.Contains(err.Error(), "no progress") || took > quick || strings.Contains(out, "evt.test") {
		t.Errorf("backstop: err %v after %s, output %q", err, took, out)
	}
}
