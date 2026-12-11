// Package query is the explorer engine (PL-EXP-001..006, ADR-0022): paged reads over a stream with server-side
// filters, bounded by budgets.
package query

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"
)

// Direction of a query.
type Direction string

// Directions.
const (
	Forward  Direction = "forward"
	Backward Direction = "backward"
)

// UntypedType matches events without ce-type in Request.Type.
const UntypedType = "(untyped)"

// Limits.
const (
	DefaultLimit = 50
	MaxLimit     = 500
	window       = 256
)

// Budget bounds one query (PL-EXP-006).
type Budget struct {
	MaxMsgs  int
	MaxBytes int64
	MaxTime  time.Duration
}

// DefaultBudget is 50k messages, 64 MB, 3 s.
var DefaultBudget = Budget{MaxMsgs: 50_000, MaxBytes: 64 << 20, MaxTime: 3 * time.Second}

// Request describes one page.
type Request struct {
	Stream    string
	Subjects  []string // filters; empty means everything in the stream
	Dir       Direction
	StartSeq  uint64    // forward: first sequence to read; backward: the newest sequence to read, inclusive (the scan goes down from it)
	StartTime time.Time // stream time, inclusive: forward, the first event to read (exclusive with StartSeq); backward, the oldest event wanted
	EndTime   time.Time // stream time, inclusive: nothing newer is read, in either direction
	EndSeq    uint64    // sequence, inclusive: nothing newer is read, in either direction
	Limit     int
	Type      string            // exact ce-type, or UntypedType
	Headers   map[string]string // exact header values
	Contains  string            // payload substring
	JSONPath  string            // dot path into a JSON payload, e.g. "door.name"
	JSONValue string            // compared to the value at JSONPath rendered as a string
	Cursor    string
}

// Message is one returned event.
type Message struct {
	Stream  string              `json:"stream"`
	Seq     uint64              `json:"seq"`
	Subject string              `json:"subject"`
	Time    time.Time           `json:"time"`
	Headers map[string][]string `json:"headers"`
	Data    []byte              `json:"data"`
	Size    int                 `json:"size"`
	// Undecodable marks a placeholder for an event whose stored header block cannot be parsed, so it cannot be read
	// through direct get. It carries the sequence, stored time and subject only (no headers or payload); Reason says why.
	Undecodable bool   `json:"undecodable,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Result is a page.
type Result struct {
	Messages     []Message `json:"messages"`
	Next         string    `json:"next,omitempty"`
	Scanned      int       `json:"scanned"`
	ScannedBytes int64     `json:"scanned_bytes"`
	Partial      bool      `json:"partial"`
	Reason       string    `json:"reason,omitempty"` // msgs | bytes | time when Partial
	FirstSeq     uint64    `json:"first_seq"`
	LastSeq      uint64    `json:"last_seq"`
	// ScannedSeq is the last sequence the scan covered, in scan direction (the highest one going forward, the lowest
	// going backward); 0 when nothing was scanned. With a partial page it shows how far the scan got.
	ScannedSeq uint64 `json:"scanned_seq"`
}

// Errors.
var (
	ErrBusy    = errors.New("too many concurrent queries")
	ErrRequest = errors.New("invalid query")
)

// Engine runs queries.
type Engine struct {
	js     jetstream.JetStream
	sem    chan struct{}
	budget Budget
}

// New returns an engine with at most concurrency parallel queries.
func New(js jetstream.JetStream, concurrency int, b Budget) *Engine {
	if concurrency <= 0 {
		concurrency = 4
	}
	return &Engine{js: js, sem: make(chan struct{}, concurrency), budget: b}
}

func (r *Request) normalize() error {
	if r.Stream == "" {
		return fmt.Errorf("%w: stream is required", ErrRequest)
	}
	if r.Dir == "" {
		r.Dir = Forward
	}
	if r.Dir != Forward && r.Dir != Backward {
		return fmt.Errorf("%w: direction must be forward or backward", ErrRequest)
	}
	if r.Limit <= 0 {
		r.Limit = DefaultLimit
	}
	if r.Limit > MaxLimit {
		r.Limit = MaxLimit
	}
	if !r.StartTime.IsZero() && r.StartSeq != 0 && r.Dir == Forward {
		return fmt.Errorf("%w: start time and start sequence are exclusive going forward", ErrRequest)
	}
	if !r.StartTime.IsZero() && !r.EndTime.IsZero() && r.StartTime.After(r.EndTime) {
		return fmt.Errorf("%w: start time is after end time", ErrRequest)
	}
	if r.Dir == Forward && r.StartSeq != 0 && r.EndSeq != 0 && r.StartSeq > r.EndSeq {
		return fmt.Errorf("%w: start sequence is after end sequence", ErrRequest)
	}
	if (r.JSONPath == "") != (r.JSONValue == "") {
		return fmt.Errorf("%w: json path and value go together", ErrRequest)
	}
	for _, s := range r.Subjects {
		if s == "" || strings.ContainsAny(s, " \t") {
			return fmt.Errorf("%w: bad subject filter %q", ErrRequest, s)
		}
	}
	return nil
}

// Validate reports whether the request is well formed, as Run would, without reading anything.
func (r Request) Validate() error { return r.normalize() }

type run struct {
	e       *Engine
	r       *Request
	res     *Result
	started time.Time
	ctx     context.Context
	// floor and ceil bound the sequences the run reads (inclusive): the stream's first and last, narrowed by the time
	// and sequence bounds of the request.
	floor, ceil uint64
	hitCeil     bool
	minSeen     uint64
	maxSeen     uint64
}

// seqAtOrAfter is the sequence of the first message stored at or after t; ok is false when every message is older.
func (e *Engine) seqAtOrAfter(ctx context.Context, stream string, t time.Time) (seq uint64, ok bool, err error) {
	msgs, err := jetstreamext.GetBatch(ctx, e.js, stream, 1, jetstreamext.GetBatchStartTime(t))
	if err != nil {
		return 0, false, err
	}
	for m, err := range msgs {
		if errors.Is(err, jetstreamext.ErrNoMessages) {
			return 0, false, nil
		}
		if err != nil && errors.Is(WrapReadErr(err), ErrUndecodable) {
			// The message at the bound has an unparsable header block; its stored time and sequence are still known.
			seq, _, _, rerr := e.rawTimeAtOrAfter(ctx, stream, t)
			if errors.Is(rerr, errNoMessage) {
				return 0, false, nil
			}
			return seq, rerr == nil, rerr
		}
		if err != nil {
			return 0, false, err
		}
		return StoredSequence(m.Sequence, m.Header), true, nil
	}
	return 0, false, nil
}

// bounds narrows [FirstSeq, LastSeq] by the request's time and sequence bounds. Times are resolved to sequences with
// one direct get each, which is exact because stream time grows with the sequence. It reports false when nothing in
// the stream can match.
func (x *run) bounds(st jetstream.StreamState) (bool, error) {
	x.floor, x.ceil = st.FirstSeq, st.LastSeq
	if x.r.EndSeq != 0 {
		x.ceil = min(x.ceil, x.r.EndSeq)
	}
	if !x.r.EndTime.IsZero() {
		seq, ok, err := x.e.seqAtOrAfter(x.ctx, x.r.Stream, x.r.EndTime.Add(time.Nanosecond))
		if err != nil {
			return false, err
		}
		if ok {
			x.ceil = min(x.ceil, seq-1)
		}
	}
	if x.r.Dir == Backward && !x.r.StartTime.IsZero() {
		seq, ok, err := x.e.seqAtOrAfter(x.ctx, x.r.Stream, x.r.StartTime)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		x.floor = max(x.floor, seq)
	}
	return x.floor <= x.ceil, nil
}

func (x *run) saw(seq uint64) {
	x.maxSeen = max(x.maxSeen, seq)
	if x.minSeen == 0 || seq < x.minSeen {
		x.minSeen = seq
	}
}

func (x *run) exhausted() bool {
	switch {
	case x.res.Scanned >= x.e.budget.MaxMsgs:
		x.res.Partial, x.res.Reason = true, "msgs"
	case x.res.ScannedBytes >= x.e.budget.MaxBytes:
		x.res.Partial, x.res.Reason = true, "bytes"
	case time.Since(x.started) >= x.e.budget.MaxTime || x.ctx.Err() != nil:
		x.res.Partial, x.res.Reason = true, "time"
	default:
		return false
	}
	return true
}

// directGetHeaders are added by the server to direct-get replies; they describe the read, not the event.
var directGetHeaders = []string{"Nats-Stream", "Nats-Subject", "Nats-Sequence", "Nats-Time-Stamp", "Nats-Last-Sequence",
	"Nats-Num-Pending", "Nats-UpTo-Sequence"}

// StoredSubject is the subject a message is stored under, as read through direct get. The server appends its own
// Nats-Subject header after the headers the publisher set, so the last value is the stored subject; earlier values
// come from the publisher and are ignored. Without the header it returns fallback.
func StoredSubject(fallback string, h nats.Header) string {
	if vs := h[directGetSubject]; len(vs) > 0 {
		return vs[len(vs)-1]
	}
	return fallback
}

const (
	directGetSubject  = "Nats-Subject"
	directGetSequence = "Nats-Sequence"
	directGetTime     = "Nats-Time-Stamp"
)

// StoredSequence is the stream sequence of a message read through direct get. Like StoredSubject it takes the last
// header value, the one the server appended; without a parsable header it returns fallback.
func StoredSequence(fallback uint64, h nats.Header) uint64 {
	if vs := h[directGetSequence]; len(vs) > 0 {
		if n, err := strconv.ParseUint(vs[len(vs)-1], 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

// StoredTime is the store time of a message read through direct get (last header value wins); without a parsable
// header it returns fallback.
func StoredTime(fallback time.Time, h nats.Header) time.Time {
	if vs := h[directGetTime]; len(vs) > 0 {
		if t, err := time.Parse(time.RFC3339Nano, vs[len(vs)-1]); err == nil {
			return t
		}
	}
	return fallback
}

// StoredMeta returns the subject, sequence and time of a direct-get message from the server-appended header values.
// Call it before StripReadHeaders.
func StoredMeta(m *jetstream.RawStreamMsg) (subject string, seq uint64, t time.Time) {
	return StoredSubject(m.Subject, m.Header), StoredSequence(m.Sequence, m.Header), StoredTime(m.Time, m.Header)
}

// StripReadHeaders removes direct-get metadata headers in place.
func StripReadHeaders(h nats.Header) {
	for _, k := range directGetHeaders {
		delete(h, k)
	}
}

// MessageSize is an event's size as the dashboard and APIs report it: subject, header names and values, and payload,
// the same measure as the rollups' byte counts.
func MessageSize(subject string, h nats.Header, data []byte) int {
	size := len(subject) + len(data)
	for k, vs := range h {
		size += len(k)
		for _, v := range vs {
			size += len(v)
		}
	}
	return size
}

// consider takes a trusted subject: direct-get callers pass StoredSubject, consumer callers the delivery subject.
func (x *run) consider(stream string, seq uint64, subject string, t time.Time, h nats.Header, data []byte) {
	StripReadHeaders(h)
	x.res.Scanned++
	x.saw(seq)
	size := MessageSize(subject, h, data)
	x.res.ScannedBytes += int64(size)
	if !matchesAny(x.r.Subjects, subject) || !x.r.Matches(h, data) {
		return
	}
	x.res.Messages = append(x.res.Messages, Message{Stream: stream, Seq: seq, Subject: subject, Time: t.UTC(),
		Headers: h, Data: data, Size: size})
}

// ValidateFilters checks the content filters (type, headers, payload) a live tail shares with the Explorer.
func (r *Request) ValidateFilters() error {
	if (r.JSONPath == "") != (r.JSONValue == "") {
		return fmt.Errorf("%w: json path and value go together", ErrRequest)
	}
	return nil
}

// Matches reports whether an event's headers and payload pass the type, header and payload filters (subjects are
// matched elsewhere).
func (r *Request) Matches(h nats.Header, data []byte) bool {
	if r.Type != "" {
		t := h.Get("ce-type")
		if r.Type == UntypedType {
			if t != "" {
				return false
			}
		} else if t != r.Type {
			return false
		}
	}
	for k, v := range r.Headers {
		if h.Get(k) != v {
			return false
		}
	}
	if r.Contains != "" && !bytes.Contains(data, []byte(r.Contains)) {
		return false
	}
	if r.JSONPath != "" {
		v, ok := jsonLookup(data, r.JSONPath)
		if !ok || v != r.JSONValue {
			return false
		}
	}
	return true
}

// jsonLookup follows a dot path through objects (and numeric indexes into arrays) and renders scalars as strings.
func jsonLookup(data []byte, path string) (string, bool) {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return "", false
	}
	for _, p := range strings.Split(path, ".") {
		switch cur := v.(type) {
		case map[string]any:
			nv, ok := cur[p]
			if !ok {
				return "", false
			}
			v = nv
		case []any:
			var i int
			if _, err := fmt.Sscanf(p, "%d", &i); err != nil || i < 0 || i >= len(cur) {
				return "", false
			}
			v = cur[i]
		default:
			return "", false
		}
	}
	switch s := v.(type) {
	case string:
		return s, true
	case nil:
		return "null", true
	case map[string]any, []any:
		b, _ := json.Marshal(s)
		return string(b), true
	default:
		return fmt.Sprint(s), true
	}
}

// Run executes one page.
func (e *Engine) Run(ctx context.Context, r Request) (*Result, error) {
	if err := r.normalize(); err != nil {
		return nil, err
	}
	select {
	case e.sem <- struct{}{}:
		defer func() { <-e.sem }()
	case <-time.After(time.Second):
		return nil, ErrBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s, err := e.js.Stream(ctx, r.Stream)
	if err != nil {
		return nil, err
	}
	st := s.CachedInfo().State
	res := &Result{FirstSeq: st.FirstSeq, LastSeq: st.LastSeq, Messages: []Message{}}
	if r.Cursor != "" {
		c, err := decodeCursor(r.Cursor, &r)
		if err != nil {
			return nil, err
		}
		r.StartSeq = c.Seq
		if r.Dir == Forward {
			r.StartTime = time.Time{}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, e.budget.MaxTime+time.Second)
	defer cancel()
	x := &run{e: e, r: &r, res: res, started: time.Now(), ctx: ctx}
	if st.Msgs == 0 {
		return res, nil
	}
	if ok, err := x.bounds(st); err != nil || !ok {
		return res, err
	}
	var next uint64
	if r.Dir == Forward {
		next, err = x.forward(st)
	} else {
		next, err = x.backward(st)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case next != 0 && r.Dir == Forward:
		res.ScannedSeq = next - 1
	case next != 0:
		res.ScannedSeq = next + 1
	case r.Dir == Forward:
		res.ScannedSeq = x.maxSeen
	default:
		res.ScannedSeq = x.minSeen
	}
	if next != 0 {
		res.Next = encodeCursor(cursor{Stream: r.Stream, Dir: r.Dir, Seq: next, Hash: filterHash(&r)})
	}
	return res, nil
}

// forward returns the next sequence to read, or 0 when the end of the stream was reached.
func (x *run) forward(st jetstream.StreamState) (uint64, error) {
	if len(x.r.Subjects) > 1 {
		return x.forwardConsumer(st)
	}
	seq := x.r.StartSeq
	if seq == 0 && x.r.StartTime.IsZero() {
		seq = st.FirstSeq
	}
	if seq == 0 {
		// Resolve the start time to a sequence first: the message at the bound may be one whose headers cannot be read.
		s, ok, err := x.e.seqAtOrAfter(x.ctx, x.r.Stream, x.r.StartTime)
		if err != nil || !ok {
			return 0, err
		}
		seq = max(s, x.floor)
	}
	if seq > x.ceil {
		return 0, nil
	}
	for len(x.res.Messages) < x.r.Limit {
		if x.exhausted() {
			return seq, nil
		}
		opts := []jetstreamext.GetBatchOpt{}
		opts = append(opts, jetstreamext.GetBatchSeq(seq))
		if len(x.r.Subjects) == 1 {
			opts = append(opts, jetstreamext.GetBatchSubject(x.r.Subjects[0]))
		}
		batch := min(window, x.e.budget.MaxMsgs-x.res.Scanned)
		msgs, err := jetstreamext.GetBatch(x.ctx, x.e.js, x.r.Stream, batch, opts...)
		if err != nil {
			return 0, err
		}
		n, last, cut, err := x.drain(msgs, seq, func() bool { return len(x.res.Messages) >= x.r.Limit })
		if err != nil {
			return 0, err
		}
		if n == 0 || x.hitCeil {
			return 0, nil
		}
		seq = last + 1
		if len(x.res.Messages) >= x.r.Limit {
			if seq > x.ceil {
				return 0, nil
			}
			return seq, nil
		}
		if (n < batch && !cut) || last >= x.ceil {
			return 0, nil
		}
	}
	return seq, nil
}

// drain consumes a GetBatch iterator that started at from, stopping early when stop() is true. It returns how many
// messages were read and the last sequence read. cut reports that the batch ended at a message that could not be
// decoded: that message is counted (and listed as a placeholder when it passes the filters) and the caller continues
// after last.
func (x *run) drain(msgs iter.Seq2[*jetstream.RawStreamMsg, error], from uint64, stop func() bool) (n int, last uint64, cut bool, err error) {
	for m, err := range msgs {
		if errors.Is(err, jetstreamext.ErrNoMessages) {
			break
		}
		if errors.Is(err, jetstreamext.ErrInvalidResponse) {
			seq, ok, perr := x.skipUndecodable(max(from, last+1, x.floor))
			if perr != nil || !ok {
				return n, last, false, err
			}
			if seq > x.ceil {
				x.hitCeil = true
				break
			}
			return n + 1, seq, true, nil
		}
		if err != nil {
			return n, last, false, err
		}
		subject, seq, t := StoredMeta(m)
		if seq > x.ceil {
			x.hitCeil = true
			break
		}
		n++
		last = seq
		x.consider(x.r.Stream, seq, subject, t, m.Header, m.Data)
		if stop() {
			break
		}
	}
	return n, last, false, nil
}

// ErrUndecodable is returned when a single event cannot be read because its stored header block is malformed.
var ErrUndecodable = errors.New("the event's stored header block is malformed, so it cannot be read")

// WrapReadErr turns the error a direct get of one message gives for an unparsable header block into ErrUndecodable.
// Other errors pass through.
func WrapReadErr(err error) error {
	if err != nil && (errors.Is(err, jetstreamext.ErrInvalidResponse) || strings.Contains(err.Error(), "response should have headers")) {
		return ErrUndecodable
	}
	return err
}

// ReasonUndecodable is the Reason of a placeholder for an event whose stored header block cannot be parsed.
const ReasonUndecodable = "malformed header block"

// rawGet reads the first message stored at or after from that matches subject (a filter, or ">" for any) through the
// stream's message API instead of direct get: its reply is JSON, so it works for a message whose header block the
// NATS client cannot parse. It returns the message's sequence, stored subject and time.
func (e *Engine) rawGet(ctx context.Context, stream string, from uint64, subject string) (uint64, string, time.Time, error) {
	if subject == "" {
		subject = ">"
	}
	return e.rawGetReq(ctx, stream, map[string]any{"seq": from, "next_by_subj": subject})
}

// errNoMessage is returned by rawGetReq when nothing is stored at or after the requested point.
var errNoMessage = errors.New("no message")

// rawTimeAtOrAfter is rawGet for the first message stored at or after t. It reads only the stored time, subject and
// sequence, so it works for a message whose header block cannot be parsed.
func (e *Engine) rawTimeAtOrAfter(ctx context.Context, stream string, t time.Time) (uint64, string, time.Time, error) {
	return e.rawGetReq(ctx, stream, map[string]any{"start_time": t.UTC()})
}

func (e *Engine) rawGetReq(ctx context.Context, stream string, body map[string]any) (uint64, string, time.Time, error) {
	req, _ := json.Marshal(body)
	prefix := "$JS.API."
	if o := e.js.Options(); o.APIPrefix != "" {
		prefix = strings.TrimSuffix(o.APIPrefix, ".") + "."
	} else if o.Domain != "" {
		prefix = "$JS." + o.Domain + "."
	}
	reply, err := e.js.Conn().RequestWithContext(ctx, prefix+"STREAM.MSG.GET."+stream, req)
	if err != nil {
		return 0, "", time.Time{}, err
	}
	var resp struct {
		Error *struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
		Message *struct {
			Subject string    `json:"subject"`
			Seq     uint64    `json:"seq"`
			Time    time.Time `json:"time"`
		} `json:"message"`
	}
	if err := json.Unmarshal(reply.Data, &resp); err != nil {
		return 0, "", time.Time{}, err
	}
	if resp.Error != nil && resp.Error.Code == 404 {
		return 0, "", time.Time{}, errNoMessage
	}
	if resp.Error != nil || resp.Message == nil {
		return 0, "", time.Time{}, errors.New("message lookup failed")
	}
	return resp.Message.Seq, resp.Message.Subject, resp.Message.Time, nil
}

// skipUndecodable finds the message a direct-get batch stopped at (the first one at or after from that matches the
// request's subject filter), records it as a placeholder when it passes the filters, and returns its sequence. ok is
// false when it cannot be found, and the original error then stands.
func (x *run) skipUndecodable(from uint64) (seq uint64, ok bool, err error) {
	filter := ""
	if len(x.r.Subjects) == 1 {
		filter = x.r.Subjects[0]
	}
	seq, subject, t, err := x.e.rawGet(x.ctx, x.r.Stream, from, filter)
	if err != nil {
		return 0, false, err
	}
	if seq < from || (x.r.Dir == Forward && !x.r.StartTime.IsZero() && t.Before(x.r.StartTime)) {
		return 0, false, nil // not the message the batch stopped at
	}
	x.res.Scanned++
	x.saw(seq)
	x.res.ScannedBytes += int64(len(subject))
	// A placeholder has no headers or payload to test, so it only stands in for events when no content filter is set.
	r := x.r
	if seq <= x.ceil && matchesAny(r.Subjects, subject) && r.Type == "" && len(r.Headers) == 0 && r.Contains == "" && r.JSONPath == "" {
		x.res.Messages = append(x.res.Messages, Message{Stream: r.Stream, Seq: seq, Subject: subject, Time: t.UTC(),
			Size: len(subject), Undecodable: true, Reason: ReasonUndecodable})
	}
	return seq, true, nil
}

func (x *run) forwardConsumer(st jetstream.StreamState) (uint64, error) {
	cfg := jetstream.OrderedConsumerConfig{FilterSubjects: x.r.Subjects, InactiveThreshold: 30 * time.Second}
	switch {
	case x.r.StartSeq > 0:
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, x.r.StartSeq
	case !x.r.StartTime.IsZero():
		t := x.r.StartTime
		cfg.DeliverPolicy, cfg.OptStartTime = jetstream.DeliverByStartTimePolicy, &t
	default:
		cfg.DeliverPolicy = jetstream.DeliverAllPolicy
	}
	cons, err := x.e.js.OrderedConsumer(x.ctx, x.r.Stream, cfg)
	if err != nil {
		return 0, err
	}
	var last uint64
	for len(x.res.Messages) < x.r.Limit && !x.exhausted() {
		batch, err := cons.Fetch(min(window, x.r.Limit-len(x.res.Messages)), jetstream.FetchMaxWait(500*time.Millisecond))
		if err != nil {
			return 0, err
		}
		got := 0
		var pending uint64 = 1
		for m := range batch.Messages() {
			got++
			md, err := m.Metadata()
			if err != nil {
				continue
			}
			if md.Sequence.Stream > x.ceil {
				x.hitCeil = true
				continue
			}
			last, pending = md.Sequence.Stream, md.NumPending
			x.consider(x.r.Stream, last, m.Subject(), md.Timestamp, m.Headers(), m.Data())
		}
		if batch.Error() != nil && !errors.Is(batch.Error(), nats.ErrTimeout) {
			return 0, batch.Error()
		}
		if got == 0 || pending == 0 || x.hitCeil {
			return 0, nil
		}
	}
	if last == 0 || last >= x.ceil {
		return 0, nil
	}
	return last + 1, nil
}

// backward walks windows of sequences from the top down and returns matches newest first.
func (x *run) backward(st jetstream.StreamState) (uint64, error) {
	hi := x.r.StartSeq
	if hi == 0 || hi > x.ceil {
		hi = x.ceil
	}
	for hi >= x.floor && len(x.res.Messages) < x.r.Limit {
		if x.exhausted() {
			return hi, nil
		}
		lo := x.floor
		if hi >= x.floor+window {
			lo = hi - window + 1
		}
		var page []Message
		saved := x.res.Messages
		x.res.Messages = nil
		opts := []jetstreamext.GetBatchOpt{jetstreamext.GetBatchSeq(lo)}
		if len(x.r.Subjects) == 1 {
			opts = append(opts, jetstreamext.GetBatchSubject(x.r.Subjects[0]))
		}
		// A message that cannot be decoded ends its batch; it is listed as a placeholder and the read goes on after it.
		read := lo - 1 // the last sequence read in this window
		for cur := lo; cur <= hi; {
			opts[0] = jetstreamext.GetBatchSeq(cur)
			msgs, err := jetstreamext.GetBatch(x.ctx, x.e.js, x.r.Stream, int(hi-cur+1), opts...) //nolint:gosec // hi-cur < window
			if err != nil {
				return 0, err
			}
			cur = hi + 1
			for m, err := range msgs {
				if errors.Is(err, jetstreamext.ErrNoMessages) {
					break
				}
				if errors.Is(err, jetstreamext.ErrInvalidResponse) {
					seq, ok, perr := x.skipUndecodable(max(lo, read+1))
					if perr != nil || !ok || seq > hi {
						return 0, err
					}
					read, cur = seq, seq+1 // the next skip must start after this one
					break
				}
				if err != nil {
					return 0, err
				}
				subject, seq, t := StoredMeta(m)
				if seq > hi {
					break // a sparse subject filter can jump past the window
				}
				read = seq
				x.consider(x.r.Stream, seq, subject, t, m.Header, m.Data)
			}
		}
		page = x.res.Messages
		x.res.Messages = saved
		// Newest first; keep only what fits, and resume just below the oldest returned message.
		for i := len(page) - 1; i >= 0; i-- {
			if len(x.res.Messages) == x.r.Limit {
				return page[i+1].Seq - 1, nil
			}
			x.res.Messages = append(x.res.Messages, page[i])
		}
		if lo == x.floor {
			return 0, nil
		}
		hi = lo - 1
	}
	if len(x.res.Messages) == x.r.Limit {
		oldest := x.res.Messages[len(x.res.Messages)-1].Seq
		if oldest <= x.floor {
			return 0, nil
		}
		return oldest - 1, nil
	}
	if hi < x.floor {
		return 0, nil
	}
	return hi, nil
}
