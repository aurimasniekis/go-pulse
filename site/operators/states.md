# States

A **state** is a small, current value that pulsed derives from events: "is the car moving?", "how many rooms are in use?",
"doors opened in the last 10 minutes". You describe it once (which events matter and how they change the value);
pulsed keeps the value up to date, answers reads over HTTP, and announces every change. Events stay the source of truth:
a state is a view over `EVENTS`, and pulsed can rebuild it from there.

States are managed on the **States** page of the [dashboard](/guide/dashboard#states) or with the
[admin API](/reference/admin-api#states). Reading one needs only an HTTP token with a `state` grant (or, for a state
you mark public, nothing at all).

## A definition

| Field | Default | Meaning |
|---|---|---|
| `name` | — | 1 to 4 dot-separated tokens of `[a-z0-9_-]` (`car.driving`). The first token is never `pulse`. A state name is **not** a subject; it only appears in a state grant, a read URL and, below, in the change subject. |
| `description` | empty | Up to 512 bytes. |
| `filters` | — | 1 to 8 subject filters under `evt.` (never inside `evt.pulse.state.>`: states do not read other states). |
| `set` | `true` | Expression: when true the event sets the state. |
| `clear` | empty | Expression: when true the event clears the state. **Clear wins** over set. Empty means events never clear it (a TTL or a reset does). |
| `value` | empty (`null`) | Expression for the value while the state is set. |
| `initial` | `null` | The value reported while the state is cleared (up to 4 KiB of JSON). |
| `ttl_seconds` | `0` | `0`, or 10 s to 30 d: the state clears itself this long after the event that last set it. A lost "stopped" event cannot leave it set for ever. |
| `windows` | none | Up to 4 sliding windows (see below). |
| `visibility` | `protected` | `protected` or `public` (see [Reading a state](#reading-a-state)). |
| `public_times` | `false` | A public read includes `since`, `changed_at` and `expires_at`. |
| `change_events` | `true` | Store each change as an event in `EVENTS` (see [Change events](#change-events)). |
| `backfill` | `last` | How history seeds the value when the state is created or changed: `last`, `replay` or `none`. |
| `backfill_seconds` | `0` | With `replay`: how far back (60 s to 7 d); 0 means the longest window, or 24 h without windows. |
| `enabled` | `true` | A disabled state ignores events and keeps its value. |

A `PUT` replaces the whole definition: a body that omits `change_events` or `enabled` sets them back to `true`.

For every matching event, in stream order: windows are updated, then `clear` is evaluated (if true the state is
cleared and reports `initial`), otherwise `set` (if true `value` is evaluated and the state is set), otherwise nothing
changes. Times are the event's **stream time**, so a replay after a crash or a backfill gives exactly the result of live
processing. An expression that fails (an error, a limit) leaves the state unchanged, is counted in
`pulse_state_eval_errors_total` and never blocks later events.

Example: whether the car is moving, from two events, clearing itself after six hours:

```json
{
  "name": "car.driving",
  "filters": ["evt.car.driving.started", "evt.car.driving.stopped"],
  "set": "subject == 'evt.car.driving.started'",
  "clear": "subject == 'evt.car.driving.stopped'",
  "value": "{'driving': true, 'trip': payload?.trip ?? ''}",
  "initial": {"driving": false},
  "ttl_seconds": 21600
}
```

Copy the fields you want into `value` rather than returning `payload` whole, especially for a public state.

### Expressions

Expressions use [expr-lang](https://expr-lang.org/) in a sandbox: no I/O, no clock (`now()` is disabled) and no
unbounded loops. They see the event (`subject`, `tokens`, `type`, `source`, `id`, `headers`, `content_type`, `payload`
(parsed JSON up to 64 KiB, otherwise `nil`), `text`, `size`, `time`, `ce_time`, `seq`), the state before it (`state.active`,
`state.value`, `state.since`: counters and toggles), `trigger` (`'event'` or `'tick'`) and `window`. A definition is
compiled when you save it and refused with 422 and the compiler's message when it does not type-check.

Every evaluation is bounded: 2 KiB of source and 256 syntax-tree nodes per expression, a deterministic cost budget per
run (with a 40 ms backstop), a value of at most 4 KiB as JSON, only literal regular-expression patterns and an
allowlist of builtins. Runs that hit a limit count in `pulse_state_eval_aborted_total` and `pulse_state_eval_slow_total`
counts those over 25 ms.

#### Builtins

Only the builtins below can be called. Most behave as in [expr-lang](https://expr-lang.org/docs/language-definition);
the ones marked *changed* are bounded or deterministic replacements, *Pulse* ones exist only here, and *disabled* ones
are refused when the definition is saved (`unknown name`). Every call is charged against the cost budget by the size
of its input. Operators such as `matches`, `contains`, `in` and `..` are not builtins; `matches` takes only a
literal pattern.

<!-- builtins:start (checked against internal/states/expr by TestSiteBuiltinsTable) -->
| Builtins | Status | Notes |
|---|---|---|
| `all` `any` `none` `one` `filter` `map` `find` `findIndex` `findLast` `findLastIndex` `count` `sum` `groupBy` `sortBy` `reduce` | allowed | Iteration over arrays. |
| `len` `abs` `log2` `ceil` `floor` `round` `int` `float` `string` `max` `min` `mean` `median` | allowed | Size, conversion and numbers. |
| `trimPrefix` `trimSuffix` `upper` `lower` `split` `splitAfter` `join` `indexOf` `lastIndexOf` `hasPrefix` `hasSuffix` `toBase64` `fromBase64` | allowed | Strings. |
| `first` `last` `get` `take` `reverse` `concat` `flatten` `sort` `fromPairs` | allowed | Arrays and maps. |
| `duration` | allowed | Parses a Go duration string (`duration("5m")`). |
| `bitand` `bitor` `bitxor` `bitnand` `bitshl` `bitshr` `bitushr` `bitnot` | allowed | Bit operations on integers. |
| `trim` | changed | The cutset (second argument) must be a string literal. |
| `replace` | changed | The result is at most 256 KiB, else an evaluation error. |
| `toJSON` | changed | Compact JSON (expr-lang indents it), map keys sorted, at most 64 KiB. |
| `fromJSON` | changed | At most 64 KiB and depth 32, like payloads; larger or deeper input is an evaluation error. |
| `keys` `values` `toPairs` | changed | Ordered by sorted key, so the result is the same on every run. |
| `uniq` | changed | Linear time; scalar elements only (arrays and maps are refused); numbers compare by value. |
| `merge` | Pulse | `merge(map, map)`: a copy of the first map with the second's entries added (the second wins); at most 1 024 keys. Replaces expr-lang's `merge`. |
| `omit` | Pulse | `omit(map, key)`: a copy of the map without `key`. |
| `now` `date` `timezone` `repeat` `type` | disabled | `now` would break replays (use `time`, the event's stream time); `date` and `timezone` depend on the host's time zone database; `repeat` amplifies input; `type` is the event's `type` field, not a function. |
<!-- builtins:end -->

### Windows

A window is a sliding aggregate over the matching events of the last 1 minute to 7 days (a multiple of 60 s), kept as 60
buckets. Each has a name, a duration and optional `where` (bool), `value` (number) and `key` (string, for distinct)
expressions. Expressions read `window.<name>.count`, `.sum`, `.min`, `.max`, `.avg`, `.distinct` (up to 256 keys),
`.partial` and `.duration`. As events leave a window the value is re-evaluated at the bucket boundary (a **tick**, with
`trigger == 'tick'`), so an aggregate falls back without new events. Guard a reducer with `trigger == 'tick' ? prev : …`
so a tick does not apply an event's effect. A window rebuilt from history that is incomplete reports `partial` from
where its data starts.

### Backfill

Creating a state, enabling it, or changing its filters, expressions, initial value, TTL or backfill settings
re-derives its value from `EVENTS` instead of starting empty. `last` (default) uses the newest message of each matching
subject (at most 1 000 subjects; beyond that the state starts from `initial` and says why), `replay` replays every
matching event of `backfill_seconds` (use it for counters), `none` starts from `initial`. Windows are always rebuilt
from the stream (at most 200 000 messages or 60 s per catch-up, one at a time). Meanwhile the state keeps its previous
value and reads `backfilling`. You can also trigger one with `POST /states/{id}/backfill`.

## Reading a state

```sh
curl -fsS https://events.example.com/api/v1/states/car.driving -H "Authorization: Bearer $PULSE_TOKEN"
# {"name":"car.driving","active":true,"value":{"driving":true,"trip":""},"since":"…","changed_at":"…","enabled":true}
curl -fsS https://events.example.com/api/v1/states/car.driving/value -H "Authorization: Bearer $PULSE_TOKEN"
# {"driving":true,"trip":""}
```

A **protected** state needs an HTTP token with a `state` grant. A state marked **public** is served without a token,
but only while the server runs with `PULSE_STATES_PUBLIC=true` (the default is `false`; with it off, a public state is
served as protected). Creating a public state, editing one that is or stays public, or changing a state's visibility, needs recent authentication in the
dashboard. See [HTTP API](/clients/http#state-reads) for the exact answers and headers, and the
[security model](/security/) for what the endpoint does and does not reveal.

### The `state` grant

A `state` grant on an HTTP token names one state (`car.driving`) or a pattern with `*` (one token) and a final `>`
(the rest): `car.*`, `home.>`. It works like a publish grant, only for reads, and a token may hold several. It exists
on HTTP tokens only; clients refuse it, and it adds no NATS permission.

**Never-expiring tokens** may carry `state` grants as long as each is narrow: one state name, or a pattern without
`>` whose first token is a literal other than `pulse` (`car.driving`, `car.*`, `home.*.open`). Any mix of narrow publish grants and such `state` grants qualifies, including a token with only `state` grants, which suits a widget that only reads. Broad patterns
(`>`, `*`, `car.>`, `*.driving`) and every other action are refused with 422 naming the grant. Expiring tokens may
hold any pattern.

## Change events

Each commit that changes a state's `active` or `value` announces it twice, once per commit batch with the state's
latest value: several changes committed together give one announcement, not one each.

**A stored event in `EVENTS`** (for states with `change_events` on, the default): an ordinary event that normal
`subscribe` grants, outbound webhooks, the explorer, HTTP replay and backups see.

| | |
|---|---|
| Subject | `evt.pulse.state.changed.<name>`, for example `evt.pulse.state.changed.car.driving` |
| `ce-type` | `pulse.state.changed.v1` (a breaking change to the payload would be `v2`) |
| `ce-source` | `pulsed` |
| `Nats-Msg-Id` | `state-<state id>-<revision>` |
| Content type | `application/json` |
| Signature | `Pulse-State-Signature` (Ed25519, by pulsed) |

The payload:

```json
{"name":"car.driving","active":true,"value":{"driving":true},"since":"2026-12-01T08:00:00Z",
 "changed_at":"2026-12-01T08:00:00Z","expires_at":"2026-12-01T14:00:00Z","cause":"event","seq":1234,"revision":7}
```

`cause` is `event`, `tick`, `ttl`, `reset` or `backfill`. `seq` is the `EVENTS` sequence of the causing event and only
present for `event`. `expires_at` is absent without a TTL or while cleared. `revision` grows with every committed
change. The payload never contains the source event, only what `value` returned.

- **Rate:** at most one change event per state per second. Further changes inside the second are coalesced and the
  latest value is published when it ends (`revision` shows the gap). The limit does not apply while pulsed drains at shutdown, when queued changes are flushed at once. The `_sys.state.<name>` notification is not rate limited: it is sent after each commit with the latest value (several changes in one commit batch produce one notification; `revision` shows the gap), best effort. A busy state therefore produces at most 86 400
  change events a day. They count in `pulse_state_change_events_total{result}` and
  `pulse_state_change_events_coalesced_total`.
- **Delivery:** published after the commit and retried; after a restart or crash the latest value of every state
  whose last change is not recorded as published is published again, with the same `Nats-Msg-Id` and signature.
  The latest change always reaches `EVENTS`; a change overwritten inside a crash window can be missing. Do not use the
  stream as a ledger of every transition: read the state when you must not miss a value.
- **Reserved:** only pulsed publishes under `evt.pulse.state.>`. Clients have a fixed publish deny there, HTTP publish
  and the request bridge answer 403, and grants, hooks or state filters aimed at it are refused with 422.
- **Who reads them:** any client or token whose `subscribe` grants cover the subject (`evt.pulse.state.>`,
  `evt.pulse.state.changed.car.>`, or `evt.>`). This is independent of `visibility`: **a protected state's value is
  readable by everyone whose subscribe grants cover its change subject.** Set `change_events` to `false` for a state
  whose value must stay behind its `state` grant; the dashboard warns when a protected state publishes. Events already
  stored stay until retention removes them. Never-expiring tokens carry no `subscribe` grants and cannot read change
  events.

**A core NATS notification** on `_sys.state.<name>` (every state, not stored, best effort), with the same type and
payload. A `subscribe` grant on `_sys.state.>` (or one name) reads it; `_sys.state.` is subscribe-only.

### Verifying the signature

Both are signed so a reader can tell they came from pulsed. The signature covers the subject, the `Nats-Msg-Id` and
the body. The public keys are at `GET /api/v1/state-keys` (no token) and `GET /api/admin/v1/states/keys`; earlier keys
stay listed after a rotation. The Go, Python and TypeScript SDKs verify by default (Go: `pulse.StateKeys`, `pulse.StateKeysFunc`,
`pulse.FetchStateKeys`, `pulse.VerifyStateChange`); the [Go](/clients/go), [Python](/clients/python#state-change-events) and
[TypeScript](/clients/typescript#state-change-events) SDK pages have the details. A plain NATS client can verify with the
conformance vectors in [`sdk/conformance/statesig.json`](https://github.com/aurimasniekis/go-pulse/blob/main/sdk/conformance/statesig.json):
fixed test keys, signed messages that must verify, and tampered, forged, unsigned and malformed ones that must not (with the
error each gives). pulsed's outbound
webhooks skip state change messages that fail verification, the explorer and the live tail show `verified`, and
`pulse_state_events_unverified_total` with the `state_unverified` [alert](/operators/monitoring) report failures.

### Upgrading

Every existing subscriber, durable consumer or outbound webhook whose filter covers `evt.pulse.state.changed.*`
(for example `evt.>`) starts receiving these events once a state publishes them. A Go, Python or TypeScript SDK subscriber receives them only
once it is given the signing keys. To exclude them use a narrower filter, or set `change_events` to `false`.

## Limits and sizing

| Setting | Default | Limits |
|---|---|---|
| `PULSE_STATES_MAX` | 4096 | Number of states (1 to 16384). |
| `PULSE_STATES_MAX_WINDOWS` | min(1024, 4 × states) | Windows in total (0 to 4 × `PULSE_STATES_MAX`, at most 16384). |
| `PULSE_STATES_MAX_PROGRAM_BYTES` | 64MiB | Estimated size of all compiled expressions (1MiB to 4GiB). |
| `PULSE_STATES_PUBLIC` | `false` | Whether public states exist at all. |

Creating something beyond a limit is refused with 422 naming the setting. Lowering a limit deletes nothing; it blocks
growth and logs a warning at start. At the defaults the engine's worst-case memory is about 124 MiB (values and
snapshot 32 MiB, the expression budget 64 MiB, windows 28 MiB); the live estimates are `pulse_state_memory_bytes` and
`pulse_state_window_memory_bytes`. The [configuration reference](/reference/configuration#states) has the details,
including how the expression budget is estimated.

The dry run on the States page (`POST /states/test`) evaluates an unsaved definition against the newest matching events (the API also takes a sample `event`; at most 20) and stores, publishes and counts nothing. At most two dry runs run at once; another
gets 429 with `Retry-After`.

## Metrics

Bounded labels only, never a state name. See the [metrics reference](/reference/metrics) for the list; the useful
ones are `pulse_states`, `pulse_state_lag_messages` (how far the engine is behind), `pulse_state_eval_errors_total`,
`pulse_state_change_events_total` and `pulse_state_memory_bytes`.
