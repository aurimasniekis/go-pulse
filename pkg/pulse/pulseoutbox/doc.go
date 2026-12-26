// Package pulseoutbox makes a Pulse [pulse.Client] a [natsoutbox.Conn] (PL-SDK-008), so an application with a
// transactional outbox (github.com/aurimasniekis/go-x/outbox) can send to Pulse with an outbox relay or a
// [natsoutbox.Switch]:
//
//	func(ctx context.Context, s Settings) (natsoutbox.Conn, error) {
//		return pulseoutbox.Connect(ctx, s.URL, pulse.WithCreds(s.Creds), pulse.WithSource(s.Source))
//	}
//
// # Mapping
//
// Message.Subject is the event subject (evt.<domain>.<entity>.<action>[.<key>…]), Message.ID the event ID
// (Nats-Msg-Id), Message.Type the ce-type ("" publishes an untyped event) and Message.Payload the data, unchanged.
//
// These Message.Headers, matched without regard to case, are envelope fields:
//
//   - content-type sets the content type. Without it, a payload that is valid JSON is application/json and any other
//     payload is application/octet-stream.
//   - ce-source overrides the client's source.
//   - ce-time sets the event time, in RFC 3339 form with optional fraction. Anything else is a permanent error: the
//     adapter does not replace a time the application meant with another one.
//   - Nats-Msg-Id and ce-type are ignored: the message's ID and Type always win.
//   - pulse-blob, pulse-blob-size and pulse-blob-sha256 are a permanent error: a blob reference cannot be sent
//     through an outbox message.
//
// An empty value of content-type, ce-source or ce-time is the same as leaving the header out. Every other header is
// sent under its own name with its value, except that nats.go trims white space around the value. Other Nats-* headers
// therefore act on the stream: a publish asking for a feature the stream refuses comes back as a temporary error, which
// the relay retries until its limit, and on a stream that allows rollups Nats-Rollup deletes history. A header name
// that is not an HTTP token, a value with a line break or NUL, and two spellings of one envelope field are permanent
// errors.
//
// # What to expect
//
//   - A message without an ID is a permanent error: a random ID would defeat de-duplication. outbox.Enqueue always
//     sets one.
//   - Pulse de-duplicates by ID for 2 minutes. A relay retry later than that can store the event again, so consumers
//     must tolerate repeats.
//   - Without a ce-time header the event time is the time of the publish, not of the enqueue.
//   - A publish the client is not permitted to make is not refused with an answer: it shows up as a timeout
//     (context.DeadlineExceeded), which is temporary.
//
// # Errors
//
// Errors a resend of the same message cannot fix are marked with backoff.Permanent, so the relay dead-letters the
// message at once: an invalid subject ([natsoutbox.ErrInvalidSubject]), message or header
// ([natsoutbox.ErrInvalidMessage]) and a message above max_payload or the stream's max_msg_size
// ([natsoutbox.ErrPayloadTooLarge]). Timeouts, no stream, a full stream, a lost connection, permissions and unknown
// errors are temporary. errors.Is reaches the causes.
//
// While the connection is not up, a publish fails at once with a temporary [natsoutbox.ErrNotConnected]. The client's
// own max_payload refusal is permanent only if the connection stayed up, because the limit it checks while reconnecting
// can be stale.
//
// Errors never carry credentials. An error whose text would is replaced by one with a redacted text that still
// answers errors.Is, but that cannot be unwrapped.
package pulseoutbox
