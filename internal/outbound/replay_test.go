package outbound

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

func (f *fx) waitJob(t *testing.T, id string, states ...string) *ReplayJob {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		j, err := f.svc.ReplayJob(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range states {
			if j.State == s {
				return j
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %s: %+v", id, j.State, j)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReplayResendsOldestFirstWithMarkers(t *testing.T) {
	f := setup(t, []string{"127.0.0.0/8"})
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		f.pub(t, "evt.rp.a.b", strconv.Itoa(i))
	}
	f.pub(t, "evt.zz.a.b", "off") // outside the hook's filter
	sk, srv := newSink(func(int) int { return http.StatusOK })
	defer srv.Close()
	h, secret, err := f.svc.Create(ctx, Input{Name: "rp", Filter: "evt.rp.>", URL: srv.URL}, audit.System)
	if err != nil {
		t.Fatal(err)
	}

	// The cap holds: three of five matches, the oldest three, in order.
	job, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{MaxEvents: 3, Rate: 50}, audit.Actor{Name: "tester"})
	if err != nil {
		t.Fatal(err)
	}
	j := f.waitJob(t, job.ID, ReplayCompleted, ReplayFailed)
	if j.State != ReplayCompleted || j.Sent != 3 || j.Reason != "max_events" || j.Failed != 0 || j.CreatedBy != "tester" {
		t.Fatalf("job %+v", j)
	}
	reqs := sk.wait(t, 3)
	for i, r := range reqs {
		if r.body != strconv.Itoa(i+1) {
			t.Fatalf("request %d body %q", i, r.body)
		}
		if r.headers.Get("Pulse-Replay") != "true" || r.headers.Get("Pulse-Replay-Job") != job.ID {
			t.Fatalf("replay headers %v", r.headers)
		}
		sig := r.headers.Get("Pulse-Signature")
		ts := atoi(sig[2:12])
		if want := Sign([]byte(secret), []byte(r.body), time.Unix(ts, 0)); want != sig {
			t.Fatalf("signature %s want %s", sig, want)
		}
	}
	ds := f.waitDeliveries(t, h.ID, 3)
	for _, d := range ds {
		if d.Replay != job.ID || d.Outcome != "delivered" {
			t.Fatalf("delivery %+v", d)
		}
	}

	// A second job without the cap sends all five; a time range that matches nothing sends none.
	job2, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{Rate: 50}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if j := f.waitJob(t, job2.ID, ReplayCompleted, ReplayFailed); j.State != ReplayCompleted || j.Sent != 5 || j.Reason != "" {
		t.Fatalf("job2 %+v", j)
	}
	old := time.Now().Add(-48 * time.Hour)
	job3, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{Filter: ReplayFilter{EndTime: &old}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if j := f.waitJob(t, job3.ID, ReplayCompleted, ReplayFailed); j.Sent != 0 || j.State != ReplayCompleted {
		t.Fatalf("job3 %+v", j)
	}
	// A normal delivery is not marked.
	f.pub(t, "evt.rp.a.b", "live")
	live := sk.wait(t, 9)[8]
	if live.headers.Get("Pulse-Replay") != "" {
		t.Fatalf("live delivery carries replay headers: %v", live.headers)
	}
	if js, err := f.svc.ReplayJobs(ctx, h.ID, 10); err != nil || len(js) != 3 || js[0].ID != job3.ID {
		t.Fatalf("jobs %v %v", js, err)
	}
}

func TestReplayCancelAndConflicts(t *testing.T) {
	f := setup(t, []string{"127.0.0.0/8"})
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		f.pub(t, "evt.rc.a.b", strconv.Itoa(i))
	}
	sk, srv := newSink(func(int) int { return http.StatusOK })
	defer srv.Close()
	h, _, err := f.svc.Create(ctx, Input{Name: "rc", Filter: "evt.rc.>", URL: srv.URL}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{MaxEvents: 20_000}, audit.System); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cap above the maximum: %v", err)
	}
	if _, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{Filter: ReplayFilter{JSONPath: "a"}}, audit.System); !errors.Is(err, ErrInvalid) {
		t.Fatalf("json path without value: %v", err)
	}
	job, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{Rate: 1}, audit.System) // one event a second: still running when we cancel
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{}, audit.System); !errors.Is(err, ErrConflict) {
		t.Fatalf("second replay for the hook: %v", err)
	}
	sk.wait(t, 1)
	f.waitDeliveries(t, h.ID, 1)
	j, err := f.svc.CancelReplay(ctx, job.ID, audit.System)
	if err != nil || j.State != ReplayCanceled || j.Reason != "canceled" || j.Sent > 1 || j.FinishedAt == nil {
		t.Fatalf("cancel: %+v %v", j, err)
	}
	if _, err := f.svc.CancelReplay(ctx, job.ID, audit.System); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel of a finished job: %v", err)
	}
	if _, err := f.svc.CancelReplay(ctx, "nope", audit.System); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel of an unknown job: %v", err)
	}
	if _, err := f.svc.SetPaused(ctx, h.ID, true, audit.System); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{}, audit.System); !errors.Is(err, ErrConflict) {
		t.Fatalf("replay to a paused hook: %v", err)
	}
	// Deleting the hook removes its jobs.
	if err := f.svc.Delete(ctx, h.ID, audit.System); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ReplayJob(ctx, job.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job after delete: %v", err)
	}
}

func TestReplayStopsAfterConsecutiveFailures(t *testing.T) {
	f := setup(t, []string{"127.0.0.0/8"})
	ctx := context.Background()
	for i := 0; i < ReplayMaxFailures+2; i++ {
		f.pub(t, "evt.rf.a.b", strconv.Itoa(i))
	}
	_, srv := newSink(func(int) int { return http.StatusBadGateway })
	defer srv.Close()
	h, _, err := f.svc.Create(ctx, Input{Name: "rf", Filter: "evt.rf.>", URL: srv.URL}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	job, err := f.svc.StartReplay(ctx, h.ID, ReplayInput{Rate: 50}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	j := f.waitJob(t, job.ID, ReplayCompleted, ReplayFailed)
	if j.State != ReplayFailed || j.Failed != ReplayMaxFailures || j.Sent != 0 || j.Error == "" {
		t.Fatalf("job %+v", j)
	}
	ds, _ := f.svc.Deliveries(ctx, h.ID, 0, 100)
	dead := 0
	for _, d := range ds {
		if d.Replay != job.ID {
			t.Fatalf("unmarked delivery %+v", d)
		}
		if d.Outcome == "dead" {
			dead++
		}
	}
	if dead != ReplayMaxFailures {
		t.Fatalf("%d dead letters in the log", dead)
	}
}

func TestReplayLimitsConcurrencyTimeAndRestart(t *testing.T) {
	f := setup(t, []string{"127.0.0.0/8"})
	ctx := context.Background()
	_, srv := newSink(func(int) int { return http.StatusOK })
	defer srv.Close()
	var ids []string
	for i := range ReplayMaxConcurrent + 1 {
		f.pub(t, "evt.rl"+strconv.Itoa(i)+".a.b", "1")
		f.pub(t, "evt.rl"+strconv.Itoa(i)+".a.b", "2")
		h, _, err := f.svc.Create(ctx, Input{Name: "rl" + strconv.Itoa(i), Filter: "evt.rl" + strconv.Itoa(i) + ".>", URL: srv.URL}, audit.System)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, h.ID)
	}
	var jobs []string
	for _, id := range ids[:ReplayMaxConcurrent] {
		j, err := f.svc.StartReplay(ctx, id, ReplayInput{Rate: 1}, audit.System)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j.ID)
	}
	if _, err := f.svc.StartReplay(ctx, ids[ReplayMaxConcurrent], ReplayInput{Rate: 1}, audit.System); !errors.Is(err, ErrConflict) {
		t.Fatalf("a job beyond the global limit: %v", err)
	}
	for _, id := range jobs {
		if _, err := f.svc.CancelReplay(ctx, id, audit.System); err != nil {
			t.Fatal(err)
		}
	}
	// The cancel is audited against the hook, with the job in the details.
	es, err := audit.List(ctx, f.db, audit.Filter{Action: "hook_out.replay.cancel", Limit: 10})
	if err != nil || len(es) != ReplayMaxConcurrent {
		t.Fatalf("cancel audit: %v %v", err, es)
	}
	for _, e := range es {
		if e.Target != ids[0] && e.Target != ids[1] || e.Details["job"] == nil {
			t.Fatalf("cancel audit entry %+v", e)
		}
	}

	// The duration cap is checked per event: the second event is not sent after it.
	old := ReplayMaxDuration
	ReplayMaxDuration = 100 * time.Millisecond
	defer func() { ReplayMaxDuration = old }()
	job, err := f.svc.StartReplay(ctx, ids[0], ReplayInput{Rate: 1}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	j := f.waitJob(t, job.ID, ReplayCompleted, ReplayFailed)
	if j.State != ReplayCompleted || j.Reason != "time" || j.Sent != 1 {
		t.Fatalf("time cap: %+v", j)
	}

	// A restart marks the jobs it interrupted as failed.
	now := store.Ms(time.Now())
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO replay_jobs(id, hook_id, state, filter, max_events, rate, created_by, created_at, updated_at)
			VALUES ('interrupted1', ?, 'running', '{}', 10, 1, 'tester', ?, ?)`, ids[0], now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.failInterruptedReplays(ctx); err != nil {
		t.Fatal(err)
	}
	j, err = f.svc.ReplayJob(ctx, "interrupted1")
	if err != nil || j.State != ReplayFailed || j.Error != "interrupted by a restart" || j.FinishedAt == nil {
		t.Fatalf("interrupted job: %+v %v", j, err)
	}
}
