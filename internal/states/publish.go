package states

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// Change announcements (design §5.6).
const (
	// ChangeType is the ce-type of change notifications and change events.
	ChangeType = "pulse.state.changed.v1"
	// NotifyPrefix is the subject prefix of the core NATS change notifications (not stored).
	NotifyPrefix = "_sys.state."
	// ChangeSubjectPrefix is the subject prefix of the stored change events in EVENTS.
	ChangeSubjectPrefix = "evt.pulse.state.changed."
	changeSource        = "pulsed"
	publishTimeout      = 5 * time.Second
	publishRetry        = 2 * time.Second
)

// ChangeMsgID is the Nats-Msg-Id of a state's change event at a revision: a re-publish after a crash is de-duplicated
// by JetStream within its window, and recognised at start after it (republishPending).
func ChangeMsgID(stateID string, revision int64) string {
	return fmt.Sprintf("state-%s-%d", stateID, revision)
}

// changeMsg builds a change notification or event, signed by pulsed (statesig): the signature covers the subject, the
// Nats-Msg-Id and the body, all derived from the state and its revision, so a re-publish after a restart or crash
// carries the same, still valid signature (Ed25519 is deterministic).
func (e *Engine) changeMsg(subject, stateID string, doc ChangeDoc) *nats.Msg {
	data, _ := json.Marshal(doc)
	m := nats.NewMsg(subject)
	m.Header.Set(envelope.HeaderID, ChangeMsgID(stateID, doc.Revision))
	m.Header.Set(envelope.HeaderType, ChangeType)
	m.Header.Set(envelope.HeaderSource, changeSource)
	at := doc.ChangedAt
	if doc.Since.After(at) {
		at = doc.Since
	}
	if at.IsZero() {
		at = time.Now()
	}
	m.Header.Set(envelope.HeaderTime, at.UTC().Format(envelope.TimeFormat))
	m.Header.Set(envelope.HeaderContentType, envelope.ContentJSON)
	m.Data = data
	e.o.Signer.SignMsg(m)
	return m
}

// notify sends the core notification _sys.state.<name> (best effort, after the commit).
func (e *Engine) notify(id string, doc ChangeDoc) {
	if e.nc == nil {
		return
	}
	if err := e.nc.PublishMsg(e.changeMsg(NotifyPrefix+doc.Name, id, doc)); err != nil {
		e.log.Warn("states: change notification", "state", doc.Name, "err", err)
	}
}

type pubItem struct {
	doc   ChangeDoc
	check bool // at start: look for this revision in EVENTS before publishing (it may already be stored)
	retry time.Time
}

// publisher publishes change events into EVENTS outside the engine's loop and transaction (PL-DB-004): at most one
// per state per ChangeEventEvery (later changes are coalesced into the latest), each with Nats-Msg-Id
// state-<id>-<revision>, waiting for the ack. Confirmed revisions are handed back to the engine, which records them as
// published_rev in its next commit.
type publisher struct {
	e     *Engine
	mu    sync.Mutex
	want  map[string]*pubItem
	last  map[string]time.Time
	acks  map[string]int64
	wake  chan struct{}
	stopc chan time.Duration
	done  chan struct{}
	// cancel aborts the publish in flight: stop calls it when the drain deadline passes (or at once for a crash).
	cancel context.CancelFunc
}

func newPublisher(e *Engine) *publisher {
	return &publisher{e: e, want: map[string]*pubItem{}, last: map[string]time.Time{}, acks: map[string]int64{},
		wake: make(chan struct{}, 1)}
}

func (p *publisher) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// enqueue schedules a state's change event; a newer change replaces an unpublished older one (coalesced).
func (p *publisher) enqueue(id string, doc ChangeDoc) {
	p.mu.Lock()
	if old := p.want[id]; old != nil && old.doc.Revision < doc.Revision {
		metrics.StateChangeEventsCoalesced.Inc()
	}
	p.want[id] = &pubItem{doc: doc}
	p.mu.Unlock()
	p.signal()
}

// republishPending queues, at start, the current value of every state whose last change was not recorded as
// published (§5.6): its event may have been lost in a crash, or published without the record.
func (p *publisher) republishPending() {
	e := p.e
	for _, id := range e.sortedIDs() {
		d, v := e.defs[id], e.vals[id]
		if d.st.ChangeEvents && v.publishedRev < v.revision {
			p.mu.Lock()
			p.want[id] = &pubItem{doc: e.doc(d, v), check: true}
			p.mu.Unlock()
		}
	}
	p.signal()
}

func (p *publisher) takeAcks() map[string]int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.acks) == 0 {
		return nil
	}
	a := p.acks
	p.acks = map[string]int64{}
	return a
}

func (p *publisher) returnAcks(a map[string]int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, rev := range a {
		p.acks[id] = max(p.acks[id], rev)
	}
}

func (p *publisher) hasAcks() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.acks) > 0
}

func (p *publisher) run(ctx context.Context) {
	p.stopc, p.done = make(chan time.Duration, 1), make(chan struct{})
	pctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p.cancel = cancel
	go p.loop(pctx) //nolint:gosec,contextcheck // stopped by stop(), after the engine's final commit
}

// stop ends the publisher, publishing what is due for at most grace first (0: at once, as a crash). The grace is a hard
// deadline, also for the publish in flight (with NATS down it would otherwise wait for its own timeout, once per
// queued event): what is not published is republished at the next start (published_rev < revision).
func (p *publisher) stop(grace time.Duration) {
	if p.done == nil {
		return
	}
	select {
	case p.stopc <- grace:
	default:
	}
	if grace <= 0 {
		p.cancel()
	} else {
		t := time.AfterFunc(grace, p.cancel)
		defer t.Stop()
	}
	<-p.done
	p.cancel()
}

func (p *publisher) loop(ctx context.Context) {
	defer close(p.done)
	draining := false
	for {
		wait := p.publishDue(ctx, draining)
		if ctx.Err() != nil || draining && wait < 0 {
			return
		}
		if wait < 0 {
			wait = time.Minute
		}
		t := time.NewTimer(wait)
		select {
		case <-p.wake:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return
		case g := <-p.stopc:
			if g <= 0 {
				t.Stop()
				return
			}
			draining = true
		}
		t.Stop()
	}
}

// publishDue publishes every item whose rate limit and retry time have passed (all of them when draining) and returns
// how long until the next one is due (-1: nothing queued).
func (p *publisher) publishDue(ctx context.Context, draining bool) time.Duration {
	now := time.Now()
	every := p.e.o.ChangeEventEvery
	p.mu.Lock()
	var due []string
	next := time.Duration(-1)
	for id, it := range p.want {
		at := it.retry
		if l, ok := p.last[id]; ok && !draining {
			at = maxTime(at, l.Add(every))
		}
		if !at.After(now) {
			due = append(due, id)
		} else if d := at.Sub(now); next < 0 || d < next {
			next = d
		}
	}
	p.mu.Unlock()
	slices.Sort(due)
	for _, id := range due {
		if ctx.Err() != nil {
			return 0 // stopping: the rest is republished at the next start
		}
		p.mu.Lock()
		it := p.want[id]
		p.mu.Unlock()
		if it == nil {
			continue
		}
		err := p.publish(ctx, id, it)
		if err != nil && ctx.Err() != nil {
			return 0 // aborted by stop, not a failure of the event
		}
		p.mu.Lock()
		if err != nil {
			metrics.StateChangeEvents.WithLabelValues("error").Inc()
			p.e.log.Warn("states: publish change event", "state", it.doc.Name, "revision", it.doc.Revision, "err", err)
			if cur := p.want[id]; cur == it {
				it.retry = time.Now().Add(publishRetry)
			}
			if next < 0 || publishRetry < next {
				next = publishRetry
			}
		} else {
			p.acks[id] = max(p.acks[id], it.doc.Revision)
			p.last[id] = time.Now()
			if p.want[id] == it {
				delete(p.want, id)
			} else if next < 0 || every < next {
				next = every
			}
		}
		p.mu.Unlock()
	}
	p.mu.Lock()
	if len(p.want) > 0 && next < 0 {
		next = every
	}
	p.mu.Unlock()
	return next
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// verifyStored reports whether a stored change event carries a valid signature for the subject it is stored under.
// The subject is the one the server recorded, not a publisher-supplied header, and the read headers are dropped
// before the check.
func verifyStored(m *jetstream.RawStreamMsg, keys []statesig.Key) bool {
	subject := query.StoredSubject(m.Subject, m.Header)
	query.StripReadHeaders(m.Header)
	return statesig.Verify(subject, m.Header, m.Data, keys) == nil
}

func (p *publisher) publish(ctx context.Context, id string, it *pubItem) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	subject := ChangeSubjectPrefix + it.doc.Name
	msgID := ChangeMsgID(id, it.doc.Revision)
	if it.check {
		// After a crash between publish and the published_rev record: the event may be stored already. Then only the
		// record is missing, and publishing again would store a duplicate once the de-duplication window has passed.
		s, err := p.e.js.Stream(ctx, streams.Events)
		if err != nil {
			return err
		}
		m, err := s.GetLastMsgForSubject(ctx, subject)
		switch {
		case err == nil && m.Header.Get(envelope.HeaderID) == msgID && verifyStored(m, p.e.o.Keys):
			metrics.StateChangeEvents.WithLabelValues("duplicate").Inc()
			return nil
		case err != nil && !errors.Is(err, jetstream.ErrMsgNotFound):
			return err
		}
	}
	ack, err := p.e.js.PublishMsg(ctx, p.e.changeMsg(subject, id, it.doc))
	if err != nil {
		return err
	}
	if ack.Duplicate {
		metrics.StateChangeEvents.WithLabelValues("duplicate").Inc()
	} else {
		metrics.StateChangeEvents.WithLabelValues("published").Inc()
	}
	return nil
}
