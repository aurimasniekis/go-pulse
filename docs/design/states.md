# Design: States

> **Status:** proposed (design for review, 2026-11-30). Nothing here is implemented.
> **Target:** v0.1.8. **Repositories:** go-pulse (server, UI, docs) and terraform-provider-pulse (resource `pulse_state`).
> **Decision needed:** ADR-0043 (§9.1) is a **security-relevant change** (unauthenticated reads on the public listener)
> and needs the operator's acceptance before the public read path is merged.

## 1. Problem

An operator publishes `evt.car.driving.started` and `evt.car.driving.stopped` from a phone through the HTTP API. They
want to answer "am I driving right now?" with one plain `GET`, either for anyone (public) or for holders of a token
(protected).

Today there is no last-value read over HTTP: `GET /api/v1/events` replays oldest first, tokens and clients are denied
`$KV.>`, and filtered direct get exists only for NATS clients. Even with direct get, the reader would have to know which
of two subjects is newer and interpret the payload itself.

A **state** is a small named value that pulsed derives from events: rules decide when an event *sets* or *clears* it,
an expression maps the event to the value, and pulsed serves the current value over HTTP.

### Goals

- Define a state from 1–8 subject filters plus expr-lang rules over the event (subject, type, headers, parsed JSON
  payload, times).
- Keep the value current with bounded latency (≤ 1 s after the event is stored, in normal operation) and exactly once
  across restarts.
- Read it with `GET /api/v1/states/{name}`: public (no token) or protected (token with a new `state` grant).
- Manage it from the admin API, the dashboard (with a dry run against real events) and Terraform (`pulse_state`).
- Audit every definition change; never let an expression or a public read endanger the rest of pulsed.

### Non-goals (v0.1.8)

- Computed aggregates (counters over windows, joins of several states). Alerts and rollups cover counting.
- Writing a state over the public API. A state changes only through events, TTL or an operator reset.
- A NATS read path or KV mirror for SDKs, SSE watch, CLI command (follow-ups, §6.5).
- A transition history beyond the audit log and change notifications (follow-up).

## 2. Naming: state names are not subjects

The example `svc.car.driving.state` mixes three things: `svc.` is the request/reply namespace (docs and tests use
`svc.weather.now` with `request`/`reply` grants), `.state` repeats the kind, and a subject suggests that NATS clients
could publish or subscribe to it, which they cannot.

**Decision:** a state has a **name**, not a subject.

- Grammar: 1–4 dot-separated tokens, each `[a-z0-9_-]+`, at most 128 bytes:
  `^[a-z0-9_-]+(\.[a-z0-9_-]+){0,3}$`. Examples: `car.driving`, `home.door.front`, `office-occupied`.
- Names starting with `pulse.` are reserved for future built-in states.
- The operator's example becomes **`car.driving`**; its URL is `/api/v1/states/car.driving`.
- Because names use the subject token alphabet, they map one to one onto subject tokens where a subject is needed (the
  change notification `_sys.state.car.driving`, §5.6) and onto grant patterns with NATS wildcards (`car.*`, `>`, §6.2),
  reusing the matcher in `internal/natsauth`.
- Names are unique. Renaming is allowed (the ID is stable) but changes the URL, so the UI warns; Terraform treats a
  rename as an in-place update.

## 3. Data model (SQLite, ADR-0024)

Definitions, current values and the engine checkpoint are pulsed-owned state, so they live in SQLite, like rollups
(checkpoint and data in one transaction) and alerts (definitions and live state). **No deviation from ADR-0024:**

- A JetStream KV bucket would need its own grants (tokens and clients are denied `$KV.>`), would be a second home for
  pulsed state, and could not commit the value and the consumer checkpoint atomically.
- Values are small (≤ 4 KiB) and few (≤ 100 states); they are backed up with `pulse.db`.
- Events are not copied into SQLite: only the mapped value and a reference (sequence, subject, event ID) to the event
  that produced it.

Migration `0011_states.sql` (sketch):

```sql
CREATE TABLE states (
  id            TEXT PRIMARY KEY,              -- lowercase ULID
  name          TEXT NOT NULL UNIQUE,          -- §2 grammar
  description   TEXT NOT NULL DEFAULT '',
  filters       TEXT NOT NULL,                 -- JSON array, 1..8 subject filters under evt.>
  set_expr      TEXT NOT NULL,                 -- expr-lang, bool
  clear_expr    TEXT NOT NULL DEFAULT '',      -- expr-lang, bool; '' = never cleared by events
  value_expr    TEXT NOT NULL DEFAULT '',      -- expr-lang, any JSON value; '' = null
  initial       TEXT NOT NULL DEFAULT 'null',  -- JSON value reported while cleared
  ttl_seconds   INTEGER NOT NULL DEFAULT 0,    -- 0 = no auto-clear
  visibility    TEXT NOT NULL DEFAULT 'protected' CHECK (visibility IN ('protected', 'public')),
  public_times  INTEGER NOT NULL DEFAULT 0,    -- public responses include timestamps (§6.4)
  backfill      TEXT NOT NULL DEFAULT 'last' CHECK (backfill IN ('last', 'none')),
  enabled       INTEGER NOT NULL DEFAULT 1,
  version       INTEGER NOT NULL DEFAULT 1,    -- optimistic concurrency, like clients
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);

CREATE TABLE state_values (
  state_id        TEXT PRIMARY KEY REFERENCES states(id) ON DELETE CASCADE,
  active          INTEGER NOT NULL,            -- set (1) or cleared (0)
  value           TEXT NOT NULL,               -- JSON, <= 4 KiB; the initial value while cleared
  since           INTEGER,                     -- ms, stream time of the last set/cleared transition
  changed_at      INTEGER,                     -- ms, stream time of the last value change
  expires_at      INTEGER,                     -- ms, stream time + TTL while set; NULL otherwise
  source_seq      INTEGER,                     -- EVENTS sequence of the event that last changed it
  source_subject  TEXT,
  source_event_id TEXT,
  matched         INTEGER NOT NULL DEFAULT 0,  -- events evaluated
  errors          INTEGER NOT NULL DEFAULT 0,  -- evaluation errors
  last_error      TEXT,                        -- <= 256 bytes, never payload contents
  last_error_at   INTEGER
);

CREATE TABLE state_engine (                    -- one row: the shared consumer's checkpoint
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  last_seq   INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
```

No retention job is needed: rows go with their state. `last_error` holds the expr-lang message with runtime values
stripped (it may quote the expression, never the payload).

## 4. Definition

| Field | Type | Default | Notes |
|---|---|---|---|
| `name` | string | — | §2. |
| `description` | string | `""` | ≤ 512 bytes. |
| `filters` | list of subject filters | — | 1–8, each valid for `envelope.ValidateFilter` and inside `evt.>` (other streams: Q5). |
| `set` | expr-lang, bool | — | Required. True → the state becomes (or stays) set. |
| `clear` | expr-lang, bool | `""` | True → the state becomes cleared. Empty: only TTL or a reset clears it. |
| `value` | expr-lang, any | `""` | Evaluated when `set` is true; the result is the value. Empty → `null`. |
| `initial` | JSON | `null` | The value while cleared or never set. ≤ 4 KiB. |
| `ttl_seconds` | int | 0 | 0, or 10 s … 30 d. A set state clears itself TTL after the last `set` event. |
| `visibility` | `protected` \| `public` | `protected` | `public` needs `PULSE_STATES_PUBLIC=true` on the server (§6.3). |
| `public_times` | bool | false | Public responses include `since`/`changed_at`/`expires_at` (§6.4). |
| `backfill` | `last` \| `none` | `last` | What happens on create and on filter or rule changes (§5.4). |
| `enabled` | bool | true | Disabled: events are ignored, the value is kept, reads answer with `enabled: false`. |

### 4.1 Semantics per matching event

For each event whose subject matches one of the state's filters, in stream order:

1. Evaluate `clear`. If true: the state becomes **cleared**, value = `initial`, no expiry. Done.
2. Otherwise evaluate `set`. If true: evaluate `value`; the state becomes **set** with that value. `since` changes only
   on a cleared → set transition, `changed_at` when the value changes, and `expires_at` = event stream time + TTL.
3. Otherwise: no change.

**Clear wins** when both are true: for a public state the safe failure is "not set". An evaluation error in any of the
expressions leaves the state unchanged and is counted (§5.5); it never blocks later events.

Times are **stream times** (when NATS stored the event), so replay after a crash or a backfill produces exactly the
result of live processing. For the same reason the environment has no wall clock (`now()` is disabled, §5.3).

### 4.2 The example

```hcl
resource "pulse_state" "car_driving" {
  name        = "car.driving"
  description = "Is the car moving? From the phone's CarPlay automation."
  filters     = ["evt.car.driving.started", "evt.car.driving.stopped"]
  set         = "subject == 'evt.car.driving.started'"
  clear       = "subject == 'evt.car.driving.stopped'"
  value       = "{'driving': true, 'trip': payload?.trip ?? ''}"
  initial     = jsonencode({ driving = false })
  ttl_seconds = 21600 # 6 h: a lost "stopped" event cannot leave it set forever
  visibility  = "public"
}
```

```
$ curl -s https://events.example.com/api/v1/states/car.driving
{"name":"car.driving","active":true,"value":{"driving":true,"trip":""},"enabled":true}
$ curl -s https://events.example.com/api/v1/states/car.driving/value
{"driving":true,"trip":""}
```

`value` deliberately copies chosen fields: a public state should never return `payload` wholesale (§6.4).

## 5. Evaluation engine (`internal/states`)

### 5.1 One shared ordered consumer

| Option | Verdict |
|---|---|
| One durable consumer per state (outbound hooks' pattern) | Rejected: `EVENTS` has `max_consumers 256` (fixed at creation), shared with hooks, client durables and tails; 100 states would take 100 consumers and goroutines. |
| **One ordered consumer for all states, checkpoint in SQLite (rollups' pattern)** | **Chosen:** one consumer, one checkpoint, atomic commit of values and checkpoint, deterministic replay. |
| Direct get on every read | Rejected: rules would run on every public GET (a DoS lever), and TTL or "set by an older event" would be ill-defined. |

The engine runs one `jetstream.OrderedConsumer` on `EVENTS` (full messages, not headers-only) with `FilterSubjects` =
**the cover** of all enabled states' filters, resuming from `state_engine.last_seq + 1`.

**Filter cover.** NATS refuses overlapping filter subjects in one consumer. `coverFilters(filters) []string` (pure,
table-tested) drops filters subsumed by another; while two filters overlap without one containing the other (e.g.
`evt.car.*.started` and `evt.car.driving.*`), it replaces both with their longest common literal prefix plus `>`
(`evt.car.>`). The cover may deliver more than a state wants, so the engine matches each message against every state's
own filters before evaluating. A cover that degenerates to `evt.>` is logged and shown on the States page (the engine
then reads every event in full).

**Reconfiguration.** Creating, deleting, enabling or changing the filters of a state recomputes the cover; when it
changes, the engine flushes, stops the consumer and restarts it from the checkpoint with the new cover. Rule-only
changes apply from the next event (plus backfill, §5.4).

### 5.2 Ordering, exactly once, latency

- Messages are processed one at a time in stream order; for each message the matching states are evaluated in name
  order.
- Changes accumulate in a window **committed every 250 ms or 200 messages**, whichever comes first: one SQLite write
  transaction updates the changed `state_values` rows and `state_engine.last_seq` (the last processed sequence,
  including messages that changed nothing). This is "ack after commit" for an ordered consumer: there are no acks; the
  checkpoint is the ack, and it commits atomically with the effects.
- After the commit the readers' in-memory snapshot is swapped and change notifications are published (§5.6). Readers
  never see uncommitted values.
- A crash re-processes at most one window from the old checkpoint. Evaluation is deterministic (stream times, no wall
  clock, no randomness), so the result is identical; only notifications may repeat.
- No network I/O inside the transaction (PL-DB-004): notifications go out after the commit.

### 5.3 expr-lang sandbox

Library: `github.com/expr-lang/expr` (MIT; v1.18.1 at the time of writing), a new dependency covered by govulncheck
and Renovate like the others. It compiles to a bytecode VM with no I/O, no access beyond the environment it is given,
and **no unbounded loops**: iteration exists only over finite collections (`all`, `any`, `filter`, `map`, `reduce`, …)
and ranges, which the VM's memory budget bounds.

**Environment** (a Go struct of maps and primitives, so expressions are type-checked when the state is defined; no
methods):

| Name | Type | Meaning |
|---|---|---|
| `subject` | string | Event subject. |
| `tokens` | []string | The subject split on `.` (`tokens[3] == 'started'`). |
| `type` | string | `ce-type`; `""` when untyped. |
| `source`, `id` | string | `ce-source`, `Nats-Msg-Id`. |
| `headers` | map[string]string | First value of every header, as stored. |
| `content_type` | string | `content-type` header. |
| `payload` | any | Parsed JSON when the payload is ≤ 64 KiB and valid JSON (any content type); otherwise `nil`. |
| `text` | string | The payload as text when ≤ 64 KiB and valid UTF-8; otherwise `""`. |
| `size` | int | Payload bytes. |
| `time` | time | Stream time. |
| `ce_time` | time or nil | Parsed `ce-time`. |
| `seq` | int | Stream sequence. |
| `state` | {active, value, since} | The state before this event (toggles, counters). |

**Limits and policy** (enforced in `internal/states/expr`, each with a test):

| Limit | Value | How |
|---|---|---|
| Source length | 2 KiB per expression | validation |
| AST nodes | 256 per expression | `expr.MaxNodes(256)` (library default 10 000) |
| VM memory budget | 65 536 units per run | `vm.VM{MemoryBudget: …}`, one VM per engine (library default 1 000 000) |
| Result type | `set`/`clear` bool (`expr.AsBool()`); `value` any JSON value | compile option, JSON conversion |
| Value | ≤ 4 KiB as JSON, string map keys, depth ≤ 8 | after evaluation; else an evaluation error |
| Payload parsing | ≤ 64 KiB, JSON depth ≤ 32 | before evaluation; larger payloads give `payload == nil` |
| Disabled builtins | `now` (determinism), `repeat` (amplification) | `expr.DisableBuiltin(…)` |
| Custom functions | none | — |
| Regular expressions | literal patterns only (compiled at definition time); patterns from data are refused | AST patch visitor; Go RE2 is linear-time |
| Slow evaluation | > 25 ms logs a warning and counts `pulse_state_eval_slow_total` | wall clock around `Run` |

expr-lang has no preemption, so there is no hard timeout: the bound comes from the inputs. A program of at most 256
nodes over an environment of at most 64 KiB, under a memory budget, finishes in bounded time; a fuzz test with
adversarial payloads and expressions asserts < 50 ms per evaluation. The implementor confirms the options against the
pinned version; a library change that loosens them fails that test.

**Validation at definition time:** all three expressions are compiled against the environment type; errors return
422 with the compiler message. The admin API also offers a dry run (§7).

### 5.4 Backfill on create and change

With `backfill: last` (default), creating or enabling a state, or changing its filters or rules, re-derives its value
from history instead of waiting for the next event:

1. The engine pauses its loop (flushing the current window) and reads checkpoint `C`.
2. `jetstreamext.GetLastMsgsFor(ctx, js, "EVENTS", filters, jetstreamext.GetLastMsgsUpToSeq(C))` (orbit.go, already a
   dependency; batched direct get) returns the **last message of each subject** matching the state's filters, up to
   `C`. At most 1 000 subjects; beyond that the backfill stops, the state starts from `initial` and the UI says why.
3. The engine resets the state to `initial`, evaluates those messages in sequence order, commits the result (one
   transaction; the checkpoint does not move) and resumes the consumer at `C + 1`.

This is exact for the intended pattern (distinct subjects for set and clear: the newest decides) and an approximation
when several events on the same subject matter (e.g. a toggle on one subject); `backfill: none` starts from `initial`.
TTL applies to the backfilled event's stream time, so a state whose last `set` is older than its TTL comes out cleared.
An operator can also trigger a backfill from the admin API (§7).

### 5.5 Restart, failures, limits

- **Start:** load definitions and values, start the consumer at `last_seq + 1`. Without a `state_engine` row (first
  start), start after the stream's last sequence; per-state backfill provides history.
- **Checkpoint ahead of the stream** (restore of an older `EVENTS`, or a new stream): warn, set the checkpoint to the
  stream's last sequence and backfill every enabled state.
- **Checkpoint behind the first sequence** (old events discarded by `max_bytes`): continue from the first available
  sequence; values are kept.
- **NATS down:** reads keep serving the committed values; the consumer restarts like rollup workers do.
- **TTL sweeper:** once a second, clears set states whose `expires_at` has passed (NATS and pulsed share the host
  clock), through the normal commit path (own transaction, checkpoint unchanged), and notifies. Reads also apply
  expiry on the fly, so a late sweep is never visible. After downtime, the first sweep clears what expired meanwhile.
- **Evaluation errors** increment `errors` and set `last_error`; the event is skipped for that state only. After 10
  consecutive errors the state shows a warning badge. It is never disabled automatically (Q7).
- **Limits:** at most **100 states** (`PULSE_STATES_MAX`, at most 1 000), 8 filters each, 4 KiB values. Memory stays
  well under 1 MiB, inside the PL-OPS-009 budget.
- **Lag:** `pulse_state_lag_messages` (stream last sequence − checkpoint, sampled at scrape) shows whether the engine
  keeps up; the expected rate is personal (tens of events per second).
- **Shutdown:** flush the window and stop within PL-OPS-010's 20 s.

### 5.6 Change notifications

After each commit that changes a state's `active` or `value`, pulsed publishes on **core NATS** in the APP account,
like alerts (ADR-0033). Nothing is stored in a stream, so there is no feedback loop through the engine:

```
subject:   _sys.state.<name>          e.g. _sys.state.car.driving
ce-type:   pulse.state.changed.v1
ce-source: pulsed
data:      {"name","active","value","since","changed_at","expires_at","cause":"event|ttl|reset|backfill","seq"}
```

Clients subscribe with a `subscribe` grant on `_sys.state.>` (or a narrower name). This makes `_sys.state.>` the second
grantable `_sys` prefix after `_sys.alert.>`; `internal/natsauth` and the provider's grant validation change
accordingly. Notifications are best effort (a crash between commit and publish can repeat or lose one), so readers
that must not miss a value read the HTTP API after (re)connecting.

Persisting changes into `EVENTS` (`evt.pulse.state.changed.<name>`, replayable) is Q4; if adopted, every cover must
exclude `evt.pulse.state.>` to avoid loops.

## 6. Read API (public listener)

### 6.1 Routes

Both are under `/api/v1`, so PL-EDGE-001's path allowlist does not change.

| Method | Path | Returns |
|---|---|---|
| GET | `/api/v1/states/{name}` | The state document below. |
| GET | `/api/v1/states/{name}/value` | Only the value as JSON (`true`, `{"driving":true}`), for Shortcuts, widgets and scripts. |

```jsonc
{
  "name": "car.driving",
  "active": true,
  "value": {"driving": true},
  "since": "2026-11-30T08:12:03.5Z",      // public reads: only with public_times
  "changed_at": "2026-11-30T08:12:03.5Z", // idem
  "expires_at": "2026-11-30T14:12:03.5Z", // idem; absent without TTL or while cleared
  "enabled": true
}
```

The public API never returns the source subject, event ID, sequence or errors; those are on the admin API.

### 6.2 Protected reads: grant action `state`

- New `natsauth.ActState = "state"`. Its `subject` is a **state-name pattern** with NATS wildcards (`car.driving`,
  `car.*`, `>`), matched with the existing matcher.
- Valid on **HTTP tokens only**. Client grants refuse it (NATS has no state read path yet), and the permission
  generator ignores it, so NATS permissions are unchanged.
- A protected read needs `Authorization: Bearer pulse_…` with a `state` grant matching the name. A missing or invalid
  token gets 401 and counts toward bans, as today. A valid token without a matching grant gets **404**, not 403, so a
  token learns nothing about states outside its grants.
- ADR-0042 stays as it is: a `state` grant disqualifies a token from `never_expires` (Q3).
- Dashboard users read values through the admin API (`states.read`, §7).

### 6.3 Public reads

- A state with `visibility: public` is readable **without a token**, and only while the server runs with
  **`PULSE_STATES_PUBLIC=true`** (default false). With the switch off, the admin API refuses `public` (422) and existing
  public states are served as protected. Two independent opt-ins (deployment and definition) mean an accidental
  exposure takes two mistakes.
- A token sent with a public read is still validated: an invalid token gets 401 and counts toward bans, so clients
  that always send one behave the same everywhere.
- **Indistinguishable misses:** without a token, "no such state", "protected state" and "public states switched off"
  return the same 404 problem (`state not found`), byte for byte and with equal work (one in-memory lookup). These 404s
  do **not** feed the ban detector (a widget polling a renamed state must not ban the owner's phone); they are counted
  in `pulse_state_reads_total{result="not_found"}`.
- **Rate limit:** unauthenticated state reads pass the listener's per-IP bucket (20 req/s, burst 40) *and* a
  dedicated per-IP bucket of **2 req/s, burst 10** (429 with `Retry-After`). Banned addresses get 403 from the ban
  middleware first, as on every public route.
- Reads never touch SQLite or NATS: they are answered from the engine's committed in-memory snapshot, so a flood of
  GETs cannot slow ingestion or the database.

### 6.4 Caching, headers, what leaks

Every state response sets:

- `Cache-Control: no-store` (already set for every public route) plus `CDN-Cache-Control: no-store` and
  `Cloudflare-CDN-Cache-Control: no-store`, so neither Cloudflare's cache nor a later cache rule stores a value (and
  serves a protected value to someone else).
- `Vary: Authorization`, `X-Content-Type-Options: nosniff`, `X-Robots-Tag: noindex`, `Content-Type: application/json`.
- `ETag` (hash of name, visibility, active, value and the exposed times); `If-None-Match` → 304, so polling is cheap.
  With nothing cached, Cloudflare passes conditional requests through to the origin.
- **No CORS** by default (Shortcuts, curl and server-side widgets do not need it); Q6.

**What a public state leaks:** whatever `value` returns, whether it is set, and when it changes: an observer who polls
learns transition times to within their polling interval even without `public_times`. For "driving" that is a
presence signal. The UI shows this warning when a state is made public and the docs say so. `public_times` (default
false) keeps exact timestamps out of public responses. A `value` expression that returns `payload` or `headers` as a
whole gets a lint warning (not an error) on a public state.

**Who can change a public value:** anyone who can publish to the state's subjects, including the holder of a
never-expiring publish-only token (ADR-0042). That is the intended data flow; a state is as trustworthy as its
least-trusted publisher (T-31). Rules can check `source` (e.g. `source == 'token:phone'`) to narrow it.

### 6.5 Follow-ups (not in v0.1.8)

- `GET /api/v1/states/{name}/watch`: SSE, protected only, counted against the tail session cap.
- A NATS read path (request/reply on `_sys.state.get.<name>` answered by pulsed) and SDK helpers
  (`c.State(ctx, "car.driving")`), with a client grant.
- `pulse state get <name>` in the CLI.
- A transition history (`state_history`, 90 days) and a chart on the state page.

## 7. Admin API, dashboard, audit

**Permissions** (`internal/rbac`): `states.read` (administrator, operator, auditor, viewer) and `states.write`
(administrator, operator), every operation mapped in `internal/api/permissions.go` (`TestEveryOperationHasARule`).

| Method | Path | Operation | Rule |
|---|---|---|---|
| GET | `/states` | list-states | states.read |
| POST | `/states` | create-state | states.write; **re-authentication** when public |
| GET | `/states/{id}` | get-state | states.read (definition, value, source seq/subject/event ID, error counters) |
| PUT | `/states/{id}` | update-state | states.write with `version`; **re-authentication** when the result is public or visibility changes |
| DELETE | `/states/{id}?confirm=<name>` | delete-state | states.write |
| POST | `/states/{id}/reset` | reset-state | states.write: clear to `initial` now |
| POST | `/states/{id}/backfill` | backfill-state | states.write: §5.4 on demand |
| POST | `/states/test` | test-state | states.read: dry-run an unsaved definition against a supplied sample event or the last ≤ 20 events matching its filters (direct get, under the explorer's budgets); returns per-event set/clear/value results and errors; no side effects, not audited |

Errors follow the existing conventions: 422 invalid (with the compiler message), 409 name taken, 412 version mismatch,
404. DTOs go into `api/admin.openapi.json` and the UI types are regenerated (`make api`).

**Audit** (PL-AUD-001): `state.create`, `state.update`, `state.delete`, `state.reset`, `state.backfill` with
`target = <id>` and details: name, visibility, `public_times`, filters, enabled, TTL and the **full expressions** (they
are not secrets, and an auditor needs to see what changed); for updates, the changed field names. Value changes caused
by events are data, not admin actions, and are not audited. Public reads are not audited either; they appear in the
access log and metrics.

**Dashboard** (new **States** page under Events):

- List: name, visibility badge, enabled, active, value (truncated JSON), changed at, matched/errors, warning badges for
  errors or a wide cover.
- Editor: filters, the three expressions in monospace with the environment reference beside them, initial value (JSON),
  TTL, visibility (public is disabled with a hint while `PULSE_STATES_PUBLIC` is off; choosing it shows the §6.4
  warning), backfill mode.
- **Test panel:** runs the dry run against the latest matching events and shows each outcome.
- Detail: current value, link to the source event in the explorer, last error, a copyable `curl` for the read URL (with
  a token placeholder for protected states), reset and backfill buttons.
- HTTP token form: the grant action list gains `state` with a "state name pattern" hint.

**Metrics** (bounded labels, no names): `pulse_states` (gauge by `visibility`), `pulse_state_events_total`,
`pulse_state_changes_total{cause}`, `pulse_state_eval_errors_total`, `pulse_state_eval_slow_total`,
`pulse_state_reads_total{access="public|token",result}`, `pulse_state_lag_messages`. The HTTP route label stays the
first path segments (ADR-0034).

## 8. Terraform: `pulse_state` (terraform-provider-pulse)

```hcl
resource "pulse_state" "x" {
  name         = "car.driving"           # required; in-place update (the URL changes)
  description  = ""                      # optional
  filters      = ["evt.car.driving.*"]   # required, 1..8, order kept
  set          = "..."                   # required
  clear        = ""                      # optional
  value        = ""                      # optional
  initial      = jsonencode(null)        # optional JSON string, semantic equality
  ttl_seconds  = 0
  visibility   = "protected"             # "protected" | "public"
  public_times = false
  backfill     = "last"                  # "last" | "none"
  enabled      = true
  # computed: id, read_path ("/api/v1/states/car.driving")
}
```

- Client methods in `internal/client/states.go`; CRUD through the admin API, reading `version` before each update.
  Import by ID. Delete sends `?confirm=<name>`.
- Plan-time validation mirrors the server's simple checks (name grammar, filter syntax, enums, ranges). Expressions are
  validated by the server at apply; the provider does not embed expr-lang.
- Making a state public needs recent authentication; personal access tokens count as recently authenticated
  (ADR-0038), so the provider can do it. The resource docs call a public state an exposure decision.
- An optional `pulse_state` **data source** (by name) returns the definition and current value.
- `pulse_http_token` grants accept the `state` action; `pulse_client` grant validation accepts `_sys.state.` subscribe
  subjects.
- Acceptance tests run against a pulsed built from the pinned go-pulse commit that contains the feature.

## 9. Security

### 9.1 ADR-0043 (to add to DECISIONS.md) — States with protected and public HTTP reads — **security-relevant change**

- **Status:** proposed (operator request, 2026-11-30); needs the operator's acceptance.
- **Context:** §1.
- **Decision:** §§3–8: definitions and values in SQLite; one ordered consumer with an atomic checkpoint; sandboxed
  expr-lang; token grant action `state` (HTTP tokens only); `_sys.state.>` grantable for subscribe; and
  **unauthenticated `GET /api/v1/states/{name}[/value]` for states marked public, only with `PULSE_STATES_PUBLIC=true`**.
- **What it weakens:** PL-ING-007 and docs/API.md ("every route needs `Authorization`") gain an exception for public
  state reads. G-1 holds (NATS permissions change only by the opt-in `_sys.state` subscribe grant). G-5 and G-6 hold
  (the route sits behind AOP and the real-IP rules). "No anonymous dashboard" is unaffected.
- **Alternatives:** protected reads only (the operator explicitly wants public reads); a separate hostname or a
  Cloudflare Worker for public states (more infrastructure, same exposure); a KV bucket through the WebSocket proxy
  (weakens the `$KV.>` deny for every client).
- **Consequences:** a public state discloses its value and its transition times to anyone, and is as trustworthy as its
  publishers. Mitigations: §6.3–6.4 and T-30..T-34.

### 9.2 GOAL.md additions (recorded by ADR-0043)

- §2 scope item "States: values derived from events by expr-lang rules, readable over HTTP"; states added to the list
  of pulsed-owned SQLite state in §1.
- §5 definition **State**: "a named value pulsed derives from events with set/clear rules, stored in SQLite and
  readable over HTTP; public or protected".
- New area **PL-STATE**: 001 definitions and naming; 002 SQLite storage; 003 engine (shared ordered consumer, atomic
  checkpoint, deterministic replay); 004 expression sandbox and limits; 005 backfill; 006 TTL; 007 protected read
  (`state` grant); 008 public read (double opt-in, identical 404s, rate limit, no-store); 009 change notifications on
  `_sys.state.<name>`; 010 admin API, permissions and audit; 011 dashboard page; 012 metrics.
- PL-ING-007 gets a note pointing to PL-STATE-008; PL-AUTH-006 / ADR-0007 note the second grantable `_sys` prefix.
- TEST_STRATEGY: PL-STATE needs U (sandbox limits, cover, semantics tables, fuzz) + I (embedded NATS: exactly once over
  crash and restart, backfill, TTL, reconfiguration; the read matrix with headers and identical 404s) + E (States page,
  token grant).

### 9.3 Threat model additions

| ID | Threat | Adversary | Controls | Residual risk |
|---|---|---|---|---|
| T-30 | A public state discloses personal activity (presence, routines) | ADV-1 | Double opt-in (`PULSE_STATES_PUBLIC` and per state), re-authentication to make public, explicit `value` mapping (null by default, lint for whole payloads), timestamps hidden by default, UI warning, audit of visibility changes | Anyone can poll the value and infer transition times. |
| T-31 | Forged events flip a state others rely on | ADV-3 (e.g. a leaked never-expiring publish token) | Narrow publish grants (ADR-0042), revocation, rules can check `source`/`type`, audit | A state is as trustworthy as its least-trusted publisher. |
| T-32 | Crafted payloads make expressions slow or memory-hungry | ADV-3 | Node limit, VM memory budget, payload parse cap 64 KiB and depth 32, no regex from data, `repeat` disabled, slow-evaluation metric, fuzz test | An inefficient definition written by the operator can be slow within those bounds. |
| T-33 | Enumeration and polling floods of `/api/v1/states` | ADV-1 | Identical 404s for missing, protected and switched-off, a 2 req/s per-IP bucket on top of the listener's, bans, in-memory reads, no names in metric labels | Names of public states are guessable; their values are public by design. |
| T-34 | A CDN caches a state and serves it to the wrong reader | ADV-1 | `Cache-Control`, `CDN-Cache-Control` and `Cloudflare-CDN-Cache-Control` `no-store`, `Vary: Authorization` | A Cloudflare rule that overrides origin headers ("cache everything" with an edge TTL) would still cache; the operator guide says so. |

## 10. Task breakdown

Tiers: **hard** = risky core (engine, security, ADR); **medium** = API, UI, docs; **light** = mechanical.

| # | Title | Tier | Repo | Depends on | Acceptance |
|---|---|---|---|---|---|
| S1 | ADR-0043 and GOAL / THREAT_MODEL / TEST_STRATEGY / PLAN updates | hard | go-pulse | operator answers (§11) | ADR-0043 labeled security-relevant, recording the operator's answers; PL-STATE-001..012 plus the scope and definition rows in GOAL; T-30..T-34 in THREAT_MODEL; PL-STATE obligations in TEST_STRATEGY; a PLAN §5 row; docs only. |
| S2 | `internal/states/expr`: sandboxed compile and evaluate | hard | go-pulse | — (parallel with S1) | expr-lang pinned in go.mod; typed environment per §5.3; MaxNodes, AsBool, disabled builtins, memory budget, literal-only regex, JSON conversion with size and depth caps; one test per limit; a fuzz target (run 30 s in CI) asserting < 50 ms per evaluation; govulncheck clean. |
| S3 | Migration 0011 and the definitions store | medium | go-pulse | S2 | Migration plus a `migrate_test` case; `states.Service` Create/Get/List/Update (version)/Delete/Reset with name grammar, reserved `pulse.`, filter validation, the 100-state limit and refusal of public while the switch is off; audit entries per §7; unit tests. |
| S4 | Engine: shared ordered consumer, cover, evaluation, atomic commit, TTL, notifications | hard | go-pulse | S2, S3 | `coverFilters` table tests (subsumption, partial overlap, the `evt.>` warning); embedded-NATS tests for the §4.1 semantics incl. clear-wins, a crash between window and commit replaying to identical values, restart resume, checkpoint ahead/behind the stream, reconfiguration on filter change, TTL by sweeper and on read, `_sys.state.<name>` published only after commit, metrics; `-race` and goleak clean; stops within 20 s. |
| S5 | Backfill via `GetLastMsgsFor` up to the checkpoint | hard | go-pulse | S4 | Create, enable and filter or rule changes backfill from the newest message per subject ≤ checkpoint, in sequence order, with no gap or double processing against the live consumer (test with concurrent publishes); TTL applied; the 1 000-subject cap reported; `backfill: none` honored; the admin-triggered path works. |
| S6 | Read API, `state` grant, `_sys.state.>` grant, `PULSE_STATES_PUBLIC` | hard | go-pulse | S3 (S4 for real values; a stub snapshot is enough to start) | `ActState` valid on tokens only, ignored by the generator (golden tests unchanged), refused on clients; `_sys.state.>` subscribe grantable; never-expiring scope still publish-only (test); both routes; config documented, default false; a read-matrix test (public/protected × no, invalid, valid-without-grant, valid token × switch on/off) gives 200/401/404 per §6.2–6.3 with byte-identical 404 bodies; §6.4 headers; ETag/304; the 2 req/s bucket; 401 feeds bans and 404 does not; public OpenAPI regenerated. |
| S7 | Admin API: CRUD, reset, backfill, dry run; permissions | medium | go-pulse | S3, S4, S5 | §7 operations with permissions and re-authentication mapped (`TestEveryOperationHasARule` passes); roles get states.read/write per §7 (roles test); dry run against supplied and latest events within the explorer budgets; admin OpenAPI and UI types regenerated; API tests incl. 409/412/422. |
| S8 | Dashboard States page and the `state` token grant | medium | go-pulse | S6, S7 | Page per §7 (list, editor, test panel, detail, reset, backfill), public gated by the server switch with the warning; the token form offers `state`; vitest; Playwright: create a state, publish the two events, see the value flip, read it through the public route. |
| S9 | Documentation and changelog | medium | go-pulse | S6, S7 (S8 for screenshots) | docs/API.md (public and admin); site: new `operators/states.md` (concepts, expression reference, the car example, privacy warning, Cloudflare caveat), `clients/http.md` (reading states), configuration reference (`PULSE_STATES_PUBLIC`, `PULSE_STATES_MAX`), security page, metrics reference; CHANGELOG under Unreleased; no requirement or ADR IDs in user-facing docs (ADR-0039). |
| S10 | Provider: client, `pulse_state` resource and data source | medium | terraform-provider-pulse | S7 merged; a pinned go-pulse commit | Schema per §8 with validators, JSON semantic equality for `initial`, import by ID, CRUD with version; acceptance tests against the pinned pulsed (create, rename, visibility and rule updates, import, delete); generated docs and example; CHANGELOG. |
| S11 | Provider: grant validation for `state` and `_sys.state.` | light | terraform-provider-pulse | S6 merged | `pulse_http_token` accepts action `state` (documented as a state name pattern); `pulse_client` accepts `_sys.state.` subscribe subjects; unit tests; one acceptance test with a `state` grant. |
| S12 | End-to-end check of the use case and release notes | light | go-pulse | S4–S9 | Scripted on the dev stack: a never-expiring publish-only token and a public `car.driving` state; POST started/stopped; GET shows `active` true/false within 1 s; the protected variant needs a `state` token; results recorded; v0.1.8 notes call out the security-relevant change. |

Order: S1 ∥ S2 → S3 → S4 → (S5 ∥ S6) → S7 → (S8 ∥ S9) → S12. Provider: S11 after S6, S10 after S7. S6 may start
after S3 with a stub snapshot. **S6's public path must not merge before ADR-0043 is accepted.**

Expensive to undo: the SQLite schema (forward-only migrations: get S3 right), the public URL and response document
(public API versioning, PL-API-005), and the grant action name `state` (stored in token rows). The rest is internal.

## 11. Open product questions (recommended defaults)

| # | Question | Recommended default |
|---|---|---|
| Q1 | Dotted names (`car.driving`) instead of subjects like `svc.car.driving.state`? | Yes: names, not subjects (§2). |
| Q2 | Public reads behind a server switch `PULSE_STATES_PUBLIC` (default off) plus a per-state flag? | Yes, double opt-in; the deployment turns the switch on. |
| Q3 | May a never-expiring token carry a narrow `state` read grant (a phone widget reading a protected state)? | No for v0.1.8 (ADR-0042 stays publish-only); use a public state or a token with an expiry. Revisit with its own ADR. |
| Q4 | Also persist state changes as events in `EVENTS` (`evt.pulse.state.changed.<name>`)? | No: core NATS `_sys.state.<name>` like alerts; revisit with a history table. |
| Q5 | Filters on user streams, not only `EVENTS`? | `EVENTS` only for v0.1.8 (one consumer); other streams later. |
| Q6 | CORS on public reads (browser widgets on other origins)? | Off; a per-state `cors` flag later if needed (`*`, GET only, no credentials). |
| Q7 | Disable a state automatically after many consecutive evaluation errors? | No: keep the last good value, show a badge, expose a metric that alert rules can use. |
| Q8 | Timestamps (`since`, `changed_at`, `expires_at`) in public responses? | Off by default (`public_times`), on per state. |
| Q9 | Limits: 100 states, 8 filters, 4 KiB values, 2 req/s per IP for public reads? | Yes. |
| Q10 | `set` and `clear` both true for one event? | Clear wins. |
| Q11 | A manual "set this value now" override besides reset? | Reset only for now; a manual value is a second, audited write path to add later. |
| Q12 | SSE watch, NATS read path or CLI in v0.1.8? | No: GET plus `_sys.state` notifications in v0.1.8; the rest as follow-ups (§6.5). |
| Q13 | Does v0.1.8 wait for the whole feature? | Release v0.1.8 when S1–S9 and S12 are done; the provider (S10, S11) releases right after against the tagged image. |
