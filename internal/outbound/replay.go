package outbound

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/oklog/ulid/v2"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// Replay limits (ADR-0053).
const (
	// ReplayDefaultMax and ReplayMaxEvents are the default and the highest event cap of one job.
	ReplayDefaultMax = 1_000
	ReplayMaxEvents  = 10_000
	// ReplayDefaultRate and ReplayMaxRate are events per second.
	ReplayDefaultRate = 10
	ReplayMaxRate     = 50
	// ReplayAttempts is the delivery attempts per event, waiting the hook's first backoff delays between them.
	ReplayAttempts = 3
	// ReplayMaxFailures ends a job after this many events in a row that no attempt delivered.
	ReplayMaxFailures = 10
	// ReplayMaxConcurrent is the number of jobs running at once; one per hook.
	ReplayMaxConcurrent = 2
	replayPage          = 100
	replayFlushEvery    = 500 * time.Millisecond
)

// The caps are variables only so tests can lower them.
var (
	// ReplayMaxScanned bounds the stored messages one job reads while looking for matches.
	ReplayMaxScanned int64 = 1_000_000
	// ReplayMaxDuration bounds how long one job runs; it is checked before every event.
	ReplayMaxDuration = time.Hour
)

// Replay job states.
const (
	ReplayRunning   = "running"
	ReplayCompleted = "completed"
	ReplayCanceled  = "canceled"
	ReplayFailed    = "failed"
)

// ReplayFilter selects the stored events a job re-sends. Events always go out oldest first, and only from EVENTS.
type ReplayFilter struct {
	Subjects  []string          `json:"subjects,omitempty" doc:"Subject filters (wildcards allowed); empty means the hook's own filter"`
	Type      string            `json:"type,omitempty" doc:"Exact ce-type, or (untyped)"`
	Headers   map[string]string `json:"headers,omitempty"`
	Contains  string            `json:"contains,omitempty" maxLength:"256"`
	JSONPath  string            `json:"json_path,omitempty" maxLength:"256"`
	JSONValue string            `json:"json_value,omitempty" maxLength:"256"`
	StartTime *time.Time        `json:"start_time,omitempty" doc:"Stream time, inclusive"`
	EndTime   *time.Time        `json:"end_time,omitempty" doc:"Stream time, inclusive"`
	StartSeq  uint64            `json:"start_seq,omitempty" doc:"First sequence to read (not with start_time)"`
	ToSeq     uint64            `json:"to_seq,omitempty" doc:"Last sequence to read, inclusive"`
}

// ReplayInput starts a job.
type ReplayInput struct {
	Filter    ReplayFilter `json:"filter,omitempty"`
	MaxEvents int          `json:"max_events,omitempty" minimum:"0" maximum:"10000" doc:"Cap on events sent; default 1000, at most 10000"`
	Rate      int          `json:"rate,omitempty" minimum:"0" maximum:"50" doc:"Events per second; default 10, at most 50"`
}

// ReplayJob is a replay job and its progress.
type ReplayJob struct {
	ID         string       `json:"id"`
	HookID     string       `json:"hook_id"`
	State      string       `json:"state" enum:"running,completed,canceled,failed"`
	Filter     ReplayFilter `json:"filter"`
	MaxEvents  int          `json:"max_events"`
	Rate       int          `json:"rate"`
	Scanned    int64        `json:"scanned" doc:"Stored messages read"`
	Sent       int64        `json:"sent" doc:"Events the hook accepted (2xx)"`
	Failed     int64        `json:"failed" doc:"Events no attempt delivered"`
	Skipped    int64        `json:"skipped" doc:"Matches the hook does not take: outside its own filter, undecodable, or a state change that failed verification"`
	Reason     string       `json:"reason,omitempty" doc:"Why the job ended before reading everything: max_events, scanned, time, canceled, hook_paused"`
	Error      string       `json:"error,omitempty"`
	CreatedBy  string       `json:"created_by"`
	CreatedAt  time.Time    `json:"created_at"`
	UpdatedAt  time.Time    `json:"updated_at"`
	FinishedAt *time.Time   `json:"finished_at,omitempty"`
}

type replayRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	hookID string
	reason string // set before cancel() when the cancellation has a cause other than the operator's
}

func (f ReplayFilter) request(hookFilter string) query.Request {
	r := query.Request{Stream: stream, Subjects: f.Subjects, Dir: query.Forward, StartSeq: f.StartSeq, EndSeq: f.ToSeq, Limit: replayPage,
		Type: f.Type, Headers: f.Headers, Contains: f.Contains, JSONPath: f.JSONPath, JSONValue: f.JSONValue}
	if len(r.Subjects) == 0 && hookFilter != "" {
		r.Subjects = []string{hookFilter}
	}
	if f.StartTime != nil {
		r.StartTime = *f.StartTime
	}
	if f.EndTime != nil {
		r.EndTime = *f.EndTime
	}
	return r
}

// audited is the filter as the audit log keeps it: which filters were set, never the payload text they match.
func (f ReplayFilter) audited() map[string]any {
	m := map[string]any{}
	if len(f.Subjects) > 0 {
		m["subjects"] = f.Subjects
	}
	if f.Type != "" {
		m["type"] = f.Type
	}
	if f.StartTime != nil {
		m["start_time"] = f.StartTime.UTC().Format(time.RFC3339)
	}
	if f.EndTime != nil {
		m["end_time"] = f.EndTime.UTC().Format(time.RFC3339)
	}
	if f.StartSeq != 0 {
		m["start_seq"] = f.StartSeq
	}
	if f.ToSeq != 0 {
		m["to_seq"] = f.ToSeq
	}
	m["headers"], m["payload_filter"] = len(f.Headers), f.Contains != "" || f.JSONPath != ""
	return m
}

// StartReplay validates the request and starts a job that re-sends matching stored events to the hook, oldest first.
// It returns at once; progress is read with ReplayJob and the job is stopped with CancelReplay.
func (s *Service) StartReplay(ctx context.Context, hookID string, in ReplayInput, actor audit.Actor) (*ReplayJob, error) { //nolint:contextcheck // the job runs on the service context, not the request's
	if in.MaxEvents == 0 {
		in.MaxEvents = ReplayDefaultMax
	}
	if in.Rate == 0 {
		in.Rate = ReplayDefaultRate
	}
	if in.MaxEvents < 0 || in.MaxEvents > ReplayMaxEvents {
		return nil, fmt.Errorf("%w: max_events must be 1..%d", ErrInvalid, ReplayMaxEvents)
	}
	if in.Rate < 0 || in.Rate > ReplayMaxRate {
		return nil, fmt.Errorf("%w: rate must be 1..%d events per second", ErrInvalid, ReplayMaxRate)
	}
	r, err := s.load(ctx, hookID)
	if err != nil {
		return nil, err
	}
	if r.Paused {
		return nil, fmt.Errorf("%w: the hook is paused; resume it before replaying", ErrConflict)
	}
	req := in.Filter.request(r.Filter)
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if len(in.Filter.Subjects) > 0 {
		for _, sub := range in.Filter.Subjects {
			if err := envelope.ValidateFilter(sub); err != nil {
				return nil, fmt.Errorf("%w: subject filter: %w", ErrInvalid, err)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil {
		return nil, errors.New("outbound service is not running")
	}
	if len(s.replays) >= ReplayMaxConcurrent {
		return nil, fmt.Errorf("%w: %d replays are already running", ErrConflict, len(s.replays))
	}
	for _, o := range s.replays {
		if o.hookID == hookID {
			return nil, fmt.Errorf("%w: a replay is already running for this hook", ErrConflict)
		}
	}
	now := s.now()
	job := &ReplayJob{ID: strings.ToLower(ulid.MustNew(ulid.Now(), rand.Reader).String()), HookID: hookID, State: ReplayRunning, Filter: in.Filter,
		MaxEvents: in.MaxEvents, Rate: in.Rate, CreatedBy: actor.Name, CreatedAt: now, UpdatedAt: now}
	fb, _ := json.Marshal(in.Filter)
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO replay_jobs(id, hook_id, state, filter, max_events, rate, created_by, created_at, updated_at)
			VALUES (?, ?, 'running', ?, ?, ?, ?, ?, ?)`, job.ID, hookID, string(fb), job.MaxEvents, job.Rate, actor.Name, store.Ms(now), store.Ms(now)); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, actor, "hook_out.replay", hookID, audit.OK, map[string]any{"job": job.ID, "max_events": job.MaxEvents,
			"rate": job.Rate, "filter": in.Filter.audited()})
	}); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithCancel(s.ctx)
	run := &replayRun{cancel: cancel, done: make(chan struct{}), hookID: hookID}
	s.replays[job.ID] = run
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(run.done)
		s.runReplay(rctx, run, *job, req, r.Filter)
		cancel()
	}()
	return job, nil
}

// stopReplays cancels and waits for the running jobs of a hook (it is being deleted).
func (s *Service) stopReplays(hookID string) {
	s.mu.Lock()
	var runs []*replayRun
	for _, r := range s.replays {
		if r.hookID == hookID {
			r.reason = "hook_deleted"
			r.cancel()
			runs = append(runs, r)
		}
	}
	s.mu.Unlock()
	for _, r := range runs {
		<-r.done
	}
}

// CancelReplay stops a running job; the events already sent stay sent.
func (s *Service) CancelReplay(ctx context.Context, jobID string, actor audit.Actor) (*ReplayJob, error) {
	s.mu.Lock()
	run, ok := s.replays[jobID]
	s.mu.Unlock()
	if !ok {
		if _, err := s.ReplayJob(ctx, jobID); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: the replay is not running", ErrConflict)
	}
	run.cancel()
	select {
	case <-run.done:
	case <-time.After(15 * time.Second):
	case <-ctx.Done():
	}
	_ = audit.Write(ctx, s.db, actor, "hook_out.replay.cancel", run.hookID, audit.OK, map[string]any{"job": jobID})
	return s.ReplayJob(ctx, jobID)
}

const replayCols = `id, hook_id, state, filter, max_events, rate, scanned, sent, failed, skipped, reason, error, created_by, created_at, updated_at, finished_at`

type scanner interface{ Scan(...any) error }

func scanJob(r scanner) (*ReplayJob, error) {
	var j ReplayJob
	var filter string
	var c, u int64
	var fin sql.NullInt64
	if err := r.Scan(&j.ID, &j.HookID, &j.State, &filter, &j.MaxEvents, &j.Rate, &j.Scanned, &j.Sent, &j.Failed, &j.Skipped, &j.Reason, &j.Error,
		&j.CreatedBy, &c, &u, &fin); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(filter), &j.Filter)
	j.CreatedAt, j.UpdatedAt = store.FromMs(c), store.FromMs(u)
	if fin.Valid {
		t := store.FromMs(fin.Int64)
		j.FinishedAt = &t
	}
	return &j, nil
}

// ReplayJob returns one job.
func (s *Service) ReplayJob(ctx context.Context, id string) (*ReplayJob, error) {
	j, err := scanJob(s.db.R().QueryRowContext(ctx, "SELECT "+replayCols+" FROM replay_jobs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

// ReplayJobs lists a hook's jobs, newest first.
func (s *Service) ReplayJobs(ctx context.Context, hookID string, limit int) ([]*ReplayJob, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.R().QueryContext(ctx, "SELECT "+replayCols+" FROM replay_jobs WHERE hook_id = ? ORDER BY created_at DESC, id DESC LIMIT ?", hookID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ReplayJob{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// failInterruptedReplays marks jobs a restart left running as failed.
func (s *Service) failInterruptedReplays(ctx context.Context) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		now := store.Ms(s.now())
		_, err := tx.ExecContext(ctx, `UPDATE replay_jobs SET state = 'failed', error = 'interrupted by a restart', updated_at = ?, finished_at = ?
			WHERE state = 'running'`, now, now)
		return err
	})
}

func (s *Service) saveReplay(ctx context.Context, j *ReplayJob) {
	now := s.now()
	j.UpdatedAt = now
	var fin any
	if j.FinishedAt != nil {
		fin = store.Ms(*j.FinishedAt)
	}
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE replay_jobs SET state = ?, scanned = ?, sent = ?, failed = ?, skipped = ?, reason = ?, error = ?,
			updated_at = ?, finished_at = ? WHERE id = ?`, j.State, j.Scanned, j.Sent, j.Failed, j.Skipped, j.Reason, j.Error, store.Ms(now), fin, j.ID)
		return err
	}); err != nil {
		s.log.Warn("save replay", "job", j.ID, "err", err)
	}
}

// sleepCtx waits d or until ctx ends; it reports whether the wait completed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Service) runReplay(ctx context.Context, run *replayRun, j ReplayJob, req query.Request, hookFilter string) {
	// The final state is written even when ctx ended (cancel, shutdown).
	final := context.WithoutCancel(ctx)
	started := time.Now()
	lastFlush := time.Now()
	finish := func(state, reason, errMsg string) {
		if s.ctx.Err() != nil && state == ReplayCanceled && reason == "" {
			state, errMsg = ReplayFailed, "interrupted by shutdown"
		}
		// Unregister first: once the job reads as finished, a new one for the same hook may start.
		s.mu.Lock()
		delete(s.replays, j.ID)
		s.mu.Unlock()
		now := s.now()
		j.State, j.Reason, j.Error, j.FinishedAt = state, reason, errMsg, &now
		s.saveReplay(final, &j)
		result := audit.OK
		if state == ReplayFailed {
			result = audit.Error
		}
		_ = audit.Write(final, s.db, audit.System, "hook_out.replay.end", j.HookID, result, map[string]any{"job": j.ID, "state": state, "reason": reason,
			"scanned": j.Scanned, "sent": j.Sent, "failed": j.Failed, "skipped": j.Skipped})
	}
	canceled := func() (string, string, string) {
		if run.reason != "" {
			return ReplayCanceled, run.reason, ""
		}
		return ReplayCanceled, "canceled", ""
	}
	interval := time.Second / time.Duration(j.Rate)
	next := time.Now()
	consecutive := 0
	for {
		res, err := s.replayQ.Run(ctx, req)
		if ctx.Err() != nil {
			s.mu.Lock()
			st, rs, er := canceled()
			s.mu.Unlock()
			finish(st, rs, er)
			return
		}
		if errors.Is(err, query.ErrBusy) {
			sleepCtx(ctx, time.Second) // another query holds the engine: try again
			continue
		}
		if err != nil {
			finish(ReplayFailed, "", cleanErr(err))
			return
		}
		j.Scanned += int64(res.Scanned)
		for _, m := range res.Messages {
			if ctx.Err() != nil {
				break
			}
			if time.Since(started) >= ReplayMaxDuration {
				finish(ReplayCompleted, "time", "")
				return
			}
			if m.Undecodable || !query.SubjectMatches(hookFilter, m.Subject) {
				j.Skipped++
				continue
			}
			h := nats.Header(m.Headers)
			if statesig.Covered(m.Subject) && statesig.Verify(m.Subject, h, m.Data, s.keys) != nil {
				j.Skipped++
				continue
			}
			if j.Sent+j.Failed >= int64(j.MaxEvents) {
				finish(ReplayCompleted, "max_events", "")
				return
			}
			if d := time.Until(next); d > 0 && !sleepCtx(ctx, d) {
				break
			}
			if time.Since(started) >= ReplayMaxDuration {
				finish(ReplayCompleted, "time", "")
				return
			}
			next = time.Now().Add(interval)
			// Reload per event so URL, header and secret changes apply, and a paused or deleted hook ends the job.
			r, err := s.load(ctx, j.HookID)
			if ctx.Err() != nil {
				break
			}
			if err != nil {
				finish(ReplayFailed, "", "the hook is gone")
				return
			}
			if r.Paused {
				finish(ReplayCanceled, "hook_paused", "")
				return
			}
			e := envelope.Decode(m.Subject, h, m.Data)
			e.Sequence, e.Stream = m.Seq, stream
			if s.replayOne(ctx, r, e, j.ID) {
				j.Sent++
				consecutive = 0
			} else if ctx.Err() == nil {
				j.Failed++
				consecutive++
				if consecutive >= ReplayMaxFailures {
					s.saveReplay(final, &j)
					finish(ReplayFailed, "", fmt.Sprintf("stopped after %d events in a row that could not be delivered", ReplayMaxFailures))
					return
				}
			}
			if time.Since(lastFlush) >= replayFlushEvery {
				s.saveReplay(final, &j)
				lastFlush = time.Now()
			}
		}
		if ctx.Err() != nil {
			s.mu.Lock()
			st, rs, er := canceled()
			s.mu.Unlock()
			finish(st, rs, er)
			return
		}
		switch {
		case res.Next == "":
			finish(ReplayCompleted, "", "")
			return
		case j.Scanned >= ReplayMaxScanned:
			finish(ReplayCompleted, "scanned", "")
			return
		case time.Since(started) >= ReplayMaxDuration:
			finish(ReplayCompleted, "time", "")
			return
		}
		req.Cursor = res.Next
		s.saveReplay(final, &j)
		lastFlush = time.Now()
	}
}

// replayOne delivers one event with up to ReplayAttempts attempts, logging each one. It reports whether the hook accepted it.
func (s *Service) replayOne(ctx context.Context, r *row, e envelope.Event, jobID string) bool {
	for a := 1; a <= ReplayAttempts; a++ {
		d := s.attempt(ctx, r, e, a, jobID)
		if ctx.Err() != nil && !ok(d) {
			return false
		}
		switch {
		case ok(d):
			d.Outcome = "delivered"
		case a == ReplayAttempts:
			d.Outcome = "dead"
		default:
			d.Outcome = "retry"
		}
		s.record(context.WithoutCancel(ctx), d) // an attempt that happened is logged, even when the job was canceled meanwhile
		if d.Outcome == "delivered" {
			return true
		}
		if d.Outcome == "retry" {
			wait := time.Second
			if len(s.backoff) > 0 {
				wait = s.backoff[min(a-1, len(s.backoff)-1)]
			}
			if !sleepCtx(ctx, wait) {
				return false
			}
		}
	}
	return false
}
