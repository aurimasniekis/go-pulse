package rollup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// Deleting events by subject filter (ADR-0056).
//
// The stream's rollup worker is stopped for the whole deletion, after its final flush, so the checkpoint C is fixed:
// messages up to C are counted, later ones are not. The matching messages are read headers-only, oldest first, in
// batches. Each batch is journaled in SQLite (event_purge_batches) with idempotent purge requests (subject and an
// exclusive sequence bound) and the corrections of the messages it deletes that were counted (sequence <= C). Then
// the purge runs, and one transaction applies the corrections and deletes the journal row. A crash between the two
// leaves the row; the next start replays the purges (no-ops by then) and applies the corrections before the worker
// counts again, so each correction applies exactly once and the uncounted messages the batch deleted are never
// counted.

// Bounds of one batch: messages deleted and distinct rollup rows corrected, and how long the scan waits for a message
// it expects (variables for tests).
var (
	purgeBatchMsgs int64 = 5000
	purgeBatchRows       = 50_000
	purgeScanWait        = 5 * time.Second
)

const (
	// PreviewSubjects caps the subjects a preview lists.
	PreviewSubjects = 1000
)

// ErrPurgeBusy means another event deletion is running.
var ErrPurgeBusy = errors.New("an event deletion is already running")

// ErrPurgeIncomplete means the scan of the events to delete stopped early (the server stopped answering in time). The
// batches before it are complete and corrected; running the same request again finishes the rest.
var ErrPurgeIncomplete = errors.New("the deletion stopped early; run it again to finish")

// errCrashed stops a deletion at a test's crash point as if the process had died there.
var errCrashed = errors.New("rollup: simulated crash")

// PurgeSpec selects the events to delete: those matching Filter, and either stored before Before, or all but the newest
// Keep of each subject (at most one of the two; neither deletes every match).
type PurgeSpec struct {
	Filter string
	Before time.Time
	Keep   uint64
}

// PurgeSubject is one subject a deletion matches.
type PurgeSubject struct {
	Subject string  `json:"subject"`
	Stored  uint64  `json:"stored" doc:"Events of this subject in the stream now"`
	Deleted *uint64 `json:"deleted,omitempty" doc:"Events of this subject that would be deleted; absent with a time cutoff, where only the total is counted"`
}

// PurgePreview is what a deletion would do, from the stream's subject counts.
type PurgePreview struct {
	Events        uint64         `json:"events" doc:"Events that would be deleted"`
	Subjects      []PurgeSubject `json:"subjects" doc:"Matching subjects, most events first (at most 1,000)"`
	SubjectsTotal int            `json:"subjects_total" doc:"Subjects in the stream that match the filter"`
	Truncated     bool           `json:"truncated" doc:"More subjects match than are listed"`
}

// PurgeResult is what a deletion did.
type PurgeResult struct {
	Deleted         uint64 `json:"deleted" doc:"Events deleted"`
	SubjectsRemoved int    `json:"subjects_removed" doc:"Subjects removed from the subject index because none of their events are left"`
	Batches         int    `json:"batches"`
}

type purgePlan struct {
	filter string
	last   uint64            // the stream's last sequence when planned
	hi     uint64            // only sequences below hi are deleted
	counts map[string]uint64 // matching subjects and their stored events
	quota  map[string]uint64 // keep mode: oldest events to delete per subject; nil deletes every match below hi
	total  uint64            // matching events (any sequence)
	events uint64            // events that would be deleted
}

func (e *Engine) plan(ctx context.Context, s jetstream.Stream, spec PurgeSpec) (*purgePlan, error) {
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(spec.Filter))
	if err != nil {
		return nil, err
	}
	p := &purgePlan{filter: spec.Filter, last: info.State.LastSeq, hi: info.State.LastSeq + 1, counts: info.State.Subjects}
	if p.counts == nil {
		p.counts = map[string]uint64{}
	}
	for _, n := range p.counts {
		p.total += n
	}
	switch {
	case spec.Keep > 0:
		p.quota = map[string]uint64{}
		for subj, n := range p.counts {
			if n > spec.Keep {
				p.quota[subj] = n - spec.Keep
				p.events += n - spec.Keep
			}
		}
	case !spec.Before.IsZero():
		b, err := e.seqAt(ctx, s, spec.Before)
		if err != nil {
			return nil, err
		}
		p.hi = min(p.hi, b)
		if p.total > 0 {
			later, err := e.pendingFrom(ctx, s, spec.Filter, p.hi, info.State.LastSeq)
			if err != nil {
				return nil, err
			}
			p.events = p.total - min(later, p.total)
		}
	default:
		p.events = p.total
	}
	return p, nil
}

// probe creates a short-lived consumer to read its position, then deletes it.
func probe(ctx context.Context, s jetstream.Stream, cfg jetstream.ConsumerConfig) (*jetstream.ConsumerInfo, error) {
	cfg.AckPolicy = jetstream.AckNonePolicy
	cfg.MemoryStorage = true
	cfg.InactiveThreshold = 30 * time.Second
	c, err := s.CreateConsumer(ctx, cfg)
	if err != nil {
		return nil, err
	}
	info := c.CachedInfo()
	_ = s.DeleteConsumer(context.WithoutCancel(ctx), info.Name)
	return info, nil
}

// seqAt returns the first sequence stored at or after t (last sequence + 1 when none is).
func (e *Engine) seqAt(ctx context.Context, s jetstream.Stream, t time.Time) (uint64, error) {
	info, err := probe(ctx, s, jetstream.ConsumerConfig{DeliverPolicy: jetstream.DeliverByStartTimePolicy, OptStartTime: &t})
	if err != nil {
		return 0, err
	}
	// A new consumer reports the sequence before its start as delivered.
	return info.Delivered.Stream + 1, nil
}

// pendingFrom counts the events matching filter at or after sequence from.
func (e *Engine) pendingFrom(ctx context.Context, s jetstream.Stream, filter string, from, last uint64) (uint64, error) {
	if from > last {
		return 0, nil
	}
	info, err := probe(ctx, s, jetstream.ConsumerConfig{FilterSubject: filter, DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: from})
	if err != nil {
		return 0, err
	}
	return info.NumPending, nil
}

// Preview reports what Purge would delete, from the stream's per-subject counts (no message is read). With a time
// cutoff only the total is exact per filter; subjects then list their stored events.
func (e *Engine) Preview(ctx context.Context, stream string, spec PurgeSpec) (*PurgePreview, error) {
	s, err := e.js.Stream(ctx, stream)
	if err != nil {
		return nil, err
	}
	p, err := e.plan(ctx, s, spec)
	if err != nil {
		return nil, err
	}
	out := &PurgePreview{Events: p.events, SubjectsTotal: len(p.counts), Subjects: make([]PurgeSubject, 0, min(len(p.counts), PreviewSubjects))}
	timed := !spec.Before.IsZero() && spec.Keep == 0
	all := make([]PurgeSubject, 0, len(p.counts))
	for subj, n := range p.counts {
		ps := PurgeSubject{Subject: subj, Stored: n}
		if !timed {
			d := n
			if p.quota != nil {
				d = p.quota[subj]
			}
			ps.Deleted = &d
		}
		all = append(all, ps)
	}
	weight := func(ps PurgeSubject) uint64 {
		if ps.Deleted != nil {
			return *ps.Deleted
		}
		return ps.Stored
	}
	sort.Slice(all, func(i, j int) bool {
		wi, wj := weight(all[i]), weight(all[j])
		return wi > wj || (wi == wj && all[i].Subject < all[j].Subject)
	})
	if len(all) > PreviewSubjects {
		all, out.Truncated = all[:PreviewSubjects], true
	}
	out.Subjects = append(out.Subjects, all...)
	return out, nil
}

// Purge deletes the events spec selects from stream and corrects the rollups and the subject index (ADR-0056). Only one
// runs at a time (ErrPurgeBusy). On an error the batches before it are complete and consistent; the result counts them.
func (e *Engine) Purge(ctx context.Context, stream string, spec PurgeSpec) (PurgeResult, error) {
	var res PurgeResult
	if !e.purgeMu.TryLock() {
		return res, ErrPurgeBusy
	}
	defer e.purgeMu.Unlock()
	s, err := e.js.Stream(ctx, stream)
	if err != nil {
		return res, err
	}
	resume := e.pause(ctx, stream)
	crashed := false
	defer func() {
		if !crashed {
			resume()
		}
	}()
	err = e.purge(ctx, s, stream, spec, &res)
	crashed = errors.Is(err, errCrashed)
	return res, err
}

func (e *Engine) purge(ctx context.Context, s jetstream.Stream, stream string, spec PurgeSpec, res *PurgeResult) error {
	if err := e.recoverPurge(ctx, stream); err != nil {
		return err
	}
	cp, err := e.checkpoint(ctx, stream)
	if err != nil {
		return err
	}
	p, err := e.plan(ctx, s, spec)
	if err != nil {
		return err
	}
	if cp > p.last {
		// The checkpoint is ahead of the stream (it was recreated): the worker counts from the start again, so
		// nothing in the stream is counted yet.
		cp = 0
	}
	if p.total == 0 || p.events == 0 && p.quota != nil {
		return nil
	}
	left := uint64(0)
	for _, q := range p.quota {
		left += q
	}
	cons, err := e.js.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{p.filter}, HeadersOnly: true, InactiveThreshold: time.Minute})
	if err != nil {
		return err
	}
	it, err := cons.Messages()
	if err != nil {
		return err
	}
	defer it.Stop()
	b := newPurgeBatch()
	flush := func() error {
		if b.msgs == 0 {
			return nil
		}
		removed, err := e.commitPurge(ctx, stream, b.journal())
		if err != nil {
			return err
		}
		res.Deleted += uint64(b.msgs) //nolint:gosec // a count
		res.SubjectsRemoved += removed
		res.Batches++
		b = newPurgeBatch()
		return nil
	}
	// Messages the scan still expects: the planned total until a message is read, then the NumPending of the last one.
	// Starting from the plan makes a timeout before the first message incomplete too, not a silent empty success.
	pending := p.events
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, err := it.Next(jetstream.NextMaxWait(purgeScanWait))
		if errors.Is(err, nats.ErrTimeout) {
			// Either retention removed what was expected, or the scan ended early; the second leaves events behind.
			if err := flush(); err != nil {
				return err
			}
			if pending > 0 || p.quota != nil && left > 0 {
				return ErrPurgeIncomplete
			}
			return nil
		}
		if err != nil {
			return err
		}
		c, ok := measure(m)
		if !ok {
			continue
		}
		if c.seq >= p.hi {
			break
		}
		md, err := m.Metadata()
		if err != nil {
			return err
		}
		del, op := true, p.filter
		if p.quota != nil {
			op = c.subj
			if q := p.quota[c.subj]; q > 0 {
				p.quota[c.subj] = q - 1
				left--
			} else {
				del = false
			}
		}
		if del {
			b.add(c, op, cp)
		}
		if b.full() {
			if err := flush(); err != nil {
				return err
			}
		}
		pending = md.NumPending
		if md.NumPending == 0 || p.quota != nil && left == 0 {
			break
		}
	}
	return flush()
}

type resKey struct {
	res int
	rowKey
}

type purgeBatch struct {
	ops      map[string]uint64 // purge subject -> exclusive sequence bound
	rows     map[resKey]*counts
	subjects map[string]*counts
	msgs     int64
}

func newPurgeBatch() *purgeBatch {
	return &purgeBatch{ops: map[string]uint64{}, rows: map[resKey]*counts{}, subjects: map[string]*counts{}}
}

// add records a deleted message: the purge request that covers it and, when it was counted (sequence <= cp), its
// corrections.
func (b *purgeBatch) add(c counted, op string, cp uint64) {
	b.ops[op] = c.seq + 1
	b.msgs++
	if c.seq > cp {
		return
	}
	c.eachRow(func(res int, k rowKey) {
		rk := resKey{res, k}
		r := b.rows[rk]
		if r == nil {
			r = &counts{}
			b.rows[rk] = r
		}
		r.msgs++
		r.bytes += c.size
	})
	sc := b.subjects[c.subj]
	if sc == nil {
		sc = &counts{}
		b.subjects[c.subj] = sc
	}
	sc.msgs++
	sc.bytes += c.size
}

func (b *purgeBatch) full() bool { return b.msgs >= purgeBatchMsgs || len(b.rows) >= purgeBatchRows }

// purgeJournal is one batch as stored in event_purge_batches.
type purgeJournal struct {
	Ops      []purgeOp   `json:"ops"`
	Rows     []purgeRow  `json:"rows"`
	Subjects []purgeSubj `json:"subjects"`
	Msgs     int64       `json:"msgs"`
}

type purgeOp struct {
	Subject string `json:"subject"`
	Seq     uint64 `json:"seq"` // purge matching messages below this sequence
}

type purgeRow struct {
	Res    int    `json:"res"`
	Dim    string `json:"dim"`
	Key    string `json:"key"`
	Bucket int64  `json:"bucket"`
	Msgs   int64  `json:"msgs"`
	Bytes  int64  `json:"bytes"`
}

type purgeSubj struct {
	Subject string `json:"subject"`
	Msgs    int64  `json:"msgs"`
	Bytes   int64  `json:"bytes"`
}

func (b *purgeBatch) journal() *purgeJournal {
	j := &purgeJournal{Msgs: b.msgs, Ops: make([]purgeOp, 0, len(b.ops)), Rows: make([]purgeRow, 0, len(b.rows)),
		Subjects: make([]purgeSubj, 0, len(b.subjects))}
	for s, q := range b.ops {
		j.Ops = append(j.Ops, purgeOp{s, q})
	}
	sort.Slice(j.Ops, func(a, c int) bool { return j.Ops[a].Subject < j.Ops[c].Subject })
	for k, c := range b.rows {
		j.Rows = append(j.Rows, purgeRow{k.res, k.dim, k.key, k.bucket, c.msgs, c.bytes})
	}
	for s, c := range b.subjects {
		j.Subjects = append(j.Subjects, purgeSubj{s, c.msgs, c.bytes})
	}
	sort.Slice(j.Subjects, func(a, c int) bool { return j.Subjects[a].Subject < j.Subjects[c].Subject })
	return j
}

// commitPurge journals a batch, then purges and corrects.
func (e *Engine) commitPurge(ctx context.Context, stream string, j *purgeJournal) (int, error) {
	data, err := json.Marshal(j)
	if err != nil {
		return 0, err
	}
	if err := e.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO event_purge_batches(stream, batch, created_at) VALUES (?, ?, ?)",
			stream, string(data), store.Ms(store.Now()))
		return err
	}); err != nil {
		return 0, err
	}
	if e.crashAt("journaled") {
		return 0, errCrashed
	}
	return e.applyPurge(ctx, stream, j)
}

func (e *Engine) crashAt(point string) bool { return e.o.crash != nil && e.o.crash(point) }

// applyPurge runs a journaled batch: the purges (idempotent), a look at what is left of each corrected subject, then
// one transaction with the corrections and the journal row's deletion. It returns the subjects removed from the index.
func (e *Engine) applyPurge(ctx context.Context, stream string, j *purgeJournal) (int, error) {
	s, err := e.js.Stream(ctx, stream)
	if err != nil {
		return 0, err
	}
	for _, op := range j.Ops {
		if err := s.Purge(ctx, jetstream.WithPurgeSubject(op.Subject), jetstream.WithPurgeSequence(op.Seq)); err != nil {
			return 0, fmt.Errorf("purge %s below %d: %w", op.Subject, op.Seq, err)
		}
	}
	if e.crashAt("purged") {
		return 0, errCrashed
	}
	// The oldest event left of each corrected subject sets its first_seen; a subject with none left leaves the index.
	first := map[string]int64{}
	for _, sj := range j.Subjects {
		m, err := s.GetMsg(ctx, 1, jetstream.WithGetMsgSubject(sj.Subject))
		switch {
		case err == nil:
			first[sj.Subject] = m.Time.UTC().Unix()
		case errors.Is(err, jetstream.ErrMsgNotFound):
		default:
			return 0, err
		}
	}
	removed := 0
	err = e.db.Write(ctx, func(tx *sql.Tx) error {
		removed = 0
		for i, r := range All {
			upd, err := tx.PrepareContext(ctx, fmt.Sprintf(`UPDATE %s SET msgs = msgs - ?, bytes = bytes - ?
				WHERE stream = ? AND dim = ? AND key = ? AND bucket = ?`, r.Table))
			if err != nil {
				return err
			}
			defer upd.Close()
			del, err := tx.PrepareContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE stream = ? AND dim = ? AND key = ? AND bucket = ? AND msgs <= 0`, r.Table))
			if err != nil {
				return err
			}
			defer del.Close()
			for _, row := range j.Rows {
				if row.Res != i {
					continue
				}
				if _, err := upd.ExecContext(ctx, row.Msgs, row.Bytes, stream, row.Dim, row.Key, row.Bucket); err != nil {
					return err
				}
				if _, err := del.ExecContext(ctx, stream, row.Dim, row.Key, row.Bucket); err != nil {
					return err
				}
			}
		}
		for _, sj := range j.Subjects {
			ts, left := first[sj.Subject]
			if !left {
				res, err := tx.ExecContext(ctx, "DELETE FROM subjects WHERE stream = ? AND subject = ?", stream, sj.Subject)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				removed += int(n)
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE subjects SET msgs = MAX(msgs - ?, 0), bytes = MAX(bytes - ?, 0), first_seen = ?
				WHERE stream = ? AND subject = ?`, sj.Msgs, sj.Bytes, ts, stream, sj.Subject); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM event_purge_batches WHERE stream = ?", stream)
		return err
	})
	if err != nil {
		return 0, err
	}
	for _, row := range j.Rows {
		if row.Res == 0 && row.Dim == DimTotal {
			e.cache.sub(stream, row.Bucket, row.Msgs, row.Bytes)
		}
	}
	return removed, nil
}

// recoverPurge finishes a batch an interrupted deletion left in the journal.
func (e *Engine) recoverPurge(ctx context.Context, stream string) error {
	var data string
	err := e.db.R().QueryRowContext(ctx, "SELECT batch FROM event_purge_batches WHERE stream = ?", stream).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var j purgeJournal
	if err := json.Unmarshal([]byte(data), &j); err != nil {
		return fmt.Errorf("decode event deletion batch: %w", err)
	}
	removed, err := e.applyPurge(ctx, stream, &j)
	if err != nil {
		return err
	}
	e.log.Warn("finished an interrupted event deletion batch", "stream", stream, "deleted", j.Msgs, "subjects_removed", removed)
	_ = audit.Write(ctx, e.db, audit.System, "events.delete.recover", stream, audit.OK,
		map[string]any{"deleted": j.Msgs, "subjects_removed": removed})
	return nil
}

// pause stops the stream's worker (after its final flush) and keeps it stopped until the returned func runs.
func (e *Engine) pause(ctx context.Context, stream string) (resume func()) {
	e.mu.Lock()
	e.paused[stream] = true
	w := e.workers[stream]
	delete(e.workers, stream)
	e.mu.Unlock()
	if w != nil {
		w.stop()
	}
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.paused, stream)
		if w == nil || e.stopped {
			return
		}
		nw := &worker{e: e, stream: stream}
		if err := nw.start(context.WithoutCancel(ctx)); err != nil {
			// The minute's stream sync starts it again.
			e.log.Warn("restart rollup worker after an event deletion", "stream", stream, "err", err)
			return
		}
		e.workers[stream] = nw
	}
}
