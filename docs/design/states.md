# Design: States

> **Status:** accepted design (2026-11-30). Revision 2 added reducers and time-windowed aggregates after the operator's
> clarification (§5.7); revision 3 records the operator's decisions on the open questions (§11): the recommended
> defaults, except **(A)** narrow `state` grants, also on never-expiring tokens (§6.2), **(B)** state changes also
> published as stored events in `EVENTS` (§5.6), and **(C)** a configurable state count, `PULSE_STATES_MAX` (default
> 4096), with rescaled totals (§5.5). States shipped in v0.1.9.
> **Target:** v0.1.9 (was v0.1.8; shipped in v0.1.9). **Repositories:** go-pulse (server, UI, docs) and terraform-provider-pulse (resource `pulse_state`).
> **Decision:** ADR-0043 in `docs/DECISIONS.md` (§9.1), a **security-relevant change** (unauthenticated reads on the
> public listener, never-expiring tokens with `state` grants, state values in `EVENTS`), accepted by the operator on
> 2026-11-30.

## 1. Problem

An operator publishes `evt.car.driving.started` and `evt.car.driving.stopped` from a phone through the HTTP API. They
want to answer "am I driving right now?" with one plain `GET`, either for anyone (public) or for holders of a token
(protected).

Today there is no last-value read over HTTP: `GET /api/v1/events` replays oldest first, tokens and clients are denied
`$KV.>`, and filtered direct get exists only for NATS clients. Even with direct get, the reader would have to know which
of two subjects is newer and interpret the payload itself.

The operator's clarification widens this: a state is not only a mapped event. It can be the last event, a counter
("how many spaces are active"), or a number computed from the events of the last X minutes, combined with arbitrary
logic, and such numbers must fall back as time passes without new events.

A **state** is a small named value that pulsed derives from events: rules decide when an event *sets* or *clears* it,
an expression computes the value from the event, the previous value (reducers) and **time-windowed aggregates**
(count, sum, min/max, distinct over the last X), and pulsed serves the current value over HTTP.

### Goals

- Define a state from 1–8 subject filters plus expr-lang rules over the event (subject, type, headers, parsed JSON
  payload, times), the previous value (`state`) and up to 4 sliding windows (`window`).
- Four shapes with one mechanism (§4.2): (a) last event → value; (b) reducers such as a clamped counter; (c) the
  count/sum/min/max/distinct of matching events in the last X (1 min … 7 d), decaying without new events; (d) any
  expr-lang logic combining them.
- Keep the value current with bounded latency (≤ 1 s after the event is stored, in normal operation) and exactly once
  across restarts.
- Read it with `GET /api/v1/states/{name}`: public (no token) or protected (token with a new `state` grant, limited
  to one name or a pattern).
- Announce every change twice: a core NATS notification `_sys.state.<name>` and a stored event
  `evt.pulse.state.changed.<name>` in `EVENTS` that ordinary subscribers, hooks and replays can read (§5.6).
- Manage it from the admin API, the dashboard (with a dry run against real events) and Terraform (`pulse_state`).
- Audit every definition change; never let an expression or a public read endanger the rest of pulsed.

### Non-goals (v0.1.8)

- Joins of several states (a state reading another state's value). Each state sees only its own events, value and
  windows; a follow-up can add read-only access to other states once ordering between them is defined.
- Exact sliding windows: windows are bucketed (60 buckets each), so the trailing edge is precise to 1/60 of the
  window (§5.7.1).
- Writing a state over the public API. A state changes only through events, TTL or an operator reset.
- A NATS read path or KV mirror for SDKs, SSE watch, CLI command (follow-ups, §6.5).
- A transition history beyond the audit log, the change notifications and the change events stored in `EVENTS`
  (follow-up).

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
  change notification `_sys.state.car.driving` and the change event `evt.pulse.state.changed.car.driving`, §5.6) and onto grant patterns with NATS wildcards (`car.*`, `>`, §6.2),
  reusing the matcher in `internal/natsauth`.
- Names are unique. Renaming is allowed (the ID is stable) but changes the URL, so the UI warns; Terraform treats a
  rename as an in-place update.

## 3. Data model (SQLite, ADR-0024)

Definitions, current values and the engine checkpoint are pulsed-owned state, so they live in SQLite, like rollups
(checkpoint and data in one transaction) and alerts (definitions and live state). **No deviation from ADR-0024:**

- A JetStream KV bucket would need its own grants (tokens and clients are denied `$KV.>`), would be a second home for
  pulsed state, and could not commit the value and the consumer checkpoint atomically.
- Values are small (≤ 4 KiB) and bounded in number (`PULSE_STATES_MAX`, 4096 by default, §5.5); they are backed up
  with `pulse.db`.
- Events are not copied into SQLite: only the mapped value, a reference (sequence, subject, event ID) to the event
  that produced it, and **window buckets** (fixed-size aggregates, §5.7) — the same pattern as `rollup_1m`, which
  also keeps per-minute counts in SQLite committed atomically with the checkpoint.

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
  windows       TEXT NOT NULL DEFAULT '[]',    -- JSON array of window definitions (§5.7), 0..4
  backfill      TEXT NOT NULL DEFAULT 'last' CHECK (backfill IN ('last', 'replay', 'none')),
  backfill_seconds INTEGER NOT NULL DEFAULT 0, -- replay range for backfill='replay' (60 s .. 7 d)
  change_events INTEGER NOT NULL DEFAULT 1,    -- publish changes to EVENTS (§5.6)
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
  last_error_at   INTEGER,
  revision        INTEGER NOT NULL DEFAULT 0,  -- +1 per committed change of active/value
  published_rev   INTEGER NOT NULL DEFAULT 0,  -- last revision published to EVENTS (§5.6)
  cause           TEXT NOT NULL DEFAULT ''     -- cause of the last change (§5.6); migration 0012, added by S4 so a
                                               -- change event republished after a restart carries it
);

CREATE TABLE state_engine (                    -- one row: the shared consumer's checkpoint
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  last_seq   INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

-- Window status, one row per (state, window). Rebuilt when the window's definition changes (§5.7.4).
CREATE TABLE state_windows (
  state_id    TEXT NOT NULL REFERENCES states(id) ON DELETE CASCADE,
  window      TEXT NOT NULL,                   -- window name, ^[a-z][a-z0-9_]{0,31}$
  def_hash    TEXT NOT NULL,                   -- sha256 of the window definition; a change triggers a rebuild
  width_ms    INTEGER NOT NULL,                -- bucket width = duration / 60
  complete_from INTEGER NOT NULL,              -- ms stream time from which buckets are complete (partial before);
                                               -- -1 = backfill pending (new or rebuilt window): partial, never
                                               -- "complete since the epoch" (§5.2)
  overflow    INTEGER NOT NULL DEFAULT 0,      -- distinct keys evicted (cap reached)
  PRIMARY KEY (state_id, window)
) STRICT, WITHOUT ROWID;

-- Incremental buckets, keyed by stream time: bucket = floor(stream_ms / width_ms).
CREATE TABLE state_window_buckets (
  state_id TEXT NOT NULL, window TEXT NOT NULL, bucket INTEGER NOT NULL,
  count INTEGER NOT NULL, sum REAL NOT NULL, min REAL, max REAL,
  PRIMARY KEY (state_id, window, bucket),
  FOREIGN KEY (state_id, window) REFERENCES state_windows(state_id, window) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Distinct keys with their last-seen stream time (only for windows with a `key` expression), <= 256 per window.
CREATE TABLE state_window_keys (
  state_id TEXT NOT NULL, window TEXT NOT NULL, key TEXT NOT NULL, last_seen INTEGER NOT NULL,
  PRIMARY KEY (state_id, window, key),
  FOREIGN KEY (state_id, window) REFERENCES state_windows(state_id, window) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
```

Buckets and keys that fell out of their window are deleted in the commit that moves past them, so each window holds
at most 61 bucket rows and 256 key rows: ≤ 1 024 windows (the default `PULSE_STATES_MAX_WINDOWS`, §5.5) × ~320 rows in
the worst case, about 28 MiB in SQLite and in RAM.

Migration `0014_state_backfills.sql` (S5) adds `state_backfills`, the pending backfill requests that commit with the
definition change that causes them, and `state_values.backfill_note`/`backfill_at`, the outcome of the last backfill
(§5.10).

No retention job is needed: rows go with their state, and expired buckets are pruned in the normal commit. `last_error` holds the expr-lang message with runtime values
stripped (it may quote the expression, never the payload).

## 4. Definition

| Field | Type | Default | Notes |
|---|---|---|---|
| `name` | string | — | §2. |
| `description` | string | `""` | ≤ 512 bytes. |
| `filters` | list of subject filters | — | 1–8, each valid for `envelope.ValidateFilter` and inside `evt.>` (other streams: Q5). A filter inside `evt.pulse.state.>` is refused; wider filters never see change events (§5.6). |
| `set` | expr-lang, bool | `true` | True → the state becomes (or stays) set. The default `true` suits reducers and aggregates. |
| `clear` | expr-lang, bool | `""` | True → the state becomes cleared. Empty: only TTL or a reset clears it. |
| `value` | expr-lang, any | `""` | Evaluated when `set` is true, and on window ticks while set (§4.1); the result is the value. Empty → `null`. |
| `windows` | list of windows | `[]` | 0–4 sliding windows (§5.7): `name`, `duration_seconds` (60 s … 7 d, a multiple of 60), optional `where` (bool), `value` (number), `key` (string, for distinct). |
| `initial` | JSON | `null` | The value while cleared or never set. ≤ 4 KiB. |
| `ttl_seconds` | int | 0 | 0, or 10 s … 30 d. A set state clears itself TTL after the last `set` event. |
| `visibility` | `protected` \| `public` | `protected` | `public` needs `PULSE_STATES_PUBLIC=true` on the server (§6.3). |
| `public_times` | bool | false | Public responses include `since`/`changed_at`/`expires_at` (§6.4). |
| `change_events` | bool | true | Publish each change as a stored event `evt.pulse.state.changed.<name>` in `EVENTS` (§5.6). Off keeps the value out of `EVENTS`; the core `_sys.state` notification is sent either way. |
| `backfill` | `last` \| `replay` \| `none` | `last` | What happens on create and on filter or rule changes (§5.4). `replay` suits reducers. Windows are always rebuilt from the stream (§5.7.4). |
| `backfill_seconds` | int | 0 | With `replay`: how far back (60 s … 7 d); 0 = the longest window, or 24 h without windows. |
| `enabled` | bool | true | Disabled: events are ignored, the value is kept, reads answer with `enabled: false`. |

### 4.1 Semantics per matching event

For each event whose subject matches one of the state's filters, in stream order:

0. Update every window (§5.7.2): if its `where` is true (or empty), add the event to the bucket of its stream time,
   with its `value` (sum/min/max) and `key` (distinct). So the windows seen below already include this event.
1. Evaluate `clear`. If true: the state becomes **cleared**, value = `initial`, no expiry. Done.
2. Otherwise evaluate `set`. If true: evaluate `value`; the state becomes **set** with that value. `since` changes only
   on a cleared → set transition, `changed_at` when the value changes, and `expires_at` = event stream time + TTL.
3. Otherwise: no change.

**Ticks** (only states with windows): when a window loses events because time passed (§5.7.3), a set state's `value`
is re-evaluated with `trigger == 'tick'`, empty event fields and `time` = the tick time. `set`, `clear` and the
windows' expressions do not run on ticks; a tick error keeps the value. A cleared state stays at `initial`.

**Clear wins** when both are true: for a public state the safe failure is "not set". An evaluation error in any of the
expressions leaves the state unchanged and is counted (§5.5); it never blocks later events.

Times are **stream times** (when NATS stored the event), so replay after a crash or a backfill produces exactly the
result of live processing. For the same reason the environment has no wall clock (`now()` is disabled, §5.3); ticks
pass their time explicitly as `time`, so a tick's result is a function of its time and the committed buckets only.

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

### 4.3 Shapes of value: last event, reducers, windows, logic

One mechanism covers all four; they differ only in which environment fields `value` reads (§5.3).

**(a) Last event → value.** No rules: every matching event replaces the value.

```hcl
resource "pulse_state" "phone_battery" {
  name    = "phone.battery"
  filters = ["evt.phone.battery"]
  value   = "{'level': payload?.level, 'charging': payload?.charging ?? false}"   # set defaults to true
}
```

**(b) Reducer: active spaces, +1 on start, −1 on stop, clamped at 0.** `state.value` is the value before this event.
`backfill = "replay"` rebuilds it from the last 7 days on create (a `last` backfill cannot reconstruct a counter).

```hcl
resource "pulse_state" "spaces_active" {
  name             = "spaces.active"
  filters          = ["evt.office.room.started", "evt.office.room.stopped"]
  value            = "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))"
  initial          = jsonencode(0)
  backfill         = "replay"
  backfill_seconds = 604800
}
```

A reducer that must count distinct things (a space that sends "started" twice should count once) uses a map instead:
`let s = state.value ?? {}; tokens[3] == 'started' ? merge(s, {(payload.space): true}) : omit(s, payload.space)` — the
4 KiB value cap bounds it, and `len(value)` is its count. (`merge`/`omit` are the two custom helpers, §5.3.)

**(c) Count of matching events in the last 10 minutes, decaying without new events.**

```hcl
resource "pulse_state" "door_opens_10m" {
  name    = "home.door.opens_10m"
  filters = ["evt.home.door.>"]
  window {
    name             = "opens"
    duration_seconds = 600
    where            = "payload?.state == 'open'"
  }
  value   = "window.opens.count"
  initial = jsonencode(0)
}
```

With no new events the value drops step by step as buckets of 10 s leave the window, and reaches 0 ten minutes after
the last open (§5.7.3). Sum, min, max, average and distinct come from the same window: with `value = "payload.watts"`
the window gives `window.x.sum`, `.min`, `.max`, `.avg`; with `key = "payload.space"` it gives `window.x.distinct`
(spaces seen in the last X).

**(d) Logic combining them.** The counter from (b), a window of starts in the last hour and spaces seen in the last
day, combined into one document:

```hcl
resource "pulse_state" "spaces" {
  name    = "spaces.summary"
  filters = ["evt.office.room.>"]
  window {
    name             = "starts_1h"
    duration_seconds = 3600
    where            = "tokens[3] == 'started'"
  }
  window {
    name             = "seen_1d"
    duration_seconds = 86400
    key              = "payload?.space"
  }
  value = <<-EOT
    let prev   = state.value?.active ?? 0;
    let active = trigger == 'tick' ? prev
               : max(0, prev + (tokens[3] == 'started' ? 1 : tokens[3] == 'stopped' ? -1 : 0));
    {
      'active':       active,
      'starts_1h':    window.starts_1h.count,
      'seen_today':   window.seen_1d.distinct,
      'busy':         active > 0 || window.starts_1h.count >= 5
    }
  EOT
  initial  = jsonencode({ active = 0, starts_1h = 0, seen_today = 0, busy = false })
  backfill = "replay"
}
```

The `trigger == 'tick' ? prev : …` guard is the rule for reducers inside windowed states: a tick must not apply an
event's effect. The dashboard's dry run (§7) shows tick results next to event results so mistakes are visible.

## 5. Evaluation engine (`internal/states`)

### 5.1 One shared ordered consumer

| Option | Verdict |
|---|---|
| One durable consumer per state (outbound hooks' pattern) | Rejected: `EVENTS` has `max_consumers 256` (fixed at creation), shared with hooks, client durables and tails; thousands of states (`PULSE_STATES_MAX`, 4096 by default) cannot each have one. |
| **One ordered consumer for all states, checkpoint in SQLite (rollups' pattern)** | **Chosen:** one consumer, one checkpoint, atomic commit of values and checkpoint, deterministic replay. |
| Direct get on every read | Rejected: rules would run on every public GET (a DoS lever), and TTL or "set by an older event" would be ill-defined. |

The engine runs one `jetstream.OrderedConsumer` on `EVENTS` (full messages, not headers-only) with `FilterSubjects` =
**the cover** of all enabled states' filters, resuming from `state_engine.last_seq + 1`.

**Filter cover.** NATS refuses overlapping filter subjects in one consumer. `coverFilters(filters) []string` (pure,
table-tested) drops filters subsumed by another; while two filters overlap without one containing the other (e.g.
`evt.car.*.started` and `evt.car.driving.*`), it replaces both with their longest common literal prefix plus `>`
(`evt.car.>`). The cover may deliver more than a state wants, so the engine matches each message against every state's
own filters before evaluating. A cover that degenerates to `evt.>` is logged and shown on the States page (the engine
then reads every event in full). Because up to `PULSE_STATES_MAX` × 8 filters feed it, the cover is also capped at
**256 filter subjects**: above that, `coverFilters` merges the filters sharing the longest literal prefix into
`<prefix>.>`, one level at a time, until it fits (at worst `evt.>`). Matching per state uses a subject trie keyed by
filter tokens, so evaluation cost grows with the states that match an event, not with the number of states.
Messages under `evt.pulse.state.>` (the engine's own change events, §5.6) are skipped before matching, whatever the
cover is.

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
- After the commit the readers' in-memory snapshot is swapped and change notifications and change events are published
  (§5.6). Readers never see uncommitted values.
- A crash re-processes at most one window from the old checkpoint. Evaluation is deterministic (stream times, no wall
  clock, no randomness), so the result is identical; only notifications may repeat.
- **Nothing commits around the pending window.** A tick (§5.7.3), a TTL sweep (§5.5) or a reset never writes while event
  effects are pending: it first flushes the pending window (changed values, bucket upserts and `last_seq`) in one
  transaction, and its own effects then commit in that same transaction or the next one, always with a checkpoint at or
  past every event they depend on. So no event can be replayed on top of values or buckets that already include it:
  a crash replays only events whose effects were never committed.
- **Ticks, TTL sweeps and resets wait until the engine has caught up.** The engine is *caught up* when the filtered
  consumer's `num_pending == 0` (nothing matching its filters is left to deliver), and that alone: the stream's
  `last_seq` is not compared, because other subjects keep publishing and would keep a busy bus from ever counting as
  caught up. While it lags (after a restart, a long backfill hand-over or a burst) no tick, TTL sweep or reset runs
  (a reset waits, after flushing the pending window first), and
  **engine time is the newest processed stream time**, not the wall clock; once caught up, engine time is
  `max(wall clock, newest processed stream time)` again and the deferred ticks run (§5.7.3). Reads still apply expiry
  on the fly, at **engine time** while the engine lags (and not at all before it has processed an event of the
  backlog): a backlog event can still renew a TTL the wall clock has passed, so a reader must never see a clear the
  engine will not commit. Once caught up, reads use the wall clock.
- No network I/O inside the transaction (PL-DB-004): notifications and change events go out after the commit.
- A non-finite number (NaN, ±Inf, or a sum that overflows to ±Inf) makes the bucket write return `ErrNonFinite` before any SQL; the engine treats it as an evaluation error for that state (counted in the metrics) and never fails the commit.
- `complete_from = -1` marks a new or rebuilt window whose backfill is pending: readers treat it as incomplete (`partial`), never as complete since the epoch; the catch-up (§5.7.4) replaces it.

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
| `state` | {active, value, since} | The state before this event or tick (reducers: toggles, counters). |
| `trigger` | string | `'event'` or `'tick'` (§4.1). On a tick every event field above is its zero value (`""`, `nil`, 0). |
| `window` | map of name → {count, sum, min, max, avg, distinct, partial, duration} | The state's windows at `time` (§5.7). `min`/`max`/`avg` are `nil` while empty or without a window `value`; `sum` equals `count` without one; `partial` is true while the window covers time from before its history was complete. |

`time` is the event's stream time, or the tick time on a tick. Window expressions (`where`, `value`, `key`) see the
same environment without `window` (no recursion) and with `trigger == 'event'`.

**Limits and policy** (enforced in `internal/states/expr`, each with a test):

| Limit | Value | How |
|---|---|---|
| Source length | 2 KiB per expression | validation |
| AST nodes | 256 per expression | `expr.MaxNodes(256)` (library default 10 000) |
| VM memory budget | 65 536 units per run | `vm.VM{MemoryBudget: …}`, one VM per engine (library default 1 000 000) |
| Result type | `set`/`clear` bool (`expr.AsBool()`); `value` any JSON value | compile option, JSON conversion |
| Value | ≤ 4 KiB as JSON, string map keys, depth ≤ 8 | after evaluation; else an evaluation error |
| Payload parsing | ≤ 64 KiB, JSON depth ≤ 32 | before evaluation; larger payloads give `payload == nil` |
| Builtin allowlist | Only the builtins in the package documentation's table can be called, each with its complexity, charge and determinism; all others are disabled by name (`now` determinism, `repeat` amplification, `date`/`timezone` host time zone database, and anything a library upgrade adds until it is classified) | `expr.DisableBuiltin(…)` for every library builtin outside `allowedBuiltins`; `TestBuiltinClassification` fails on an unclassified one |
| Custom functions | `merge(map, map)`, `omit(map, key)` for map reducers (`merge` replaces expr-lang's builtin of that name); both copy, at most 1 024 keys in and out, results bounded by the value cap. Bounded replacements of builtins with a hazard: `uniq` (hash set, linear; scalar elements), `keys`/`values`/`toPairs` (sorted by key, so deterministic), `toJSON` (compact, result ≤ 64 KiB, charged by output size), `fromJSON` (same 64 KiB / depth 32 caps as the payload; larger or deeper input is an error), `replace` (result ≤ 256 KiB) | `expr.Function` with typed signatures |
| Window `where` / `value` / `key` | bool / number (int or float, finite) / string ≤ 64 bytes; anything else is an evaluation error and the event is not added to that window | compile options, runtime check |
| `trim` | the cutset must be a string literal; cost weight is 4 × its length | AST patch visitor |
| Regular expressions | literal patterns only (compiled at definition time); patterns from data are refused; at most 1 000 compiled instructions | AST patch visitor; Go RE2 is linear in input × program size, so the cost weight of `matches` grows with the program (below) |
| Cost budget | 10 000 000 units per run, deterministic; exhaustion is an evaluation error (`cost budget exceeded`) | AST patch: guards and operand charges (below) |
| Deadline (backstop) | 40 ms wall clock per run, checked by the same guards | counted in `pulse_state_eval_aborted_total{reason="deadline"}` and logged |
| Slow evaluation | > 25 ms logs a warning and counts `pulse_state_eval_slow_total` | wall clock around `Run` |

**Bounding evaluation time (cost budget).** expr-lang has no preemption, and the limits above do not bound the time
on their own: the memory budget caps the number of loop iterations (about 65 000 in total), not the work per
iteration, and string operations and regular expressions over a 64 KiB payload are not charged. Measured on v1.18.1,
`count(1..20000, text matches '(a|b)*c')` runs for 35 s and a single `text matches '(?:ab|ba|…){1,300}z'` for 1.6 s.
So `internal/states/expr` adds a **deterministic cost budget**:

- At compile time an AST patch inserts a guard before every call, builtin, binary operation and loop body (100 units
  each), and wraps every non-literal operand of a call, builtin or binary operation in a charge of *size × weight*
  units. The wrapper keeps the operand's static type, so type checking is unchanged. Size: 8 per scalar, 8 plus the length per
  string, 8 plus the elements (and keys) per array or map, counted deeply but never past the remaining budget. Weight:
  4 by default, higher for operations that cost more per byte (`==`/`!=`/`in` 16 for deep equality, `replace` 24,
  `toJSON` 32, `fromJSON` 48, `keys`/`values`/`toPairs`/`median` 24, …), and for `matches` 8 × the pattern's compiled instruction count (at least 64).
- **Substring search is charged by needle size.** Go's `strings.Index` is linear only on average: with a crafted needle
  its Rabin-Karp hash collides at every position and the search costs *len(s) × len(needle)* (a 16 KiB needle with six
  crafted bytes took about 45 times the calibrated time per unit). `indexOf`, `lastIndexOf`, `split`, `splitAfter`,
  `replace` and `contains` over two strings are therefore charged *len(s) × len(needle) / 64* units on top of the
  operand charges, unless the needle is a string literal of at most 64 bytes. The alternative, refusing needles over
  64 bytes, was rejected: a long dynamic needle becomes a cost, not an error. `hasPrefix`/`hasSuffix`/`startsWith`/
  `endsWith` compare at most the needle and are not charged this way; `in` is not a substring search (expr-lang
  refuses it on two strings). A test with a colliding needle at the production limits is part of the per-builtin
  attacks and the fuzz seeds.
- Operands are charged **before** the operation runs, so an expensive operation is refused before it starts.
- When the budget is spent the run stops with `cost budget exceeded`, an ordinary evaluation error (state unchanged,
  counted in `pulse_state_eval_aborted_total{reason="cost"}`). The same expression over the same environment stops at
  the same point after the same work, so replays after a crash re-derive the same result (§5.2).
- **Calibration:** `TestCostCalibration` runs every charged operation over a 64 KiB text and a large payload and fails
  if any costs more than 50 ms / budget = 5 ns per unit. On the reference node the worst is about 0.7 ns per unit (a
  `reduce` over 60 000 elements), so the budget alone ends an evaluation after about 7 ms there; the margin covers
  slower machines and the fuzzer's instrumentation (two to three times slower).
- **Backstop:** the guards also check a 40 ms wall-clock deadline for work the cost model misses. Only that outcome
  depends on the clock; it is counted separately (`reason="deadline"`) and logged, so a gap in the model shows up.

A fuzz test (`FuzzEval`, 30 s in CI) with adversarial payloads (including a 64 KiB numeric array and deeply nested
input) and expressions runs **with the deadline disabled** and asserts < 50 ms per evaluation. This is a check, not a
proof: the cost budget is *meant* to hold the bound on its own, and what supports that is the builtin allowlist, the
calibration test, one adversarial test per allowed builtin (`TestBuiltinsEndByBudget`: it must end by the budget or
finish under 50 ms) and the fuzzer. The 40 ms deadline remains as the backstop for any gap those miss; a library
change that loosens a limit or adds an uncharged expensive operation should fail one of them.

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

With **`backfill: replay`** (reducers, §4.3 b) the state resets to `initial` and **every** matching event with a
stream time in the last `backfill_seconds` (≤ 7 d), up to `C`, is evaluated in order. It reads with a temporary
ordered consumer (`DeliverByStartTime`), so it uses the catch-up procedure of §5.7.4 rather than pausing the engine.
Older history is not read: a counter whose starts are older than the range comes out low, which the UI states.

Windows are rebuilt the same way whatever `backfill` says (§5.7.4); with `last`, the `last` messages are applied
first and the window range is then replayed in full, so the value is consistent with the windows.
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
  clock), through the normal commit path (it flushes the pending event window first and commits with its checkpoint, §5.2; it
  waits while the engine lags), and notifies. Before it clears anything it asks the consumer for its current
  position: if an event is undelivered or not yet processed, the sweep waits for it, and it only clears expiries older
  than that check (less one second of clock skew), so an event stored just before an expiry is applied before the
  clear, as in a replay (no clear-and-set flap). Reads also apply
  expiry on the fly, so a late sweep is never visible. After downtime, the first sweep clears what expired meanwhile.
- **Evaluation errors** increment `errors` and set `last_error`; the event is skipped for that state only. After 10
  consecutive errors the state shows a warning badge. It is never disabled automatically (Q7).
- **Limits** (operator decision C): at most **`PULSE_STATES_MAX` states, 4096 by default** (1 … 16 384), 8 filters
  each, 4 KiB values, **4 windows per state and `PULSE_STATES_MAX_WINDOWS` windows in total, 1 024 by default**
  (0 … 4 × `PULSE_STATES_MAX`, at most 16 384), 256 distinct keys per window. Creating a state or window beyond a
  limit is refused (422); lowering a limit below the current count does not delete anything, it only blocks creation
  and logs a warning at start. A third limit bounds the compiled expressions in total (R-07):
  **`PULSE_STATES_MAX_PROGRAM_BYTES`, 64 MiB by default** (1 MiB … 4 GiB), the sum of the estimated size of every
  compiled expression (`set`, `clear`, `value` and each window's `where`, `value` and `key`). The estimate is
  deterministic (`expr.EstimateBytes`): 512 bytes + 640 bytes per AST node + 3 bytes per byte of string literal (fitted
  to the heap of compiled programs: 3.5 KiB for 7 nodes, 37 KiB for 71, 99 KiB for 179, 118 KiB for 241, rounded up),
  so a literal-heavy source costs far less than a node-heavy one of the same length. Each `matches` pattern adds an
  **upper bound** of its compiled regexp, derived from its `regexp/syntax` program rather than fitted: 1.5 KiB + 16 bytes
  per pattern byte + 40 bytes per instruction slot + 4 bytes per rune of the character-class tables (each backing array
  once, at its capacity), and for a pattern anchored at the start, where Go may keep a one-pass copy in which every
  instruction holds its own rune set and Next array, 96 bytes per instruction + 14 bytes per rune of that copy. The
  one-pass runes are bounded by summing, for every instruction, the rune sets of the consuming instructions reachable
  from it without consuming input: the one-pass merge refuses overlapping sets and Go's rewrite only shortens such
  paths, so this holds for any alternation structure (a case-folded rune counts its whole fold orbit). Two **hard
  limits**, checked when an expression is created or updated before expr-lang compiles any pattern (422 naming the
  reason): at most 1 000 instructions per pattern (`[a-z]{998}` is 1 000) and at most 2^19 (524 288) runes of tables,
  one-pass copies included, over all patterns of one expression (`\pL` is 2 048 runes, `^\pL{2,100}$` about 275 000,
  `^(?i)[\pL\pN\pS]{990}$` about 1.65 million and refused). A third hard limit bounds the compile cost of an
  anchored pattern: Go's one-pass analysis rebuilds rune sets along every run of optional or alternative parts, which is
  quadratic (`^` + 400 distinct optional runes + `\pN$` allocated about 726 MB transiently). `onePassWork` bounds the runes it
  merges from the syntax program (the sum, over the walks Go makes, of the rune sets of the non-consuming instructions
  met) at `expr.MaxOnePassWork` (2^20, about 32 MB of transient allocation at 25 bytes per rune; ordinary patterns use
  under 250 000), and refuses with 422 otherwise (`TestRegexCompileCost`). From these limits alone one expression is estimated at
  most `expr.MaxEstimateBytes`, about 18.6 MiB (256 nodes, 2 KiB of literals, 85 patterns of 1 000 one-pass
  instructions, 2^19 runes at the one-pass rate, 112 B per source byte for single-rune arrays), and the measured heap stays below the estimate (`TestRegexBound`,
  `TestEstimateCalibration`). Create and update check
  it in the transaction that checks the state count (a `SUM` over `states.program_bytes`, the estimate kept with each state, written by create and update and refilled for all states at start; no parse in the write path) and refuse with 422 naming the setting; an update is refused only
  if it makes the state's expressions larger, so a lowered budget never blocks an edit that does not grow them. At the
  node cap one expression without patterns costs up to about 165 KiB, a state with all 15 about 2.5 MiB; the default
  budget holds about 26 such states, at least 3 expressions at the pattern limits, or thousands of typical states (a
  few KiB each).
- **Memory** (worst case at the caps, every value 4 KiB): per state ≤ ~16 KiB (value, rendered read document and ETag in
  the snapshot, compiled programs of ≤ 256 nodes each, definition), so **≈ 64 MiB at 4096 states**; per window ≤ 61
  buckets × 40 B + 256 keys × ~100 B ≈ 28 KiB, so **≈ 28 MiB at 1 024 windows**. The "≤ ~16 KiB per state" figure counted programs near 8 KiB; programs are now bounded
  separately by `PULSE_STATES_MAX_PROGRAM_BYTES` (64 MiB by default), so the worst case at the defaults is about 124 MiB:
  4 096 × ~8 KiB of values, snapshot and definitions (≈ 32 MiB) + 64 MiB of programs + 28 MiB of windows. That fits
  inside the PL-OPS-009 pulsed budget (448 MB, `GOMEMLIMIT=300MiB`) with room for the rest of pulsed; typical states
  (a boolean, a small document) use a few KiB, so real use is far lower. Raising either limit needs a matching memory
  budget: the operator guide gives the per-state and per-window figures, and the engine reports its live estimate in
  `pulse_state_memory_bytes` (values, snapshot, programs) and `pulse_state_window_memory_bytes`. (Measured in S4W:
  compiled programs near the node cap are larger than a flat per-state share assumes; `PULSE_STATES_MAX_PROGRAM_BYTES` bounds them, R-07.)
- **Lag:** `pulse_state_lag_messages` (the filtered consumer's `num_pending`, sampled at scrape, the same measure
  as "caught up" in §5.2; the stream's last sequence minus the checkpoint would count unrelated subjects) shows whether the engine
  keeps up; the expected rate is personal (tens of events per second).
- **Shutdown:** flush the window and stop within PL-OPS-010's 20 s.

### 5.6 Change notifications and change events

After each commit that changes a state's `active` or `value`, pulsed announces the change in two ways (operator
decision B keeps the first and adds the second).

**1. Core NATS notification** in the APP account, like alerts (ADR-0033), for every state. Not stored:

```
subject:   _sys.state.<name>          e.g. _sys.state.car.driving
ce-type:   pulse.state.changed.v1
ce-source: pulsed
data:      {"name","active","value","since","changed_at","expires_at","cause":"event|tick|ttl|reset|backfill","seq","revision"}
```

Clients subscribe with a `subscribe` grant on `_sys.state.>` (or a narrower name). **`_sys.state.` is subscribe-only:**
`publish`, `request` and `reply` grants under it are refused (422) on clients and tokens (otherwise a client, or a token
through the request bridge, could forge notifications), and the permission generator denies publishing there. (The
existing `_sys.alert.` allowance for every action is a separate pre-existing gap, tracked on its own, not changed here.) This makes `_sys.state.>` the second
grantable `_sys` prefix after `_sys.alert.>`; `internal/natsauth` and the provider's grant validation change
accordingly. Notifications are best effort (a crash between commit and publish can repeat or lose one), so readers
that must not miss a value read the HTTP API after (re)connecting.

**2. Stored change event in `EVENTS`** for every state with `change_events: true` (the default): a regular event that
ordinary `subscribe` grants, outbound hooks, the explorer, HTTP replay and rollups see, and that is kept and backed up
like any other event.

```
subject:      evt.pulse.state.changed.<name>   e.g. evt.pulse.state.changed.car.driving (5–8 tokens, PL-BUS-002)
ce-type:      pulse.state.changed.v1           (the same versioned schema as the notification; a breaking change is v2)
ce-source:    pulsed
Nats-Msg-Id:  state-<state id>-<revision>      (de-duplicates a re-publish after a crash)
content-type: application/json
data:         the notification's document (see Payload below)
```

- **Payload:** the same document as the notification: `name`, `active`, `value`, `since`, `changed_at`,
  `expires_at`, `cause`, `seq` (the `EVENTS` sequence of the event that caused it, absent for tick, TTL and reset)
  and `revision`. It never contains the source event's payload, only what `value` returned. `public_times` does not
  apply: `EVENTS` readers hold a grant, like admin readers.
- **Reliability:** `state_values.revision` increases with every committed change. After the commit pulsed publishes
  the change with a JetStream publish (waiting for the ack, outside the transaction, PL-DB-004) and records
  `published_rev` in the next commit. At start, and after a failed publish (retried with backoff), every state with
  `published_rev < revision` publishes its *current* value. So the latest change of each state always reaches
  `EVENTS`; changes overwritten inside a lost commit window (≤ 250 ms before a crash) can be missing, and a repeat
  inside the 2-minute de-duplication window is dropped by `Nats-Msg-Id`.
- **Rate:** at most one change event per state per commit window, and at most **one per state per second**: further
  changes within the second are coalesced and the latest value is published when the second ends (`revision` shows
  the gap). This bounds `EVENTS` growth from busy windowed states (a busy 1-minute window ticks once a second) to
  `PULSE_STATES_MAX` events/s in the worst case, and a single busy state to **86 400 change events per day**. Counted in `pulse_state_change_events_total{result}` and
  `pulse_state_change_events_coalesced_total`. The notification is not rate-limited beyond the commit window.
- **No feedback loop:** the engine skips every message under `evt.pulse.state.>` before matching (§5.1), and a filter
  inside `evt.pulse.state.>` is refused at definition time, so a state can never be driven by change events (states do
  not read other states, Q17).
- **Reserved for pulsed:** nobody else may publish under `evt.pulse.state.>`, so readers can trust that such an event
  came from the engine. The permission generator adds `evt.pulse.state.>` to every client's fixed publish denies (deny
  wins over an `evt.>` allow); S4 makes existing clients receive it and tests that a client with `evt.>` publish is
  refused there and that a token with a `request` grant on `evt.>` gets 403 from the bridge. HTTP publish (single and batch) **and the request bridge** (`POST /api/v1/request/{subject}`, which sends a core
  request on pulsed's own connection and would otherwise bypass the client deny) return 403 for those subjects
  whatever the token's grants. `publish`, `request` and `reply` grants, inbound hooks and state filters whose subject
  lies inside it are refused (422) on tokens and clients. pulsed's internal APP user is the only publisher.
- **Who can read them:** any client or token whose `subscribe` grants cover the subject, e.g. `evt.pulse.state.>`
  (every state), `evt.pulse.state.changed.car.>` or one name. This is independent of `visibility`: a **protected**
  state's value is readable by every `EVENTS` reader whose grants cover its change subject (including `evt.>`). States
  whose values must stay behind the `state` grant set `change_events: false`; the editor shows which states publish
  and warns when a protected state does (§6.4, T-37).
- Never-expiring tokens cannot read change events: they carry no `subscribe` grants (§6.2).
- **Upgrade effect:** every existing `evt.>` subscriber, durable consumer and outbound hook whose filter covers
  `evt.pulse.state.changed.*` starts receiving these events once a state publishes them (the default); a Go SDK subscriber only once it has configured the signing keys, since the SDK verifies by default. The release notes
  and the CHANGELOG say so (S9, S12), and the operator guide shows how to exclude them (a narrower filter, or
  `change_events: false`).

Disabling `change_events` stops future events; events already stored stay until `EVENTS` retention removes them (the
UI says so).

### 5.7 Time-windowed aggregates

A window is a sliding aggregate over the state's matching events in the last `duration`:

| Field | Type | Notes |
|---|---|---|
| `name` | string | `^[a-z][a-z0-9_]{0,31}$`, unique in the state; `window.<name>` in expressions. |
| `duration_seconds` | int | 60 … 604 800 (7 d), a multiple of 60. |
| `where` | expr-lang, bool | Optional: which of the state's events count. Empty → all. |
| `value` | expr-lang, number | Optional: the number fed to sum/min/max/avg. Empty → sum = count, min/max/avg nil. |
| `key` | expr-lang, string | Optional: enables `distinct` (number of different keys whose last event is inside the window). |

Each window exposes `count`, `sum`, `min`, `max`, `avg` (sum ÷ count of valued events), `distinct` (0 without a
key), `partial` and `duration`.

#### 5.7.1 Storage: incremental buckets in SQLite (decision)

| Option | Verdict |
|---|---|
| Bounded per-state buffer of window events (exact) | Rejected: the buffer size depends on the event rate. A 7-day window over a subject at 1 event/s holds 600 000 entries; any cap that fits memory silently truncates exactly the busy windows, and every tick rescans the buffer. |
| Time-based JetStream read on each evaluation (`DeliverByStartTime`) | Rejected for live use: each tick or read would read up to 7 days of events (I/O proportional to rate × window), the stream's `max_bytes` may already have discarded the window's start, and the cost lands on NATS, not on a bounded structure. **Used only for backfill** (§5.7.4). |
| **Incremental buckets (like `rollup_1m`)** | **Chosen.** Fixed memory and cost per window (60 buckets of {count, sum, min, max}), independent of the event rate; committed with the checkpoint in the same transaction, so exactly once holds as for values; sum/count/min/max merge across buckets exactly. |

- **Granularity:** every window has **60 buckets** of width `duration / 60` (1 s for 1 min, 10 s for 10 min, 1 min for
  1 h, 24 min for 1 d, 2 h 48 min for 7 d). Buckets are aligned to multiples of the width since the Unix epoch, so all
  pulsed instances and replays agree. One fixed count keeps the relative precision the same for every window.
- **Precision:** at time `t` the window holds the buckets with index `floor(t/w) − 59 … floor(t/w)`, so it covers between
  `duration − w` and `duration` of history: the trailing edge is late by up to 1/60 of the window (10 s on a 10-minute
  window). The docs state this; the operator accepted it (Q15).
- **Distinct** cannot be merged from per-bucket counts, so a keyed window keeps a map key → last-seen stream time (`≤
  256` keys, ≤ 64 bytes each). `distinct` counts keys whose last-seen bucket is still inside the window. When the cap is
  reached a new key evicts the key with the oldest last-seen, `overflow` counts it, and `distinct` is a lower bound
  (shown as such on the admin API).
- **min/max** over buckets are exact for the events inside the bucketed window.

#### 5.7.2 Adding events

In step 0 of §4.1 the event's stream time selects its bucket. An event older than the window at that moment (possible
only in a backfill) is ignored for that window. Bucket updates accumulate in the engine's commit window and are
upserted (`count = count + …`, `min = min(min, …)`) in the same transaction as `state_values` and the checkpoint;
buckets that left every window are deleted in that transaction.

#### 5.7.3 Ticks: decay without events (time base)

Two clocks meet here, and each has one job:

- **Stream time** places events in buckets and drives event evaluation (deterministic replay, §4.1).
- **Engine time** drives decay: `engine_now = max(wall clock, newest processed stream time)`. NATS and pulsed share the
  host clock (as for TTL); the `max` keeps engine time monotonic if the wall clock steps back, so a window never
  re-grows.

A window's content changes without events only when a non-empty bucket, or a distinct key's last-seen bucket, leaves
it; that happens exactly at a **bucket boundary** (`k × w`). The engine keeps one timer for the earliest such
boundary across all windows (a min-heap of `(next_expiry_boundary, state, window)`, updated when a bucket becomes
non-empty) and fires at that boundary in engine time:

1. Drop the expired buckets/keys of every window with that boundary.
2. For each affected **set** state, evaluate `value` with `trigger == 'tick'` and `time` = the boundary.
3. Commit, swap the snapshot and notify (`cause: "tick"`), like the TTL sweeper. The commit first flushes the pending
   event window with its checkpoint (§5.2); a tick never commits on top of events whose effects are still pending, and
   it fires only while the engine is caught up (`num_pending == 0`, §5.2).

Boundaries where nothing leaves a window cause no tick, so a quiet 7-day window ticks at most once per bucket that
held events, and a busy 1-minute window at most once a second. Ticks are serialized with event processing on the
engine's loop (no concurrent writers). Reads always show the last committed value; a tick commits once the consumer has
confirmed that no event before its boundary is still undelivered, about 1 s after the boundary (the TTL sweep's clock
skew allowance, §5.9), so a read lags decay by at most that plus the commit. The tick's `time` is the boundary.

**Determinism:** a tick's result depends only on the committed buckets, `state` and the boundary time, so a crash
before its commit simply repeats it. Events processed after a restart are evaluated at their own stream times with
the windows as of those times, and **no catch-up tick fires before the backlog is drained**: a tick at the wall clock
would drop buckets that older backlog events still need and the result would differ from a live run. Once the engine
is caught up (§5.2) it runs one tick at `engine_now` for the boundaries passed meanwhile (decay is idempotent; reducer
guards from §4.3 d keep counters intact). While it lags, engine time is the newest processed stream time.

#### 5.7.4 Replay and backfill of windows

| Situation | Behaviour |
|---|---|
| **Restart** | Buckets, keys and the checkpoint are in SQLite: load them and resume at `last_seq + 1`. The backlog is processed at stream times with no ticks; only when the engine is caught up (§5.2) does one catch-up tick run at `engine_now`. No catch-up read. |
| **Crash** | As restart; the uncommitted commit window is reprocessed and produces the same buckets (stream times). |
| **Create, enable, or a change to a window's `duration`/`where`/`value`/`key` (`def_hash`)** | That window is **rebuilt**: buckets and keys deleted, then filled from the stream (below). Other windows and their buckets are kept. A change to the state's `value`/`set`/`clear` alone does not rebuild windows (buckets do not depend on them) but re-derives the value per `backfill`. A filter change rebuilds every window of the state. |
| **Checkpoint ahead of the stream** (restored or recreated `EVENTS`) | Every window is rebuilt. |
| **Checkpoint behind the first sequence** (`max_bytes` discarded events) | Buckets are kept; `complete_from` is not changed (they were complete when written). |

**Catch-up procedure** (rebuilds and `replay` backfills; one at a time, queued):

1. Mark the state *backfilling*: the live engine skips it (reads keep serving its old value, or `initial` for a new
   state, with `backfilling: true` on the admin API).
2. A temporary ordered consumer on the state's filters starts at `DeliverByStartTime(engine_now − longest window)` (or
   `backfill_seconds`) and applies §4.1 to the state alone, into a staging copy in memory.
3. When it reaches the live engine's checkpoint, the engine pauses at its next commit boundary (≤ 250 ms), the
   catch-up consumer finishes up to that checkpoint, the staging copy is committed with the state un-marked, and the
   engine resumes. No sequence is applied twice or skipped: the hand-over point is the checkpoint.
4. If the stream's first stream time is later than the window start (history discarded), `complete_from` is set to
   it and `window.x.partial` is true until the window no longer reaches back before it.

**Backfill limits:** at most **200 000 messages or 60 s of reading per catch-up**. The read goes forward and hands over
at the checkpoint, so it can never be cut short without losing the *newest* events; the caps therefore move the
**start** instead:
- *Count:* after creating the consumer, its `num_pending` (messages from the start to the end of the stream, not to
  the checkpoint; an upper bound for the span to read) is compared with the cap. If it is above 200 000, the start time is moved forward (bisecting on the start time until
  `num_pending` ≤ 200 000) so that the newest part is complete.
- *Time:* if the read has not reached the checkpoint after 60 s, the catch-up is abandoned (nothing is committed) and
  restarted with the start moved forward to halve the span, at most 3 times; after that it fails (see *Failure* below).
- *Result:* the window is committed with `complete_from` = the new start (the stream time from which the data is
  complete; the stream's first stream time if history was discarded) and `partial` = true while the window reaches back
  before it. The hand-over to the live engine always happens at the checkpoint, so no sequence is skipped or applied
  twice, and the UI says why the window is partial.
- *Failure:* if the 60 s cap fails 3 times on a create or a definition change, the window is still committed so it is
  not left empty: it is marked `partial` with `complete_from` = where its data starts (the start of the last
  attempt's span, or nothing if no attempt finished), and an error badge in the UI and a metric
  (`pulse_state_backfill_failures_total`) surface the failure. A repeated save retries.
The catch-up consumer is one extra consumer on `EVENTS` (out of 256) while it runs. A definition saved repeatedly
cancels a queued or running catch-up for the same state and starts again.

#### 5.7.5 Limits and cost summary

| Limit | Value |
|---|---|
| States | `PULSE_STATES_MAX`, 4096 by default (1 … 16 384) |
| Windows | 4 per state; `PULSE_STATES_MAX_WINDOWS` in total, 1 024 by default (at most 4 × `PULSE_STATES_MAX` and 16 384) |
| Duration | 60 s … 7 d, multiple of 60 s |
| Buckets | 60 per window, width = duration / 60 (1 s … 2 h 48 min) |
| Distinct keys | 256 per window, key ≤ 64 bytes |
| Per event | ≤ 3 window expressions × 4 windows + set/clear/value: at most 15 evaluations per state |
| Ticks | ≤ 1 per non-empty bucket leaving a window; ≤ `PULSE_STATES_MAX_WINDOWS` per second at the caps (every window 1 min and busy), ticks at the same boundary committed together |
| Change events | ≤ 1 per state per second in `EVENTS` (§5.6) |
| Backfill | 200 000 messages or 60 s per catch-up (the start moves forward, `complete_from` marks it), one at a time |

Why 7 days: it covers "today/this week" questions; with 60 buckets the width stays ≤ 3 h, and a 7-day catch-up stays
within the backfill cap for personal event rates (≈ 0.3 events/s on the state's filters). Longer horizons are rollup
territory (Q16).


### 5.8 Engine implementation notes (S4)

Details the engine settled while implementing §5.1–§5.6; none relaxes a requirement.

- **TTL is deterministic.** An expiry clears the state at its `expires_at` (stream time + TTL), as `since` and
  `changed_at`, whether the sweeper commits it, a read applies it on the fly, or a later event of the state notices it
  first (an event whose stream time is past the expiry clears the state before its rules run). So replaying a backlog,
  where the sweeper waits until the engine has caught up, gives the same values as live processing.
- **Disabled states are frozen**, TTL included: neither the sweeper nor reads expire them.
- **No enabled state:** no consumer runs and the checkpoint moves to the stream's end, as on a first start, so a state
  created later does not begin with a replay of everything published meanwhile.
- **Republishing without duplicates:** before republishing a state whose `published_rev < revision` at start, the
  engine reads the last stored message on its change subject; if its `Nats-Msg-Id` is that revision's, the event is
  already stored and only the record is written. This also holds after JetStream's 2-minute de-duplication window.
- **Definition changes before S5:** a cleared state whose `initial` changed reported the new initial value through the
  engine's commit (cause `backfill`). Since S5 an initial change requests a backfill (§5.10); the reconciliation
  remains only for states without one (disabled states).
- **`last_error`:** the first line of the message, quoted strings replaced by `"…"`, and every string or number of the
  event's payload, headers and previous value removed (expr-lang prints some runtime values unquoted).
- **Reserved subjects:** the dashboard's admin publish refuses `evt.pulse.state.>` too (403), like HTTP publish and
  the request bridge. Grant checks run on create and update, not when NATS permissions are generated, so a grant
  stored before the reservation cannot block the account push; the fixed deny makes it inert.
- **Seam left for S5:** "checkpoint ahead of the stream" and definition changes called a backfill seam that only
  logged; a new or rebuilt window started empty with `complete_from = -1` (`partial`) and filled from live events.
  S5 implements both (§5.10).

### 5.9 Window implementation notes (S4W)

Details the windows settled while implementing §5.7.1–§5.7.3; none relaxes a requirement.

- **Memory layout.** A window keeps its buckets and its distinct keys as sorted slices (a map of 256 keys costs about
  a fifth more). Measured at the caps (1 024 windows, 60 full buckets and 256 keys of 64 bytes each): 26.7 MiB, under
  §5.5's 28 MiB; `pulse_state_window_memory_bytes` reports the engine's estimate, which the test checks against the
  heap.
- **Writes.** Changed buckets and keys are written as absolute rows in the engine's commit, with the values and the
  checkpoint; buckets that left are deleted there. A window is written only while its stored row is the one its content
  belongs to (same `def_hash`, and the state's stored filters unchanged): a definition saved through the API between
  two engine reloads replaced the row (§5.7.4), and the old definition's buckets must not land in the new window. The
  engine reloads changed definitions' windows from the database after committing. (A definition changed and changed
  back within one commit window passes the check with only the pending buckets in the new row; that row is a rebuilt
  window with `complete_from = -1`, so it reads `partial` and the S5 rebuild replaces it.)
- **Pruning.** Every evaluation, event or tick, drops what left the state's windows at its time. A state's evaluation
  times never go back: events come in stream order, and a tick fires only for a boundary after the state's last event
  (an event at or after the boundary would already have dropped that bucket). So pruning never removes a bucket a
  later evaluation needs, and an event whose bucket is below what was already dropped (only possible with clock
  trouble or in a backfill) is ignored for that window (§5.7.2).
- **Tick timing.** Ticks use the TTL sweep's consumer check (§5.5): only boundaries up to the check time less 1 s are
  due. Without it, an event stored just before a boundary but delivered just after the tick would be evaluated on
  buckets the tick had already dropped, and a replay would differ from the live run. The tick clock is the wall
  clock (the base of the check's horizon), not `engine_now`: when the newest stream time is ahead of the wall clock
  (the clock stepped back), decay pauses until wall ≥ boundary + 1 s. This deviates from §5.7.3's `engine_now` and is
  needed for the consumer check; otherwise a boundary the horizon does not release would look due and the loop would
  query the consumer every millisecond. Without a consumer (tests) the tick clock is `engine_now`.
- **Catch-up.** After a pause (a restart, a lag, a stopped loop), each window drops everything that left it by engine
  time, and each affected set state evaluates once, at the latest boundary at which something left: the window content
  there equals the content at engine time, and the result is what the last live tick would have produced. The end of
  `partial` (§5.7.4) is a boundary too, so a value reading `partial` is re-evaluated when it turns false.
- **Errors.** A tick error is counted like an event's (`errors`, `last_error`) and keeps the value. A TTL that
  passed before a tick's time clears the state first, as the sweeper would have. `ErrNonFinite` (a bucket sum that
  would overflow) is checked in memory before the event is added, so it is an evaluation error of that state, the event
  stays out of every window, and the commit never sees it.
  All window `where`, `value` and `key` expressions and these finiteness checks run first: an error in any of them
  is counted once and the event is skipped for that state (no window adds, no `clear`, `set` or `value`); otherwise
  the adds are applied and then the rules run.
- **Disabled states are frozen**, windows included: they neither prune nor tick until enabled again.
- **Busy windows rarely tick:** a window that gets an event in every bucket is pruned by those events. The benchmark
  forces the worst case of §5.7.5 instead (1 024 one-minute windows, each losing a non-empty bucket every second, 256
  values re-evaluated per tick): tick plus commit p99 47–58 ms on the reference node (`BenchmarkTickLatency`;
  `TestTickLatency` runs the same check in CI's timing gate, `make test-cost`, without the race detector, with its
  database on a memory filesystem so the runner's disk flush stays out of it: ADR-0048).
- **Program memory (open, R-07).** `pulse_state_memory_bytes` estimates compiled programs from their source length,
  calibrated on expr-lang v1.18.1: about 1.6 KiB for `window.opens.count`, 8.7 KiB for the reducer of §4.3 (b), and
  97 KiB for an expression at the 256-node cap. §5.5's "≤ ~16 KiB per state" holds for typical definitions but not for
  one whose expressions are all near the node cap (up to 15 programs per state), so the documented worst case at 4 096
  states is too low for such definitions. Recorded as open review item R-07; nothing changes in the limits until it is
  decided.

### 5.10 Backfill implementation notes (S5)

Details the backfill settled while implementing §5.4 and §5.7.4; none relaxes a requirement.

- **A persistent request.** A pending backfill is a row of `state_backfills` (migration 0014: `gen`, `rederive`,
  `skip_from`, `skip_from_ms`, `reason`, `requested_at`), written in the transaction that creates, enables or changes
  the state (and by the admin backfill, and by the engine when its checkpoint is ahead of `EVENTS`). The engine deletes
  it in the commit that installs the result, only at the generation it ran for. A crash in between leaves the row:
  the next start resumes the backfill, and meanwhile the state reads `backfilling: true` and keeps serving the value
  it had before (`initial` for a new state); it is never left silently at a stale or initial value. A repeated save
  renews the row (`gen + 1`, re-deriving if either request does) and cancels a running catch-up.
- **What requests what.** Create (unless `backfill: none` without windows) and enable re-derive the value. A change
  to the filters, `set`, `clear`, `value`, `initial`, `ttl_seconds`, `backfill` or `backfill_seconds` re-derives it
  too (with `none` the state goes back to its initial value). A change to the windows alone rebuilds the replaced
  windows and leaves the value to the rules. The admin backfill re-derives the value (windows are kept). Name,
  description, visibility, `public_times` and `change_events` request nothing. Disabled states are frozen: they get
  no request, and enabling them requests one.
- **Skip point.** When the engine first sees a request it commits its pending window and records `skip_from` = its
  checkpoint (written at once): the stored value holds every event up to it. From then on the live engine skips the
  state: no events, ticks or TTL sweeps; a reset answers `ErrBackfilling`. A renewed request keeps its skip point,
  so events skipped before a re-save or a restart are not lost.
- **Two paths.** Without a history range (no window to rebuild, not `replay`) the loop does it alone (§5.4): commit
  the pending window (checkpoint C), reset to `initial` when re-deriving, apply the newest message of each subject up
  to C (`last`) in sequence order, commit. Only when kept windows need events the live engine skipped before a
  restart does it read them as a catch-up instead. Everything else is a catch-up (§5.7.4) in its own goroutine, one
  at a time, oldest request first; the loop runs the others (within 100 ms per step) meanwhile.
- **Hand-over (exactly once).** The catch-up applies only sequences the live engine has processed; a message past
  that position is held. When it has nothing left below the position, it asks the loop for the hand-over: the loop
  commits its pending window (checkpoint H), reads the catch-up consumer on to H (the held message is applied if it
  is ≤ H; done when the next delivered message is past H, or when the consumer reports nothing undelivered and every
  delivered message seen), installs the staging copy and commits it with the request deleted, in one transaction.
  The live engine then applies H + 1 onwards to the state. So every sequence reaches the state once: up to H from the
  staging copy, after it from the live engine. The loop reads for at most 5 s; past that it hands back (what it
  applied is ≤ H, so it stays valid) and the catch-up retries.
- **Per event of a catch-up.** Windows being rebuilt take every event of the range; kept windows already hold
  everything up to the skip point and take only later events; the rules run on every event when the value is
  re-derived with `last` or `replay`, otherwise (window-only changes, `none`) only after the skip point. With `last`
  and a range, the newest message of each subject *before* the range is applied first, with the rules only, then the
  range in full (§5.4).
- **Range and start.** The read starts at engine time − the longest of the rebuilt windows and, for `replay`, the
  replay range (`backfill_seconds`; 0 = the longest window, or 24 h). A short-lived probe consumer gives the first
  sequence at that time (its info reports one less as delivered) and its `num_pending`. When the rules run only after
  the skip point or a window is kept, and events the live engine skipped are older than the start (a long backlog, or
  the message cap below moved the start past them), the read starts at `skip_from + 1` instead, without the cap:
  the live engine would have read them anyway, and none of them may be lost. Rebuilt windows keep `complete_from` at
  the (capped) start.
- **Caps.** Message cap: over 200 000 pending, the start is bisected forward (to 1 s) until at most 200 000 remain;
  `complete_from` is the new start and the note names the cap (events skipped since the skip point are still read,
  as above). Discarded history (the stream's first sequence is not 1 and its first message is later than the
  start): `complete_from` is that message's time. Subject cap: the newest messages are read in one batch of 1 000; 1 000 with more pending, or the server's "too many results" (over 1 024),
  leaves the state at its initial value with a note, as does a reply the server cuts short at its byte limit. Each
  of these counts in `pulse_state_backfill_partial_total`.
- **Time cap and failure (§5.7.4 *Failure*).** Each attempt has 60 s, probes and the newest-message read included. An
  overrun abandons it (nothing committed) and restarts with the start moved halfway to engine time, at most 3 times.
  After that the backfill fails: the state is caught up with only the events the live engine skipped since the skip
  point (read from `skip_from + 1`, without a cap: the live engine would have read them anyway), so no event is lost;
  rebuilt windows hold those events and are `partial` from the skip point's stream time; a value to re-derive starts
  from `initial` (`last` first applies the newest messages up to the skip point). The note says so and
  `pulse_state_backfill_failures_total` counts it; saving the definition again retries. "complete_from = the start of
  the last attempt's span" could not be honoured: that attempt never reached the checkpoint, so committing its data
  would skip events or need an unbounded read, and the windows report where their data actually starts instead.
- **Re-derived values read the windows at engine time.** When windows were rebuilt and the value was re-derived, the
  hand-over drops what left the windows by engine time and, if something left or `partial` ended, evaluates `value`
  once as a decay tick at the latest such boundary, as the live tick would. Without it a value last evaluated at the
  newest replayed event's stream time could read `partial` (that window reaches back before the read's start) until
  the next tick (ADR-0051).
- **Window-only changes re-evaluate once.** When windows were rebuilt but the value was not re-derived, the hand-over
  evaluates `value` once like a decay tick at engine time (`trigger == 'tick'`, §4.1), so a value reading a rebuilt
  window does not wait for the next event; reducer guards keep counters intact.
- **TTL.** Each backfilled event applies TTL as live processing does (§5.8). At the hand-over an expiry before the
  newest processed stream time clears the state at its `expires_at`; a later one is the sweeper's, with the same
  result.
- **Values and revisions.** The installed value gets one revision (cause `backfill`) when `active` or `value`
  differs from before, and is announced like any change; otherwise the revision stays. `state_values.backfill_note`
  and `backfill_at` record the outcome of the last backfill ('' when complete); the admin API exposes them with
  `backfilling` (S7).
- **Trusted metadata.** The newest-message read uses the stored subject, sequence and time the server appended to the
  direct-get reply (`query.StoredMeta`) and strips the read headers before evaluation; a publisher's `Nats-Subject`
  header changes nothing.
- **One consumer, bounded cost.** Probes are created and deleted one at a time, and a catch-up deletes its ordered
  consumer when it ends; the next catch-up starts only after the previous goroutine has ended. A catch-up compiles its
  own copy of the state's programs (a program belongs to one evaluator, an evaluator to one goroutine): one state's
  programs while it runs, within the per-state bound of R-07.
- **First start.** A state created before the engine's first start is backfilled from history like any new state;
  the consumer itself still starts after the stream's end (§5.5).
- **Fix found on the way:** when a request run on the loop crashed (injected crashes), the engine answered it twice and
  could block at shutdown; answers are now non-blocking.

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

- New `natsauth.ActState = "state"`. Like a publish grant's subject, its `subject` is **one state name or a pattern**
  with NATS wildcards: `car.driving` (exactly one state), `car.*`, `home.>` or `>` (every state), matched with the
  existing matcher. A token may carry several `state` grants; a read is allowed when any of them matches the name
  (operator decision A).
- Valid on **HTTP tokens only**. Client grants refuse it (NATS has no state read path yet), and the permission
  generator ignores it, so NATS permissions are unchanged.
- A protected read needs `Authorization: Bearer pulse_…` with a `state` grant matching the name. **No `Authorization`
  header** gets the byte-identical 404 of §6.3 (no ban feed), so an anonymous caller cannot tell protected from missing
  states. **An invalid token** (malformed header, unknown, revoked, expired, wrong source CIDR) gets 401 and counts toward
  bans, as on every token route. A **valid token without a matching grant** gets **404**, not 403, so a token learns
  nothing about states outside its grants. The full matrix is §6.3.
- The action `state` is not the `_sys.state.` namespace: `_sys.state.>` grants are `subscribe`-only (§5.6).
- **Never-expiring tokens** (ADR-0042, extended by ADR-0043 per operator decision A) may carry narrow `state` grants
  besides their narrow publish grants. `tokens.CheckNeverExpiresScope` accepts a token when it has at least one grant
  and every grant is either
  - `publish` under the unchanged ADR-0042 rule (no `>`, at least 4 tokens, literal `evt.<domain>.<entity>` prefix,
    `*` only from the 4th token on), or
  - `state` with a **narrow name pattern**: no `>`, and either a literal name (`car.driving`, `office-occupied`) or
    a pattern of at least 2 tokens whose first token is literal (`car.*`, `home.*.open`). `>`, `*`, `car.>`,
    `*.driving` and anything that is not a valid name pattern do not qualify, and **`pulse` is refused as the first
    token** (`pulse.*` would cover the reserved built-in states, whatever they turn out to be).

  `subscribe`, `request` and every other action still disqualify the token, so a never-expiring token can read state
  values but never events (including the change events of §5.6). A token with only `state` grants qualifies (a widget
  that only reads); a token with only publish grants qualifies as before. Responses and the `token.create` audit entry
  keep recording `never_expires`; the 422 message names the grant that does not qualify.
- Dashboard users read values through the admin API (`states.read`, §7).

### 6.3 Public reads

- A state with `visibility: public` is readable **without a token**, and only while the server runs with
  **`PULSE_STATES_PUBLIC=true`** (default false). With the switch off, the admin API refuses `public` (422) and existing
  public states are served as protected. Two independent opt-ins (deployment and definition) mean an accidental
  exposure takes two mistakes.
- A token sent with a public read is still validated: an invalid token gets 401 and counts toward bans, so clients
  that always send one behave the same everywhere. A valid token needs no grant to read a public state.
- **Indistinguishable misses:** without an `Authorization` header, "no such state", "protected state" and "public states
  switched off" return the same 404 problem (`state not found`), byte for byte and with equal work (one in-memory
  lookup). The same 404 answers a valid token without a matching grant. These 404s
  do **not** feed the ban detector (a widget polling a renamed state must not ban the owner's phone); they are counted
  in `pulse_state_reads_total{result="not_found"}`.
- **Rate limit:** unauthenticated state reads pass the listener's per-IP bucket (20 req/s, burst 40) *and* a
  dedicated per-IP bucket of **2 req/s, burst 10** (429 with `Retry-After`). Banned addresses get 403 from the ban
  middleware first, as on every public route.
- Reads never touch SQLite or NATS: they are answered from the engine's committed in-memory snapshot, so a flood of
  GETs cannot slow ingestion or the database.

**Read matrix** (both routes). Rows are the state as the server sees it, columns what the caller sends. "Public
served" means `visibility: public` and `PULSE_STATES_PUBLIC=true`; with the switch off a public state is protected.
A disabled state (`enabled: false`) is served like an enabled one, with `enabled: false` in the document.

| State | No `Authorization` | Invalid token | Valid token, no matching grant | Valid token, matching grant |
|---|---|---|---|---|
| Does not exist | 404 | **401** | 404 | 404 |
| Protected | 404 | **401** | 404 | **200** |
| Public, switch on (served) | **200** | **401** | **200** | **200** |
| Public, switch off (protected) | 404 | **401** | 404 | **200** |

- **401** (any state, incl. a missing one) and only 401 feeds the ban detector. Because the header's presence decides,
  a token holder learns nothing from the status about states outside the grants, and an anonymous caller learns
  nothing about which names are protected.
- 404s are byte-identical across the "404" cells and never feed bans; the 401 problem is the standard one.
- Before the matrix: a banned address gets 403 and the unauthenticated bucket gives 429 (§6.3 above).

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
never-expiring token with narrow publish grants (ADR-0042). That is the intended data flow; a state is as trustworthy as its
least-trusted publisher (T-31). Rules can check `source` (e.g. `source == 'token:phone'`) to narrow it.

**Change events leak too:** with `change_events: true` (the default) every change, of public and protected states,
is stored in `EVENTS` (§5.6), where any client or token whose `subscribe` grants cover `evt.pulse.state.changed.<name>`
reads it, and backups keep it. For a protected state this is a second read path besides the `state` grant; the editor
warns on protected states that publish, and `change_events: false` closes it (T-37).
Windows' `where` can do the same. For aggregates, a public count also leaks the event *rate* on its subjects.

### 6.5 Follow-ups (not in v0.1.8)

- `GET /api/v1/states/{name}/watch`: SSE, protected only, counted against the tail session cap.
- A NATS read path (request/reply on `_sys.state.get.<name>` answered by pulsed) and SDK helpers
  (`c.State(ctx, "car.driving")`), with a client grant.
- `pulse state get <name>` in the CLI.
- A chart of a state's history on the state page, read from its change events in `EVENTS` (§5.6).

## 7. Admin API, dashboard, audit

**Permissions** (`internal/rbac`): `states.read` (administrator, operator, auditor, viewer) and `states.write`
(administrator, operator), every operation mapped in `internal/api/permissions.go` (`TestEveryOperationHasARule`).

| Method | Path | Operation | Rule |
|---|---|---|---|
| GET | `/states?cursor=&limit=` | list-states | states.read; paged (default 100, at most 500 per page), since there can be thousands of states |
| POST | `/states` | create-state | states.write; **re-authentication** when public |
| GET | `/states/{id}` | get-state | states.read (definition, value, source seq/subject/event ID, error counters, per-window aggregates with `partial`/`complete_from`/`overflow`, `backfilling`) |
| PUT | `/states/{id}` | update-state | states.write with `version`; **re-authentication** when the result is public or visibility changes |
| DELETE | `/states/{id}?confirm=<name>` | delete-state | states.write |
| POST | `/states/{id}/reset` | reset-state | states.write: clear to `initial` now |
| POST | `/states/{id}/backfill` | backfill-state | states.write: §5.4 on demand |
| POST | `/states/test` | test-state | states.read: dry-run an unsaved definition against a supplied sample event or the last ≤ 20 events matching its filters (direct get, under the explorer's budgets); returns per-event set/clear/value results and errors, the windows after each event, and a simulated tick at the end of each window; no side effects, not audited |

Errors follow the existing conventions: 422 invalid (with the compiler message), 409 name taken, 412 version mismatch,
404. DTOs go into `api/admin.openapi.json` and the UI types are regenerated (`make api`).

**Audit** (PL-AUD-001): `state.create`, `state.update`, `state.delete`, `state.reset`, `state.backfill` with
`target = <id>` and details: name, visibility, `public_times`, `change_events`, filters, enabled, TTL and the **full expressions** (they
are not secrets, and an auditor needs to see what changed); for updates, the changed field names. Value changes caused
by events are data, not admin actions, and are not audited. Public reads are not audited either; they appear in the
access log and metrics.

**Dashboard** (new **States** page under Events):

- List: name, visibility badge, enabled, active, value (truncated JSON), changed at, matched/errors, warning badges for
  errors or a wide cover.
- Editor: filters, the three expressions in monospace with the environment reference beside them, initial value (JSON),
  TTL, visibility (public is disabled with a hint while `PULSE_STATES_PUBLIC` is off; choosing it shows the §6.4
  warning), change events (on by default; on a protected state the editor warns that `EVENTS` readers see the value),
  backfill mode.
- **Test panel:** runs the dry run against the latest matching events and shows each outcome.
- Detail: current value, link to the source event in the explorer, last error, a copyable `curl` for the read URL (with
  a token placeholder for protected states), reset and backfill buttons.
- HTTP token form: the grant action list gains `state` with a "state name or pattern" hint; the **Never expires**
  option stays enabled when the `state` grants are narrow (§6.2) and names the grant that disqualifies otherwise.
- The list is paged and searchable by name, and shows the configured limits (states and windows used of the maximum).

**Metrics** (bounded labels, no names): `pulse_states` (gauge by `visibility`), `pulse_state_events_total`,
`pulse_state_changes_total{cause}`, `pulse_state_eval_errors_total`, `pulse_state_eval_slow_total`,
`pulse_state_eval_aborted_total{reason}` (`cost`, `deadline`; §5.3),
`pulse_state_reads_total{access="public|token",result}`, `pulse_state_lag_messages`, `pulse_state_windows`,
`pulse_state_ticks_total`, `pulse_state_tick_seconds` (histogram: boundary to commit), `pulse_state_window_memory_bytes`,
`pulse_state_window_key_evictions_total`, `pulse_state_memory_bytes`, `pulse_state_change_events_total{result}`,
`pulse_state_change_events_coalesced_total`, `pulse_state_backfill_messages_total`, `pulse_state_backfill_seconds`
(histogram), `pulse_state_backfill_partial_total`. The HTTP route label stays the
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
  change_events = true                   # stored change events in EVENTS
  backfill     = "last"                  # "last" | "replay" | "none"
  backfill_seconds = 0                   # with "replay": 60..604800; 0 = longest window or 24 h
  enabled      = true

  window {                               # 0..4 blocks, order kept
    name             = "opens"           # required, ^[a-z][a-z0-9_]{0,31}$, unique
    duration_seconds = 600               # required, 60..604800, multiple of 60
    where            = ""                # optional bool expression
    value            = ""                # optional number expression
    key              = ""                # optional string expression (distinct)
  }
  # computed: id, read_path ("/api/v1/states/car.driving")
}
```

- Client methods in `internal/client/states.go`; CRUD through the admin API, reading `version` before each update.
  Import by ID. Delete sends `?confirm=<name>`.
- Plan-time validation mirrors the server's simple checks (name grammar, filter syntax, enums, ranges, window names
  unique, duration multiple of 60). `window` is a list nested block; reordering is a diff but not a rebuild (the server
  matches windows by name and `def_hash`). The data source also returns per-window aggregates. Expressions are
  validated by the server at apply; the provider does not embed expr-lang.
- Making a state public, or editing one that stays public, needs recent authentication; personal access tokens count as recently authenticated
  (ADR-0038), so the provider can do it. The resource docs call a public state an exposure decision.
- An optional `pulse_state` **data source** (by name) returns the definition and current value.
- `pulse_http_token` grants accept the `state` action (one name or a pattern) and its `never_expires` accepts narrow
  `state` grants (the server decides; the provider mirrors the rule for a plan-time error); `pulse_client` grant
  validation accepts `_sys.state.` subscribe subjects and refuses publish grants under `evt.pulse.state.`.
- Acceptance tests run against a pulsed built from the pinned go-pulse commit that contains the feature.

## 9. Security

### 9.1 ADR-0043 — States with protected and public HTTP reads — **security-relevant change**

Recorded in `docs/DECISIONS.md` and **accepted** by the operator on 2026-11-30, with the recommended defaults of §11
except decisions A (narrow `state` grants, also on never-expiring tokens), B (change events in `EVENTS`) and C
(configurable state count). In short:

- **Decision:** §§3–8: definitions, values and window buckets in SQLite; one ordered consumer with an atomic
  checkpoint; clock-driven ticks for window decay; sandboxed expr-lang; token grant action `state` (HTTP tokens only;
  one name or a pattern); narrow `state` grants allowed on never-expiring tokens (§6.2); `_sys.state.>` grantable for
  subscribe; change events stored as `evt.pulse.state.changed.<name>` with `evt.pulse.state.>` reserved for pulsed
  (§5.6); `PULSE_STATES_MAX` (4096 by default) and `PULSE_STATES_MAX_WINDOWS` (1 024) (§5.5); and
  **unauthenticated `GET /api/v1/states/{name}[/value]` for states marked public, only with `PULSE_STATES_PUBLIC=true`**.
- **What it weakens:** PL-ING-007 and docs/API.md ("every route needs `Authorization`") gain an exception for public
  state reads. PL-ING-001 / ADR-0042 let never-expiring tokens carry narrow `state` read grants: a leaked one also
  discloses the named states until revoked. Protected values become readable from `EVENTS` by subscribers whose grants
  cover their change subjects, unless `change_events` is off. G-1 holds (NATS permissions change only by the opt-in
  `_sys.state` subscribe grant and the `evt.pulse.state.>` publish deny). G-5 and G-6 hold (the routes sit behind
  AOP and the real-IP rules). "No anonymous dashboard" is unaffected.
- **Alternatives:** protected reads only (the operator explicitly wants public reads); a separate hostname or a
  Cloudflare Worker for public states (more infrastructure, same exposure); a KV bucket through the WebSocket proxy
  (weakens the `$KV.>` deny for every client); core-NATS-only notifications (not replayable).
- **Consequences:** a public state discloses its value and its transition times to anyone, and is as trustworthy as its
  publishers. Mitigations: §5.6, §6.2–6.4 and T-30..T-38. Existing `evt.>` subscribers, durables and hooks start receiving
  `evt.pulse.state.changed.*` (up to 86 400 events per day per busy state); the release notes say so.

### 9.2 GOAL.md additions (recorded by ADR-0043)

- §2 scope item 13 "States"; states added to the list of pulsed-owned SQLite state in §1.
- §5 definition **State**; the **HTTP token** definition gains `state` read grants.
- New area **PL-STATE**: 001 definitions and naming; 002 SQLite storage; 003 engine (shared ordered consumer, cover cap,
  atomic checkpoint, deterministic replay); 004 expression sandbox and limits; 005 backfill; 006 TTL; 007 protected
  read (`state` grant, one name or a pattern; the never-expiring extension); 008 public read (double opt-in, identical
  404s, rate limit, no-store); 009 change notifications on `_sys.state.<name>`; 010 admin API, permissions and audit;
  011 dashboard page; 012 metrics; 013 reducers (`state` and `trigger` in the environment); 014 time-windowed
  aggregates (60 buckets, ≤ 7 d, limits); 015 decay ticks (engine time, bucket boundaries); 016 window rebuild and
  catch-up; **017 change events in `EVENTS`** (B); **018 configurable limits** (C).
- PL-ING-001 extends the never-expiring rule to narrow `state` grants (A); PL-ING-007 points to PL-STATE-007/008.
- TEST_STRATEGY: PL-STATE needs U (sandbox limits, cover, semantics tables, never-expiring scope, coalescing, fuzz) + I
  (embedded NATS: exactly once over crash and restart, backfill, TTL, reconfiguration, ticks, both change paths, the
  reserved-subject deny; the read matrix with headers and identical 404s) + S (tick latency and memory at the default
  limits) + E (States page, token grant).
- PLAN: milestone M17 and the PL-STATE checklist (all open); PL-ING-001 reopened until S6 implements the extension.

### 9.3 Threat model additions

Recorded in `docs/THREAT_MODEL.md` with their requirement IDs; T-29 now also mentions `state` grants.

| ID | Threat | Adversary | Controls | Residual risk |
|---|---|---|---|---|
| T-30 | A public state discloses personal activity (presence, routines) | ADV-1 | Double opt-in (`PULSE_STATES_PUBLIC` and per state), re-authentication to make public, explicit `value` mapping (null by default, lint for whole payloads), timestamps hidden by default, UI warning, audit of visibility changes | Anyone can poll the value and infer transition times. |
| T-31 | Forged events flip a state others rely on | ADV-3 (e.g. a leaked never-expiring publish token) | Narrow publish grants (ADR-0042), revocation, rules can check `source`/`type`, audit | A state is as trustworthy as its least-trusted publisher. |
| T-32 | Crafted payloads make expressions slow or memory-hungry | ADV-3 | Node limit, VM memory budget, payload parse cap 64 KiB and depth 32, no regex from data, builtin allowlist (each with complexity and charge; hazardous ones replaced by bounded, sorted or capped versions), per-builtin adversarial tests, deterministic cost budget with a 40 ms deadline backstop, slow-evaluation metric, fuzz test | An inefficient definition written by the operator can be slow within those bounds. |
| T-33 | Enumeration and polling floods of `/api/v1/states` | ADV-1 | Identical 404s for missing, protected and switched-off, a 2 req/s per-IP bucket on top of the listener's, bans, in-memory reads, no names in metric labels | Names of public states are guessable; their values are public by design. |
| T-34 | A CDN caches a state and serves it to the wrong reader | ADV-1 | `Cache-Control`, `CDN-Cache-Control` and `Cloudflare-CDN-Cache-Control` `no-store`, `Vary: Authorization` | A Cloudflare rule that overrides origin headers ("cache everything" with an edge TTL) would still cache; the operator guide says so. |
| T-35 | State and window cost: many states, a flood of events or keys inflates memory, tick load, backfill I/O or the cover | ADV-3 (publish token) or a mistaken definition | `PULSE_STATES_MAX` (4096) and `PULSE_STATES_MAX_WINDOWS` (1 024) with a documented worst case, fixed 60 buckets per window regardless of rate, 256-key cap with eviction, 4 windows per state, ticks only at boundaries where buckets expire, a 256-subject cover cap, one catch-up at a time capped at 200 000 messages / 60 s, memory and tick-latency metrics | A flood can saturate a `distinct` (lower bound, flagged) or skew a count the attacker can publish to anyway (T-31); raised limits need a memory budget. |
| T-36 | Leaked never-expiring token with `state` grants reads protected states forever (A) | ADV-3 | Only narrow `state` grants qualify (literal name, or ≥ 2 tokens with a literal first token other than `pulse` and no `>`), no `subscribe`/`request`, publish rule unchanged; 404 outside the grants, revocation, 401 → ban, CIDRs, last use, audit | The holder reads the named states (and, with a pattern, states created later under it) until revoked. |
| T-37 | Protected values disclosed through change events in `EVENTS` (B) | ADV-3 (subscribe grants covering `evt.pulse.state.changed.…`, e.g. `evt.>`) | Per-state `change_events` switch, editor warning, name in the subject so grants can be narrowed, only the mapped value in the event | With the default (on), every `evt.>` reader sees every state's value. This is accepted because a value derives only from `evt.>` events plus time: a reader whose grants cover the change event through `evt.>` already holds every input; the new exposure is limited to grants covering `evt.pulse.…` without the source subjects (e.g. `evt.pulse.>`), which are deliberate. Volume: a state on a busy subject or a busy 1-minute window can emit up to 86 400 change events per day; existing `evt.>` hooks and durables start receiving them after the upgrade (release notes). |
| T-38 | Forged change events, feedback loops or `EVENTS` growth (B) | ADV-3 | `evt.pulse.state.>` reserved (fixed publish deny, 403 on HTTP publish and on the request bridge, `publish`/`request`/`reply` grants, hooks and filters refused), engine skips it, ≤ 1 event per state per second, `Nats-Msg-Id` de-duplication, retention-horizon alerts | At the worst case change events push old history out sooner; the forecast shows it. |

## 10. Task breakdown

Tiers: **hard** = risky core (engine, security, ADR); **medium** = API, UI, docs; **light** = mechanical.

| # | Title | Tier | Repo | Depends on | Acceptance |
|---|---|---|---|---|---|
| S1 | ADR-0043 and GOAL / THREAT_MODEL / TEST_STRATEGY / PLAN updates | hard | go-pulse | operator answers (§11, given 2026-11-30) | ADR-0043 labeled security-relevant, recording the operator's answers (defaults, A, B, C); design doc updated, no open questions; PL-STATE-001..018 plus the scope and definition rows, PL-ING-001 (A) and PL-ING-007 notes in GOAL; T-30..T-38 and T-29 in THREAT_MODEL; PL-STATE obligations in TEST_STRATEGY; a PLAN §5 row and §6 checklist; docs only. |
| S2 | `internal/states/expr`: sandboxed compile and evaluate | hard | go-pulse | — (parallel with S1) | expr-lang pinned in go.mod; typed environment per §5.3 incl. `state`, `trigger`, `window` and the window-expression env without `window`; `merge`/`omit` helpers; window `where`/`value`/`key` result checks; MaxNodes, AsBool, disabled builtins, memory budget, literal-only regex, JSON conversion with size and depth caps; one test per limit; a fuzz target (run 30 s in CI) asserting < 50 ms per evaluation; govulncheck clean. |
| S3 | Migration 0011 and the definitions store | medium | go-pulse | S2 | Migration (all six tables of §3, incl. `state_windows`, buckets and keys, `change_events`, `revision`/`published_rev`) plus a `migrate_test` case; window definition validation (names, 60 s…7 d multiple of 60, 4 per state, `PULSE_STATES_MAX_WINDOWS` in total) and `def_hash`; `states.Service` Create/Get/List/Update (version)/Delete/Reset with name grammar, reserved `pulse.`, filter validation (refusing filters inside `evt.pulse.state.>`), `PULSE_STATES_MAX` (default 4096, 1…16 384) and `PULSE_STATES_MAX_WINDOWS` (default 1 024) parsed from config with range checks and enforced (422; lowering a limit deletes nothing) and refusal of public while the switch is off; audit entries per §7; unit tests. |
| S4 | Engine: shared ordered consumer, cover, evaluation, atomic commit, TTL, notifications, change events in EVENTS | hard | go-pulse | S2, S3 | `coverFilters` table tests (subsumption, partial overlap, the `evt.>` warning, the 256-subject cap with thousands of filters); embedded-NATS tests for the §4.1 semantics incl. clear-wins, a crash between window and commit replaying to identical values, restart resume, checkpoint ahead/behind the stream, reconfiguration on filter change, TTL by sweeper and on read, `_sys.state.<name>` published only after commit; **change events (§5.6, decision B):** `evt.pulse.state.changed.<name>` with `pulse.state.changed.v1` stored in EVENTS after commit for states with `change_events`, ≤ 1 per state per second (coalesced to the latest), `Nats-Msg-Id` `state-<id>-<revision>`, re-publish of the latest value when `published_rev < revision` after a crash or failed publish, none with `change_events: false`, the engine skipping `evt.pulse.state.>` even under an `evt.>` cover (no loop); **reserved subject:** `evt.pulse.state.>` in every client's fixed publish denies (generator golden tests updated; existing clients receive it; a client with `evt.>` publish is refused), 403 on HTTP single and batch publish **and on `POST /api/v1/request/{subject}`** (a token with a `request` grant on `evt.>` is refused there), 422 for `publish`/`request`/`reply` grants (tokens and clients), inbound hooks and state filters there; **exactly once around ticks, TTL and reset (§5.2):** a tick, TTL sweep or reset flushes the pending event window with its checkpoint first (crash tests injected between the pending window and each of them replay to identical values, no event applied twice), TTL, ticks and resets do not run while the engine lags (`num_pending > 0`) but **do** fire while unrelated subjects keep publishing (test: decay and TTL on time with a busy unrelated subject), and engine time is the newest processed stream time while lagging; metrics; `-race` and goleak clean; stops within 20 s. |
| S4W | Windowed aggregates: buckets, distinct keys, decay ticks | hard | go-pulse | S4 | §5.7.1–5.7.3: 60 aligned buckets per window, upserted with values and checkpoint in one transaction and pruned there; distinct map with 256-key cap, eviction and `overflow`; engine time = max(wall, newest stream time) with an injectable clock; min-heap of expiry boundaries, ticks only where a bucket or key leaves, `value` re-evaluated with `trigger == 'tick'`; tests with a fake clock: (c) decays to 0 exactly at the boundary after `duration`, no tick when nothing expires, clock step back does not re-grow a window, crash before a tick's commit repeats identically, restart after downtime processes the backlog with no tick and does one catch-up tick at `engine_now` only once caught up (the result equals a live run over the same events), a tick never commits over pending event effects (crash between them replays identically); **decay and TTL still fire while other subjects keep publishing** (caught up means the filtered consumer's `num_pending == 0`, no `last_seq` comparison; test with a steady publisher on unrelated subjects); examples (a)–(d) of §4.3 as table tests; the window memory estimate metric; benchmark: 1 024 busy 1-min windows (the default total) keep tick latency p99 < 100 ms, and memory at the default limits stays within the documented worst case (§5.5); `pulse_state_memory_bytes`. |
| S5 | Backfill: `GetLastMsgsFor` (`last`), time-range catch-up (`replay`, window rebuilds) | hard | go-pulse | S4, S4W | Create, enable and filter or rule changes backfill from the newest message per subject ≤ checkpoint, in sequence order, with no gap or double processing against the live consumer (test with concurrent publishes); TTL applied; the 1 000-subject cap reported; `backfill: none` honored; the admin-triggered path works. Catch-up per §5.7.4: `replay` rebuilds the (b) counter exactly from a 7-day range; a window definition change rebuilds only that window; hand-over at the checkpoint with concurrent publishes applies every sequence exactly once; discarded history sets `partial` and `complete_from`; over the 200 000-message cap the start moves forward (num_pending-guided) so the *newest* events are complete, `complete_from` is the new start, and the hand-over still happens at the checkpoint (a 60 s overrun restarts with a halved span, at most 3 times, then the window is committed `partial` with `complete_from` = where its data starts, an error badge and `pulse_state_backfill_failures_total`); a re-save cancels a running catch-up; at most one catch-up consumer at a time. |
| S6 | Read API, narrow `state` grants (incl. never-expiring tokens), `_sys.state.>` grant, `PULSE_STATES_PUBLIC` | hard | go-pulse | S3 (S4 for real values; a stub snapshot is enough to start) | `ActState` valid on tokens only, ignored by the generator (golden tests unchanged), refused on clients; `_sys.state.>` subscribe grantable and **subscribe-only** (`publish`/`request`/`reply` on `_sys.state.` give 422 for clients and tokens, test for each action; the `_sys.alert.` gap is a separate task); **only never-expiring tokens** refuse `pulse` as the first token of a `state` grant (expiring tokens may read `pulse.*` states; test both); `state` grant subject is one name or a pattern (validated against the name grammar with wildcards; several grants allowed); **never_expires extension (decision A):** `CheckNeverExpiresScope` accepts narrow `state` grants (literal name, or no `>`, ≥ 2 tokens, literal first token) beside the unchanged publish rule, state-only tokens qualify, `subscribe`/`request`/other actions and `>`, `*`, `car.>`, `*.x` state grants still give 422 naming the grant (table tests incl. every ADR-0042 case unchanged), API test creating and using such a token, dashboard never-expires option follows the rule; both routes; config documented, default false; a read-matrix test (the §6.3 table: missing/protected/public × switch on/off × no `Authorization`, invalid, valid-without-grant, valid-with-grant) gives 200/401/404 per cell with byte-identical 404 bodies (no header → 404 for everything but a served public state; invalid token → 401 even for a missing state); §6.4 headers; ETag/304; the 2 req/s bucket; only 401 feeds bans (no header and no-grant 404s do not); public OpenAPI regenerated. |
| S7 | Admin API: CRUD, reset, backfill, dry run; permissions | medium | go-pulse | S3, S4, S5 | §7 operations (list paged) with permissions and re-authentication mapped (`TestEveryOperationHasARule` passes); roles get states.read/write per §7 (roles test); dry run against supplied and latest events within the explorer budgets, including window values per event and a simulated tick; admin OpenAPI and UI types regenerated; API tests incl. 409/412/422. |
| S8 | Dashboard States page and the `state` token grant | medium | go-pulse | S6, S7 | Page per §7 (list, editor with up to 4 window rows, the `change_events` switch with the warning for protected states, test panel, detail with per-window aggregates and partial/overflow/backfilling badges, reset, backfill), public gated by the server switch with the warning; the token form offers `state` (name or pattern) and keeps **Never expires** available for narrow `state` grants; vitest; Playwright: create a state, publish the two events, see the value flip, read it through the public route. |
| S9 | Documentation and changelog | medium | go-pulse | S6, S7 (S8 for screenshots) | docs/API.md (public and admin); site: new `operators/states.md` (concepts, expression reference, the car example, the four shapes of §4.3 with the reducer tick guard, window precision and decay, change events in EVENTS and their `subscribe` exposure, never-expiring tokens with `state` grants, privacy warning, Cloudflare caveat), `clients/http.md` (reading states), configuration reference (`PULSE_STATES_PUBLIC`, `PULSE_STATES_MAX` with the per-state memory figure, `PULSE_STATES_MAX_WINDOWS`), the envelope/subject docs (`evt.pulse.state.changed.<name>`, `pulse.state.changed.v1`, reserved for pulsed), security page, metrics reference; CHANGELOG under Unreleased, including the upgrade note that existing `evt.>` subscribers, durables and outbound hooks start receiving `evt.pulse.state.changed.*` (and how to exclude them); no requirement or ADR IDs in user-facing docs (ADR-0039). |
| S10 | Provider: client, `pulse_state` resource and data source | medium | terraform-provider-pulse | S7 merged; a pinned go-pulse commit | Schema per §8 (incl. `change_events`) with validators (incl. the `window` block: unique names, duration range and multiple of 60, ≤ 4; `backfill_seconds`), JSON semantic equality for `initial`, import by ID, CRUD with version; acceptance tests against the pinned pulsed (create, rename, visibility and rule updates, adding/changing/reordering windows, import, delete); generated docs and example; CHANGELOG. |
| S11 | Provider: grant validation for `state` and `_sys.state.` | light | terraform-provider-pulse | S6 merged | `pulse_http_token` accepts action `state` (documented as a state name or pattern) and `never_expires` with narrow `state` grants, and **refuses `pulse` as the first token of a `state` grant on a never-expiring `pulse_http_token`** (expiring tokens allowed; unit test); `pulse_client` accepts `_sys.state.` subscribe subjects and refuses `publish`/`request`/`reply` under `evt.pulse.state.` and under `_sys.state.`; unit tests; one acceptance test with a `state` grant. |
| S12 | End-to-end check of the use case and release notes | light | go-pulse | S4–S9 | Scripted on the dev stack: a never-expiring publish-only token and a public `car.driving` state; POST started/stopped; GET shows `active` true/false within 1 s; the protected variant needs a `state` token, and a never-expiring token with a `state` grant on `car.driving` reads it; each change appears in EVENTS as `evt.pulse.state.changed.car.driving` (seen by a `subscribe` token); a (c) window state with a 1-minute window returns to 0 within 1 min + 1 s of the last event without new events; a (b) counter after a restart keeps its value; results recorded; v0.1.8 notes call out the security-relevant change and the new `evt.pulse.state.changed.*` events reaching existing `evt.>` subscribers, durables and hooks. |

Order: S1 ∥ S2 → S3 → S4 → S4W → (S5 ∥ S6) → S7 → (S8 ∥ S9) → S12. S6 does not need S4W. Provider: S11 after S6, S10 after S7. S6 may start
after S3 with a stub snapshot. ADR-0043 is accepted; **S6's public path must not merge before its read-matrix tests pass.**

Expensive to undo: the change-event subject and type (`evt.pulse.state.changed.<name>`, `pulse.state.changed.v1`: stored
events are history that consumers depend on), the SQLite schema (forward-only migrations: get S3 right; the bucket key `floor(stream_ms / width)` and the fixed 60 buckets are baked into stored rows), the public URL and response document
(public API versioning, PL-API-005), and the grant action name `state` (stored in token rows). The rest is internal.

## 11. Product questions (resolved)

All questions were resolved by the operator on 2026-11-30: the recommended defaults were accepted, except Q3 (decision
A), Q4 (decision B) and Q9 (decision C), which changed as shown; Q19's total was rescaled with C. The sections above
already reflect every answer. No question is open.

| # | Question | Decision |
|---|---|---|
| Q1 | Dotted names (`car.driving`) instead of subjects like `svc.car.driving.state`? | Default accepted: Yes: names, not subjects (§2). |
| Q2 | Public reads behind a server switch `PULSE_STATES_PUBLIC` (default off) plus a per-state flag? | Default accepted: Yes, double opt-in; the deployment turns the switch on. |
| Q3 | May a never-expiring token carry a narrow `state` read grant (a phone widget reading a protected state)? | **Changed (A): yes.** A `state` grant is one name or a pattern, like publish grants; a never-expiring token may carry `state` grants that are a literal name or a pattern without `>` of at least 2 tokens with a literal first token (never `pulse`), besides its unchanged narrow publish grants; no `subscribe`/`request` (§6.2, ADR-0043, T-36). |
| Q4 | Also persist state changes as events in `EVENTS` (`evt.pulse.state.changed.<name>`)? | **Changed (B): yes.** Every change is also a stored event `evt.pulse.state.changed.<name>` of type `pulse.state.changed.v1`, readable with ordinary `subscribe` grants, per state switchable (`change_events`, on by default), ≤ 1 per state per second, subject reserved for pulsed; the core `_sys.state.<name>` notification stays (§5.6, T-37, T-38). |
| Q5 | Filters on user streams, not only `EVENTS`? | Default accepted: `EVENTS` only for v0.1.8 (one consumer); other streams later. |
| Q6 | CORS on public reads (browser widgets on other origins)? | Default accepted: Off; a per-state `cors` flag later if needed (`*`, GET only, no credentials). |
| Q7 | Disable a state automatically after many consecutive evaluation errors? | Default accepted: No: keep the last good value, show a badge, expose a metric that alert rules can use. |
| Q8 | Timestamps (`since`, `changed_at`, `expires_at`) in public responses? | Default accepted: Off by default (`public_times`), on per state. |
| Q9 | Limits: 100 states, 8 filters, 4 KiB values, 2 req/s per IP for public reads? | **Changed (C):** the state count is configurable, `PULSE_STATES_MAX`, **default 4096** (1 … 16 384); windows in total `PULSE_STATES_MAX_WINDOWS`, default 1 024; the memory estimate is rescaled (≈ 92 MiB worst case at the defaults when this was decided; with the separate program budget about 124 MiB, §5.5). 8 filters, 4 KiB values and 2 req/s per IP stay. |
| Q10 | `set` and `clear` both true for one event? | Default accepted: Clear wins. |
| Q11 | A manual "set this value now" override besides reset? | Default accepted: Reset only for now; a manual value is a second, audited write path to add later. |
| Q12 | SSE watch, NATS read path or CLI in v0.1.8? | Default accepted: No: GET plus `_sys.state` notifications in v0.1.8; the rest as follow-ups (§6.5). |
| Q13 | Does v0.1.8 wait for the whole feature? | Default accepted: Release v0.1.8 when S1–S9 (incl. S4W) and S12 are done; the provider (S10, S11) releases right after against the tagged image. If windows threaten the date, ship S4W as v0.1.9 with the schema already in 0011. |
| Q14 | Window storage: incremental buckets (60 per window) instead of an exact per-event buffer or reading JetStream per evaluation? | Default accepted: Yes, buckets (§5.7.1): fixed cost regardless of event rate. |
| Q15 | Is a trailing edge precise to 1/60 of the window acceptable (10 s on 10 min, 24 min on 1 d)? | Default accepted: Yes. If not, raise to 120 buckets (doubles memory) rather than an exact buffer. |
| Q16 | Maximum window 7 days? | Default accepted: Yes; longer horizons belong to rollups and dashboards. |
| Q17 | Should states read other states' values (e.g. `states['spaces.active']`)? | Default accepted: No for v0.1.8: one state per definition, combine inside one state with windows and reducers (§4.3 d). |
| Q18 | Reducer backfill: `replay` over at most 7 days, with counters older than that coming out low? | Default accepted: Yes, with the UI explaining it; reset if a counter drifts. |
| Q19 | Window caps: 4 per state, 200 total, 256 distinct keys? | Yes, with the total rescaled by C: 4 per state, `PULSE_STATES_MAX_WINDOWS` (default 1 024) in total, 256 distinct keys. |
| Q20 | Should a tick also re-run `set`/`clear` (e.g. "clear when the 10-minute count is 0")? | Default accepted: Not in v0.1.8: TTL covers "no events for X"; a state that must flip on a window threshold expresses it in `value` (`{'busy': window.x.count > 0}`). Revisit with a `tick_clear` expression. |
