package pulse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// Handler processes one event. For durable subscriptions a nil error acks the event and an error naks it for redelivery.
type Handler func(ctx context.Context, e Event) error

// Handle adapts a typed handler: the payload is decoded as JSON into T. Decode failures are passed to fn's error path
// as a terminal error (the event is acked as poison and reported to OnError) rather than redelivered forever.
func Handle[T any](fn func(ctx context.Context, e Event, v T) error) Handler {
	return func(ctx context.Context, e Event) error {
		var v T
		if err := json.Unmarshal(e.Data, &v); err != nil {
			return Terminal(fmt.Errorf("decode %s into %T: %w", e.Subject, v, err))
		}
		return fn(ctx, e, v)
	}
}

type terminalError struct{ err error }

func (t terminalError) Error() string { return t.err.Error() }
func (t terminalError) Unwrap() error { return t.err }

// Terminal marks a handler error as permanent: durable subscriptions term the message instead of redelivering it.
func Terminal(err error) error { return terminalError{err} }

type subOptions struct {
	deliver    jetstream.DeliverPolicy
	since      time.Time
	seq        uint64
	durable    string
	ackWait    time.Duration
	maxDeliver int
	onError    func(Event, error)
	stream     string
	state      stateVerify
}

// SubOption configures Subscribe.
type SubOption func(*subOptions)

// Since replays from a point in time (DeliverByStartTime, PL-BUS-007).
func Since(t time.Time) SubOption {
	return func(o *subOptions) { o.deliver, o.since = jetstream.DeliverByStartTimePolicy, t }
}

// FromSeq replays from a stream sequence.
func FromSeq(seq uint64) SubOption {
	return func(o *subOptions) { o.deliver, o.seq = jetstream.DeliverByStartSequencePolicy, seq }
}

// OnlyNew delivers only events published after subscribing.
func OnlyNew() SubOption { return func(o *subOptions) { o.deliver = jetstream.DeliverNewPolicy } }

// Durable makes the subscription a durable consumer named "<client-id>_<name>" (requires a durable grant).
// The position survives restarts; Since/FromSeq only apply when the consumer is first created.
func Durable(name string) SubOption { return func(o *subOptions) { o.durable = name } }

// AckWait sets how long a durable delivery may take before redelivery (default 30 s).
func AckWait(d time.Duration) SubOption { return func(o *subOptions) { o.ackWait = d } }

// MaxDeliver bounds redeliveries for durable subscriptions (default unlimited).
func MaxDeliver(n int) SubOption { return func(o *subOptions) { o.maxDeliver = n } }

// OnError receives handler errors and decode failures, and the reasons state change events were not delivered:
// ErrStateUnverified (not signed, bad signature, or the keys could not be fetched; test with errors.Is), once per
// lost event ErrStateDropped (a durable gave up on it, see StateMaxDeliveries; it also matches ErrStateUnverified) and,
// once per subscription, ErrStateKeysMissing. Default: ignored.
func OnError(fn func(Event, error)) SubOption { return func(o *subOptions) { o.onError = fn } }

// FromStream subscribes to another stream than the client's default.
func FromStream(name string) SubOption { return func(o *subOptions) { o.stream = name } }

// StateKeys pins the public keys that verify state change events (see VerifyStateChange). Every Subscribe verifies
// the messages on evt.pulse.state.> (and _sys.state.>) by default and delivers only those that verify; with no keys
// configured they are dropped, and ErrStateKeysMissing is reported to OnError once. The keys are pulsed's, listed at
// GET /api/v1/state-keys (public, no token; FetchStateKeys reads them). A remote client
// pins them once, at deploy time, instead of fetching them; a durable key list is the safest source,
// since keys fetched over the network are only as trustworthy as that connection.
// Pin the new key before pulsed rotates (rotation keeps the old keys listed), or events signed with it are terminated
// and reported to OnError as ErrStateUnverified (wrapping statesig.ErrUnknownKey).
func StateKeys(keys ...StateKey) SubOption {
	return func(o *subOptions) { o.state.keys = append(o.state.keys, keys...) }
}

// StateKeysFunc is StateKeys with keys fetched by fn (for example with FetchStateKeys). Subscribe calls it once up
// front (10 second limit, never holding up delivery on failure); the result is cached. When a message names an unknown
// key, fn is called again, at most once a minute (once every 10 seconds after a failure), so a rotated key is picked
// up. A durable subscription naks such a message until the key is known, but only up to StateMaxDeliveries deliveries
// (default 10; every durable, whatever its filter), then terms it and reports ErrStateDropped;
// an ordered one drops it and reports it.
func StateKeysFunc(fn func(ctx context.Context) ([]StateKey, error)) SubOption {
	return func(o *subOptions) { o.state.fetch = fn }
}

// StateMaxDeliveries bounds how often a durable subscription with StateKeysFunc redelivers a state change event whose
// keys could not be obtained (the fetch keeps failing, or the key is not listed yet). Default 10, about 8.5 minutes
// with the growing redelivery delay (1 s, 2 s, 4 s ...), which covers the one-minute key refresh and a pulsed restart;
// n <= 0 keeps the default.
//
// The bound applies to every durable, whatever its filter: a nak'd message stays ack-pending, and once the server's
// MaxAckPending (1000) of them are parked the consumer stops delivering its ordinary events too (the filter asked for
// may differ from the bound durable's real one, and a state-only durable would be parked for good by events nobody can
// verify). For a long key outage, raise the bound with StateMaxDeliveries.
//
// Each delivery that is nak'd is reported to OnError as ErrStateUnverified. After the n-th, or after the bound
// durable's own server-side MaxDeliver deliveries when that is lower (not the MaxDeliver option of this call, which an
// existing durable ignores), the event is termed (never redelivered) and reported once, and only then, as
// ErrStateDropped (which also matches ErrStateUnverified). The event is lost to this subscription: after fixing the key
// source, replay it with a new durable (Since/FromSeq).
func StateMaxDeliveries(n int) SubOption { return func(o *subOptions) { o.state.maxDeliveries = n } }

// UnverifiedStateChanges opts out of state change verification: events under evt.pulse.state.> reach the handler
// whether or not their signature verifies. Only for tools that inspect or debug these events and don't act on them.
func UnverifiedStateChanges() SubOption { return func(o *subOptions) { o.state.off = true } }

// Subscription is a running subscription.
type Subscription struct {
	cc       jetstream.ConsumeContext
	cons     jetstream.Consumer
	consumer string
	cancel   context.CancelFunc
	once     sync.Once

	durable bool

	mu       sync.Mutex // guards the two fields below
	doneName string     // server-side consumer of the last message the callback finished with
	doneSeq  uint64     // its consumer sequence
}

// Consumer is the JetStream consumer name.
func (s *Subscription) Consumer() string { return s.consumer }

// Pending asks the server how far the subscription is and returns how many matching events it has not finished
// with: those the server still has to deliver, plus those the server delivered that the subscription has not yet
// handled (the handler has not returned) or dropped (a state change event that failed verification counts as
// finished once it is dropped). It counts consumer sequences, not stream sequences, so events of other subjects and a
// start position past the end never hold it up. 0 means every matching event stored when the server answered has
// been handled or dropped. For a durable subscription the delivered part is the server's count of unacknowledged
// deliveries (a nak'd event stays pending until it is redelivered and acked or termed).
func (s *Subscription) Pending(ctx context.Context) (uint64, error) {
	info, err := s.cons.Info(ctx)
	if err != nil {
		return 0, err
	}
	if s.durable {
		pending := info.NumPending
		if n := info.NumAckPending; n > 0 {
			pending += uint64(n)
		}
		return pending, nil
	}
	s.mu.Lock()
	name, seq := s.doneName, s.doneSeq
	s.mu.Unlock()
	inFlight := info.Delivered.Consumer
	if name == info.Name { // an ordered consumer that was recreated counts its sequences from 1 again
		inFlight -= min(seq, inFlight)
	}
	return info.NumPending + inFlight, nil
}

// finished records that the callback is done with m (handled or dropped) for Pending.
func (s *Subscription) finished(m jetstream.Msg) {
	md, err := m.Metadata()
	if err != nil {
		return
	}
	s.mu.Lock()
	s.doneName, s.doneSeq = md.Consumer, md.Sequence.Consumer
	s.mu.Unlock()
}

// Stop stops delivery immediately. Durable consumers keep their position on the server. An event delivered while
// Stop is in progress is never acked, so the server redelivers it only after AckWait; use Drain for a graceful stop.
func (s *Subscription) Stop() {
	s.once.Do(func() {
		s.cc.Stop()
		s.cancel()
	})
}

// Drain stops requesting new events, lets the events already delivered to the handler finish (they are handled and
// acked, nakked or termed as the handler result dictates) and returns once the subscription is fully closed.
// Unlike Stop, nothing delivered during the shutdown is left unacked, so a durable consumer is not held back by
// AckWait when it resumes; it keeps its position on the server.
//
// If ctx ends first, Drain cancels the context passed to handlers and returns ctx.Err() without waiting. Events
// already buffered may still reach the handler, with that cancelled context, until Closed fires. Drain is safe on a
// nil or already stopped subscription and may be called more than once.
func (s *Subscription) Drain(ctx context.Context) error {
	if s == nil || s.cc == nil {
		return nil
	}
	s.cc.Drain()
	select {
	case <-s.cc.Closed():
		s.cancel()
		return nil
	case <-ctx.Done():
		s.Stop()
		return ctx.Err()
	}
}

// Closed is closed once the subscription has fully stopped.
func (s *Subscription) Closed() <-chan struct{} { return s.cc.Closed() }

func toEvent(m jetstream.Msg) Event {
	e := envelope.Decode(m.Subject(), m.Headers(), m.Data())
	if md, err := m.Metadata(); err == nil {
		e.Stream, e.Sequence, e.StreamTime, e.Pending = md.Stream, md.Sequence.Stream, md.Timestamp, md.NumPending
	}
	return e
}

// Subscribe delivers events matching filter (under evt.>) to h. Without Durable it uses an ordered consumer
// (in-order, no acks, automatic recovery); with Durable it uses an explicit-ack durable consumer.
func (c *Client) Subscribe(ctx context.Context, filter string, h Handler, opts ...SubOption) (*Subscription, error) {
	o := subOptions{deliver: jetstream.DeliverAllPolicy, stream: c.stream}
	for _, fn := range opts {
		fn(&o)
	}
	if o.stream == DefaultStream {
		if err := envelope.ValidateFilter(filter); err != nil {
			return nil, err
		}
	}
	report := func(e Event, err error) {
		if o.onError != nil {
			o.onError(e, err)
		}
	}
	subCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var cons jetstream.Consumer
	var err error
	if o.durable == "" {
		occ := jetstream.OrderedConsumerConfig{FilterSubjects: []string{filter}, DeliverPolicy: o.deliver}
		if o.deliver == jetstream.DeliverByStartTimePolicy {
			occ.OptStartTime = &o.since
		}
		if o.deliver == jetstream.DeliverByStartSequencePolicy {
			occ.OptStartSeq = o.seq
		}
		cons, err = c.js.OrderedConsumer(ctx, o.stream, occ)
	} else {
		if c.clientID == "" {
			cancel()
			return nil, errors.New("pulse: durable subscriptions need a client connection from Connect")
		}
		cfg := jetstream.ConsumerConfig{
			Durable:       c.clientID + "_" + o.durable,
			FilterSubject: filter,
			AckPolicy:     jetstream.AckExplicitPolicy,
			DeliverPolicy: o.deliver,
			AckWait:       o.ackWait,
			MaxDeliver:    o.maxDeliver,
		}
		if o.deliver == jetstream.DeliverByStartTimePolicy {
			cfg.OptStartTime = &o.since
		}
		if o.deliver == jetstream.DeliverByStartSequencePolicy {
			cfg.OptStartSeq = o.seq
		}
		// An existing durable keeps its server-side position and configuration: bind to it. Updating it would fail
		// for start-position changes ("deliver policy can not be updated") and is not what resuming means.
		cons, err = c.js.Consumer(ctx, o.stream, cfg.Durable)
		if errors.Is(err, jetstream.ErrConsumerNotFound) {
			cons, err = c.js.CreateConsumer(ctx, o.stream, cfg)
			if errors.Is(err, jetstream.ErrConsumerExists) {
				cons, err = c.js.Consumer(ctx, o.stream, cfg.Durable)
			}
		}
	}
	if err != nil {
		cancel()
		return nil, err
	}
	durable := o.durable != ""
	sv := &o.state
	sv.maxDeliver = cons.CachedInfo().Config.MaxDeliver // the bound durable's real config, not the options
	sv.prefetch(subCtx)
	sub := &Subscription{cons: cons, consumer: cons.CachedInfo().Name, cancel: cancel, durable: durable}
	cc, err := cons.Consume(func(m jetstream.Msg) {
		defer sub.finished(m)
		e := toEvent(m)
		// Verified on the message itself (its subject and headers), not on the decoded envelope.
		act, verr := sv.check(subCtx, m.Subject(), m.Headers(), m.Data())
		if act != stateDeliver {
			if verr != nil && (!durable || act != stateRetry) { // a durable retry reports below, with its outcome
				report(e, verr)
			}
			if durable {
				if act == stateRetry {
					// Keys may arrive: not a verdict on the message. But a nak'd message stays ack-pending, and a
					// lasting key outage would park up to the server's MaxAckPending of them and stall every other
					// event of a mixed consumer, so give up after a bounded number of deliveries.
					if md, merr := m.Metadata(); merr == nil && sv.giveUp(md.NumDelivered) {
						report(e, fmt.Errorf("%w: giving up after %d deliveries (see StateMaxDeliveries): %w", ErrStateDropped, md.NumDelivered, verr))
						_ = m.Term()
					} else {
						report(e, verr)
						_ = m.NakWithDelay(backoffFor(m))
					}
				} else {
					_ = m.Term() // a verdict: never redelivered
				}
			}
			return
		}
		herr := h(subCtx, e)
		if !durable {
			if herr != nil {
				report(e, herr)
			}
			return
		}
		var tErr terminalError
		switch {
		case herr == nil:
			_ = m.Ack()
		case errors.As(herr, &tErr):
			report(e, herr)
			_ = m.Term()
		default:
			report(e, herr)
			_ = m.NakWithDelay(backoffFor(m))
		}
	}, jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
		report(Event{}, err)
	}))
	if err != nil {
		cancel()
		return nil, err
	}
	sub.cc = cc
	return sub, nil
}

// redeliveryUnit is the first redelivery delay; a variable only so tests can shorten the whole schedule.
var redeliveryUnit = time.Second

// backoffFor grows the redelivery delay with the delivery count: 1s, 2s, 4s … capped at 5 minutes.
func backoffFor(m jetstream.Msg) time.Duration {
	n := uint64(1)
	if md, err := m.Metadata(); err == nil && md.NumDelivered > 0 {
		n = md.NumDelivered
	}
	d := redeliveryUnit << min(n-1, 9)
	return min(d, 300*redeliveryUnit)
}
