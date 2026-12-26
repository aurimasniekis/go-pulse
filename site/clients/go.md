# Go SDK

Package [`github.com/aurimasniekis/go-pulse/pkg/pulse`](https://github.com/aurimasniekis/go-pulse/tree/main/pkg/pulse),
on `nats.go` and its `jetstream` package. It is the SDK the CLI and `pulsed` itself use.

```sh
go get github.com/aurimasniekis/go-pulse/pkg/pulse
```

The module needs Go 1.27.

## Connect

```go
c, err := pulse.Connect("tls://r.events.example.com:4222",
	pulse.WithCredsFile("door-bot.creds"),
	pulse.WithSource("door-bot"))
if err != nil {
	log.Fatal(err)
}
defer c.Close() // drains: pending publishes and acks finish first
```

| Option | Effect |
|---|---|
| `WithCredsFile(path)` / `WithCreds(b)` | The client's `.creds` (required). The client ID inside sets the inbox prefix `_INBOX_<client-id>`. |
| `WithSource(name)` | `ce-source` for published events; also the connection name unless `WithName` is set. |
| `WithName(name)` | NATS connection name, shown on the client's page in the dashboard. |
| `WithCAFile(path)` / `WithCA(pem)` | Trust an extra CA, added to the system roots. Needed only while 4222 still serves the internal bootstrap certificate. |
| `WithStream(name)` | Default stream for subscriptions (`EVENTS`). |
| `WithNATSOptions(opts...)` | Extra `nats.go` options, e.g. `nats.DisconnectErrHandler`. |

Connections reconnect forever, once a second. `c.Conn()` returns the `*nats.Conn` and `c.JetStream()` the
`jetstream.JetStream` for anything the SDK does not wrap; `c.ClientID()` returns the client ID.

## Publish

```go
ack, err := c.Publish(ctx, "evt.home.door.opened", "home.door.opened.v1", map[string]any{"door": "front"})
// ack.ID (the event ID), ack.Stream, ack.Sequence, ack.Duplicate
```

`data` may be a JSON-marshalable value (`application/json`), a `string` (`text/plain; charset=utf-8`), `[]byte`
(`application/octet-stream`), `json.RawMessage` or `nil`. Pass `""` as the type for an untyped event.

| Option | Effect |
|---|---|
| `WithID(id)` | Event ID / `Nats-Msg-Id` (default: a new ULID). Reuse it on retries: duplicates within 2 minutes are dropped. |
| `WithTime(t)` | `ce-time` (default: now). |
| `WithContentType(ct)` | Override the content type. |
| `WithEventSource(s)` | Override `ce-source` for this event. |
| `WithHeader(k, v)` | Add an extra header (repeatable). |
| `WithBlob(ref)` | Attach a blob reference from `PutBlob`. |

`Publish` validates the subject before sending; it returns an error wrapping `envelope.ErrSubject` for a bad one.

## Subscribe

```go
type Door struct {
	Door string `json:"door"`
}

sub, err := c.Subscribe(ctx, "evt.home.door.>", pulse.Handle(func(ctx context.Context, e pulse.Event, d Door) error {
	log.Printf("%d %s %s door=%s", e.Sequence, e.StreamTime.Format(time.RFC3339), e.Type, d.Door)
	return nil
}), pulse.Since(time.Now().Add(-24*time.Hour)))
if err != nil {
	log.Fatal(err)
}
defer sub.Stop()
```

A `Handler` is `func(ctx context.Context, e pulse.Event) error`. `pulse.Handle[T]` decodes the JSON payload into `T`
first. The filter must be under `evt.>` when subscribing to `EVENTS`.

| Option | Effect |
|---|---|
| (none) | Deliver everything matching the filter from the start of the stream. |
| `Since(t)` | Replay from a stream timestamp. |
| `FromSeq(n)` | Replay from a stream sequence. |
| `OnlyNew()` | Only events published after subscribing. |
| `Durable(name)` | A durable consumer `<client-id>_<name>` (needs a `durable` grant). |
| `AckWait(d)` | Durable only: time before an unacknowledged event is redelivered (default 30 s). |
| `MaxDeliver(n)` | Durable only: limit redeliveries (default unlimited). |
| `OnError(fn)` | Receives handler errors, decode failures and consumer errors. Default: ignored. |
| `StateKeys(keys...)` | Pin the public keys that verify state change events (`evt.pulse.state.>`). Every subscription verifies them; without keys they are dropped and `ErrStateKeysMissing` is reported once to `OnError`. Pin the new key before pulsed rotates (rotation keeps the old keys listed), or events signed with it are terminated and reported to OnError as ErrStateUnverified (wrapping statesig.ErrUnknownKey). |
| `StateMaxDeliveries(n)` | Durable: deliveries of a state change event whose keys cannot be obtained before it is terminated and reported as `ErrStateDropped` (default 10). |
| `StateKeysFunc(fn)` | Keys from a function (for example `FetchStateKeys(ctx, nil, baseURL)`, which reads `GET /api/v1/state-keys` and needs no token); fetched at `Subscribe`, re-fetched only for an unknown key, at most once a minute. |
| `UnverifiedStateChanges()` | Opt out of verification, for tools that only inspect state change events. |
| `FromStream(name)` | Subscribe to another stream than the client's default (the grant must name it). |

**Without `Durable`**, the subscription is an ordered consumer: in order, no acknowledgements, recreated automatically
after a reconnect. Nothing is kept on the server when the tool stops; the next start replays from wherever you ask.

**With `Durable`**, the consumer and its position live on the server:

- a handler returning `nil` acknowledges the event;
- an error naks it for redelivery with a growing delay (1 s, 2 s, 4 s… up to 5 minutes);
- `pulse.Terminal(err)` (and decode failures from `Handle`) terminates it: no redelivery, reported to `OnError`;
- `Since`, `FromSeq` and `OnlyNew` only apply the first time the consumer is created. Later subscriptions resume
  from the stored position.

With `StateKeysFunc`, a state change event whose key cannot be obtained (the fetch keeps failing, or the key is not listed yet) is nak'd and reported to `OnError` on each delivery. That is bounded for every durable: after `StateMaxDeliveries(n)` deliveries (default 10, about 8.5 minutes with the growing delay, enough for the one-minute key refresh and a pulsed restart) the event is terminated and reported once as `ErrStateDropped`, so a lasting key outage cannot park the server's `MaxAckPending` (1000) events and stall the ordinary events of the durable. `ErrStateDropped` also matches `ErrStateUnverified`; the nak reports before it match only `ErrStateUnverified`, so `errors.Is(err, ErrStateDropped)` tells a lost event from a retry. A lower `MaxDeliver` wins, read from the bound durable's server-side config (the final report still comes at its last delivery). The bound is not limited to mixed filters, since the filter you ask for may differ from the durable's real one. For a long key outage, raise it with `StateMaxDeliveries`. Terminated events are not redelivered; after fixing the key source, read them again with a new durable (`Since`/`FromSeq`).

`sub.Stop()` stops delivery at once; a durable keeps its position. An event delivered while `Stop` is in progress is
not acked, so the server redelivers it only after AckWait. `sub.Drain(ctx)` is the graceful alternative: it stops
requesting events, waits for those already delivered to be handled and acked, and returns once the subscription has
closed. If `ctx` ends first, `Drain` cancels the context passed to handlers and returns `ctx.Err()` without waiting;
events already buffered may still reach the handler, with that cancelled context, until `sub.Closed()` fires.
`sub.Closed()` is closed once the subscription has fully stopped, and `sub.Consumer()` returns the JetStream consumer
name.

## The Event

| Field | Content |
|---|---|
| `Subject`, `ID`, `Type`, `Source`, `Time`, `ContentType` | The envelope. `Type == ""` (or `e.Untyped()`) for untyped events. |
| `Data` | Payload bytes. |
| `Blob` | `*envelope.BlobRef` when the payload is in the object store. |
| `Extra` | Other headers (`nats.Header`). |
| `Stream`, `Sequence`, `StreamTime` | Where and when NATS stored it. |

## Transactional outbox

[`pkg/pulse/pulseoutbox`](https://github.com/aurimasniekis/go-pulse/tree/main/pkg/pulse/pulseoutbox) makes a client a
`natsoutbox.Conn` of [go-x natsoutbox](https://pkg.go.dev/github.com/aurimasniekis/go-x/natsoutbox), so an application
with a [transactional outbox](https://pkg.go.dev/github.com/aurimasniekis/go-x/outbox) can relay it to Pulse. It is a
module of its own, with its own versions:

```sh
go get github.com/aurimasniekis/go-pulse/pkg/pulse/pulseoutbox
```

```go
sw, err := natsoutbox.NewSwitch(func(ctx context.Context, s Settings) (natsoutbox.Conn, error) {
	return pulseoutbox.Connect(ctx, s.URL, pulse.WithCreds(s.Creds), pulse.WithSource("shop"))
})
```

`pulseoutbox.New(client)` wraps a client you already have. A message's subject, ID, type and payload become the
event's subject, ID, `ce-type` and data. The headers `content-type`, `ce-source` and `ce-time` set those envelope
fields; the [package documentation](https://pkg.go.dev/github.com/aurimasniekis/go-pulse/pkg/pulse/pulseoutbox) lists
the rest of the mapping and which errors are permanent. Keep in mind:

- De-duplication lasts 2 minutes. A later relay retry can store the event again, so consumers must tolerate repeats.
- Without a `ce-time` header the event time is the time of the publish, not of the enqueue.
- A publish the client has no grant for shows up as a timeout and is retried.

## Request/reply

```go
reply, err := c.Request(ctx, "svc.weather.now", []byte(`{"city":"Vilnius"}`))   // needs a request grant
```

Serving requests needs a `reply` grant on the subject. The responder answers only clients that hold a matching `request` or `publish` grant; use the plain connection:

```go
_, err := c.Conn().Subscribe("svc.weather.now", func(m *nats.Msg) { _ = m.Respond([]byte(`{"temp":7}`)) })
```

The HTTP request bridge (`POST /api/v1/request/{subject}`) reaches the same services. The Python and TypeScript SDKs have `respond` for the same job.

## Blobs

```go
ref, err := c.PutBlob(ctx, f, ".jpg")            // needs a blobs grant; unique name, size, SHA-256
_, err = c.Publish(ctx, "evt.home.camera.snapshot", "home.camera.snapshot.v1", nil, pulse.WithBlob(*ref))
data, err := c.GetBlob(ctx, *e.Blob)             // checks the SHA-256
```

## Alerts as events

`pulsed` publishes alert transitions on `_sys.alert.<rule>` as core NATS messages (not stored). With a `subscribe`
grant on `_sys.alert.>`:

```go
_, err := c.Conn().Subscribe("_sys.alert.>", func(m *nats.Msg) {
	e := envelope.Decode(m.Subject, m.Header, m.Data) // ce-type pulse.alert.firing.v1 or pulse.alert.resolved.v1
	log.Printf("%s %s", e.Type, e.Data)
})
```

See [Monitoring and alerts](/operators/monitoring) for the payload.
