package pulseoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-x/backoff"
	"github.com/aurimasniekis/go-x/natsoutbox"
	"github.com/aurimasniekis/go-x/outbox"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// errCodeMessageTooLarge is the JetStream API error code for a message above the stream's max_msg_size.
const errCodeMessageTooLarge jetstream.ErrorCode = 10054

// drainPoll is how often Close looks whether a draining connection has closed.
const drainPoll = 5 * time.Millisecond

var _ natsoutbox.Conn = (*Conn)(nil)

// Conn publishes outbox messages through a Pulse client. It is safe for concurrent use. Make one with [New] or
// [Connect]; the zero value is not usable.
type Conn struct {
	client *pulse.Client
}

// New wraps client, which must not be nil. [Conn.Close] closes the client's connection only if the client owns it
// (it came from pulse.Connect, not pulse.New).
func New(client *pulse.Client) *Conn { return &Conn{client: client} }

// Connect dials url with pulse.Connect and returns a connection that owns the client. It returns when ctx ends, and a
// connection that comes up after that is closed. ctx bounds the dial only: the connection is not tied to it.
//
// Nil options are skipped. After ctx has ended the dial can still be running, so do not change or wipe what the options
// hold (the bytes given to pulse.WithCreds) after that.
//
// The result is a natsoutbox.Conn, so it can be returned from the dial function of natsoutbox.NewSwitch as it is: on
// an error it is nil, never a nil *Conn.
func Connect(ctx context.Context, url string, opts ...pulse.Option) (natsoutbox.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("pulseoutbox: connect: %w", err)
	}
	type result struct {
		client *pulse.Client
		err    error
	}
	done := make(chan result, 1)
	opts = slices.DeleteFunc(slices.Clone(opts), func(o pulse.Option) bool { return o == nil })
	go func() {
		c, err := pulse.Connect(url, opts...)
		done <- result{c, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, connectError(url, r.err)
		}
		return New(r.client), nil
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil {
				New(r.client).Close()
			}
		}()
		return nil, fmt.Errorf("pulseoutbox: connect: %w", ctx.Err())
	}
}

// Publish sends m as an event and returns nil once the stream has stored it, or already had it (a duplicate by ID).
// The package documentation says how the fields of m are mapped and which errors are permanent. m is not changed.
//
// While the connection is not up, it returns a temporary error at once instead of leaving the message in the client's
// reconnect buffer.
func (c *Conn) Publish(ctx context.Context, m outbox.Message) error {
	opts, err := publishOptions(m)
	if err != nil {
		return publishError(err)
	}
	nc := c.client.Conn()
	// Read before the state: an unchanged count afterwards means the connection was not replaced in between.
	reconnects := nc.Stats().Reconnects
	if !nc.IsConnected() {
		return notConnected(nc)
	}
	if _, err := c.client.Publish(ctx, m.Subject, m.Type, m.Payload, opts...); err != nil {
		// nats.go checks the size against the last INFO it read, which while reconnecting can be stale or from a
		// server that never became the connection. Its refusal counts only if the connection stayed up.
		if errors.Is(err, nats.ErrMaxPayload) && (!nc.IsConnected() || nc.Stats().Reconnects != reconnects) {
			return notConnected(nc)
		}
		return publishError(err)
	}
	return nil
}

// Connected reports whether the NATS connection is up now. It is false while the client reconnects and after the
// connection closed.
func (c *Conn) Connected() bool { return c.client.Conn().IsConnected() }

// Close closes the client as [pulse.Client.Close] does: it drains a connection the client owns and leaves any other
// open. It may be called more than once.
//
// It waits until a draining connection has closed: normally milliseconds, but by default up to about 35 seconds (the 30
// second drain timeout, settable with nats.DrainTimeout, and a 5 second flush). Switch.Close and Switch.Disable of
// natsoutbox wait for it.
func (c *Conn) Close() {
	nc := c.client.Conn()
	c.client.Close()
	for nc.IsDraining() {
		time.Sleep(drainPoll)
	}
}

// notConnected is the temporary error of a publish without a connection. It must not wrap nats.ErrMaxPayload, which
// natsoutbox.IsPermanent takes as permanent.
func notConnected(nc *nats.Conn) error {
	cause := nats.ErrDisconnected
	if nc.IsClosed() {
		cause = nats.ErrConnectionClosed
	}
	return fmt.Errorf("pulseoutbox: publish: %w: %w", natsoutbox.ErrNotConnected, cause)
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{natsoutbox.ErrInvalidMessage}, args...)...)
}

// publishOptions maps m to the options of pulse.Client.Publish. Its errors never quote values.
func publishOptions(m outbox.Message) ([]pulse.PublishOption, error) {
	if m.ID == "" || !validField(m.ID) {
		return nil, invalid("the ID is empty or cannot be a Nats-Msg-Id")
	}
	if !validField(m.Type) {
		return nil, invalid("the type cannot be a header value")
	}
	opts := []pulse.PublishOption{pulse.WithID(m.ID)}
	contentType := ""
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(m.Headers)) {
		value := m.Headers[name]
		if !validName(name) {
			return nil, invalid("header name %q", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return nil, invalid("the value of header %q has a line break or NUL", name)
		}
		switch field := strings.ToLower(name); field {
		case strings.ToLower(envelope.HeaderID), envelope.HeaderType:
			// The message's ID and Type win.
		case envelope.HeaderBlob, envelope.HeaderBlobSize, envelope.HeaderBlobSHA256:
			return nil, invalid("header %q: blob references cannot be sent", name)
		case envelope.HeaderContentType, envelope.HeaderSource, envelope.HeaderTime:
			if seen[field] {
				return nil, invalid("header %q is given twice", field)
			}
			seen[field] = true
			if value == "" {
				continue
			}
			switch field {
			case envelope.HeaderContentType:
				contentType = value
			case envelope.HeaderSource:
				opts = append(opts, pulse.WithEventSource(value))
			case envelope.HeaderTime:
				t, err := time.Parse(envelope.TimeFormat, value)
				if err != nil || t.IsZero() {
					return nil, invalid("header %q is not an RFC 3339 time", name)
				}
				opts = append(opts, pulse.WithTime(t))
			}
		default:
			opts = append(opts, pulse.WithHeader(name, value))
		}
	}
	if contentType == "" && json.Valid(m.Payload) {
		contentType = envelope.ContentJSON
	}
	// An empty content type keeps the SDK's default for bytes, application/octet-stream.
	return append(opts, pulse.WithContentType(contentType)), nil
}

// validField reports whether s reaches the server unchanged as a header value.
func validField(s string) bool {
	return !strings.ContainsAny(s, "\r\n\x00") && strings.TrimSpace(s) == s
}

// validName reports whether s is an HTTP header field name (an RFC 9110 token), which is what NATS can carry.
func validName(s string) bool {
	const punct = "!#$%&'*+-.^_|~`"
	for _, r := range s {
		alnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !alnum && !strings.ContainsRune(punct, r) {
			return false
		}
	}
	return s != ""
}

// publishError names the cause of a failed publish with a natsoutbox sentinel where there is one, removes secrets and
// marks what a resend cannot fix.
func publishError(err error) error {
	api, isAPI := errors.AsType[*jetstream.APIError](err)
	switch {
	case errors.Is(err, envelope.ErrSubject):
		err = fmt.Errorf("%w: %w", natsoutbox.ErrInvalidSubject, err)
	case errors.Is(err, nats.ErrBadHeaderMsg):
		err = fmt.Errorf("%w: %w", natsoutbox.ErrInvalidMessage, err)
	case errors.Is(err, nats.ErrMaxPayload) || isAPI && api.ErrorCode == errCodeMessageTooLarge:
		err = fmt.Errorf("%w: %w", natsoutbox.ErrPayloadTooLarge, err)
	}
	permanent := natsoutbox.IsPermanent(err)
	err = redactError(fmt.Errorf("pulseoutbox: publish: %w", err))
	if permanent {
		return backoff.Permanent(err)
	}
	return err
}
