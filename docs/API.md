# HTTP APIs

> Specs are generated from code: `make api` writes `api/admin.openapi.json` and `api/public.openapi.json`
> (OpenAPI 3.1) and the UI's TypeScript types; CI fails on drift.

## Listeners

| Listener | Default bind | Base path | Who |
|---|---|---|---|
| admin | `127.0.0.1:8080` (published on host loopback only) | `/api/admin/v1` + the dashboard at `/` | Signed-in users through `ssh -L 8080:127.0.0.1:8080 <vps>`; the CLI with a personal access token |
| public (dashboard host) | with `PULSE_ADMIN_PUBLIC=true` | `/api/admin/v1`, `/auth/*` + the dashboard | Signed-in users through Cloudflare |
| public | `:8443` (443 via Cloudflare, AOP mTLS in prod) | `/api/v1`, `/hooks/*`, `/ws`, `/healthz` | Tools with HTTP tokens, webhook senders, browsers |
| metrics | `127.0.0.1:9464` | `/metrics`, `/healthz`, `/readyz`, `/internal/v1/bans` | Alloy, container healthcheck, banagent |

Every other path on the public listener returns 404. The public listener applies a per-IP token bucket (20 req/s,
burst 40) and body limits (1 MiB API, 5 MiB hooks).

## Authentication

Every admin operation needs a signed-in user and the permission `internal/api/permissions.go` names for it.

- **Browser sessions:** `POST /auth/login` (then `/auth/mfa` or TOTP enrollment), SSO through `/auth/oidc/{provider}/start`.
  The session cookie is `__Host-pulse_session` on https and `pulse_session` on the plain-http loopback listener.
  `GET /auth/me` returns the user, permissions and the session's `csrf_token`.
- **Personal access tokens:** `Authorization: Bearer pulse_pat_…`; no CSRF token needed. Accepted on the loopback
  listener, and on the public dashboard host only with `PULSE_ADMIN_PUBLIC_TOKENS=true` and from the token's own networks.
- Errors carry a stable `code`: `unauthorized`, `reauth_required` and `mfa_required` (confirm with `POST /auth/reauth`
  or an SSO step-up, then retry), `forbidden`, `invalid`, `conflict`, `precondition`, `rate_limited`, `unavailable`.

Sign-in and account: `/auth/config`, `/auth/login`, `/auth/mfa`, `/auth/logout`, `/auth/reauth`, `/auth/reauth/totp`,
`/auth/recover`, `/auth/setup`, `/auth/invitations/{token}/accept`, `/auth/reset/{token}`, `/auth/me`, `/account/sessions`,
`/account/password`, `/account/totp/begin|confirm`, `/account/recovery-codes`, `/account/identities`, `/account/tokens`.
Administration: `/users`, `/users/{id}` (+ `/reset-link`, `/sessions`, `/identities`, `/link-invite`, `/clear-throttle`,
`/tokens`), `/invitations`, `/sso/providers` (+ `/mappings`, `/test-result`), `/sso/settings`.

## Conventions

- JSON bodies; errors are RFC 9457 problem details (`title`, `status`, `detail`, `errors[]`). 5xx responses never
  include internal error text (it is logged).
- Admin writes (`POST`, `PUT`, `PATCH`, `DELETE`) with a session require the session's CSRF token in `X-Pulse-CSRF` and a
  same-origin `Origin`.
- The admin listener only accepts `Host` values `127.0.0.1`, `localhost`, `::1` and `PULSE_ADMIN_HOSTS`; anything else
  gets 421. This guards against DNS rebinding: a web page that resolves its own hostname to 127.0.0.1 cannot use your
  browser and the SSH tunnel to reach the admin API.
- Destructive admin calls take `?confirm=<name>` repeating the target's name.
- Live data uses SSE: `event` messages carry `id: <stream seq>`; reconnect with `Last-Event-ID` to resume. A comment
  keepalive is sent every 20 s (Cloudflare closes idle connections after 100 s).

## Admin API

| Method | Path | Purpose |
|---|---|---|
| GET | `/system/info` | Version, commit, profile, NATS connection and server stats (VARZ), JetStream usage (`jetstream.storage` is uncompressed message bytes, the figure `max_storage` limits), on-disk store size and filesystem size/free (`disk`), pulsed runtime |
| GET | `/system/connections` | NATS connections across accounts (SYS, APP), busiest first (`sort`, `limit`) |
| GET | `/system/slow-consumers` | `system.read`. The server's slow consumer count (`total`, `by_kind`) and `events`: connections it closed as slow consumers, newest first, read from its closed connection list (`time`, `kind`, `reason`, `pending_bytes`, `connection_name`, `client_id`/`client_name` when the connection authenticated as a Pulse client, `ip`, `subjects`). The list is a bounded ring (`max_closed_clients`) and holds client and leaf connections only, so a count can exceed its events (routes, gateways, aged-out entries). `limit` (default 50) |
| GET | `/system/certificates` | Internal CA, NATS leaf, Let's Encrypt, origin and AOP CA certificates (names, issuer, serial, expiry, days left) plus ACME status when enabled |
| GET | `/streams` | Streams in the APP account (`kind`: stream, kv, object; `managed` for EVENTS and blobs) |
| GET/PUT/DELETE | `/streams/{name}` | Read, update, delete a user stream (EVENTS and blobs are managed) |
| POST | `/streams` | Create a user stream; subjects may not overlap `evt.>`, `_sys.>`, `$…`, `_INBOX.>` |
| GET | `/streams/{name}/consumers` | Consumers with pending/ack-pending/redelivery counts |
| GET/PUT | `/streams/{name}/consumers/{consumer}` | Read / create or update a durable pull consumer (explicit ack; body: `description`, `filter_subjects` 1–16, `deliver_policy`, `opt_start_seq`, `opt_start_time`, `ack_wait_seconds`, `max_deliver`, `max_ack_pending`). Not on KV/object backing streams (422) or consumers pulsed created (409); immutable changes such as the deliver policy are refused (422) |
| DELETE | `/streams/{name}/consumers/{consumer}` | Delete a consumer (`?confirm=`) |
| GET | `/events` | Explorer page (see below) |
| GET | `/events/{stream}/{seq}` | One event |
| GET | `/events/export` | Export the Explorer's filtered events as NDJSON or CSV, capped and audited (ADR-0052) |
| GET, POST | `/explorer/views` | Saved Explorer views of the signed-in user (ADR-0052) |
| PUT, DELETE | `/explorer/views/{id}` | Rename or replace a view; delete it |
| GET | `/tail` | Live tail (SSE) |
| POST | `/events` | Publish one event as the operator (subject grammar enforced, audited) |
| POST | `/events/delete/preview` | What deleting events would delete (`events.delete`): body `{filter, before?, keep?}`; `events`, `subjects[]` (`subject`, `stored`, `deleted` except with `before`), `subjects_total`, `truncated` (more than 1,000). Reads counts only (ADR-0056) |
| POST | `/events/delete` | Delete events of `EVENTS` by subject filter (`events.delete`, administrators, recent sign-in with MFA; `?confirm=<filter>`): `filter` within `evt.>`, optional `before` (time) or `keep` (newest N per subject), `all_events: true` for a filter with only wildcards after `evt`. Corrects rollups and the subject index (ADR-0056). Answers `deleted`, `subjects_removed`, `batches`; 409 while another deletion, a backup, prune or restore runs; 504 if the scan stopped early (batches already deleted are corrected; repeat); `before` must not be the zero time; audited `events.delete.start` then `events.delete` |
| GET | `/overview` | KPIs, top domains/types/subjects, disk forecast, subject index stats |
| GET | `/throughput` | Time series: `range` 1h/24h/7d/30d/1y, `dim` total/type/p1–p4, `top` N keys |
| GET | `/subjects/tree` | One level of the subject tree below `prefix` |
| GET | `/subjects/info` | One indexed subject with sampled JSON keys |
| GET/POST | `/clients` | List clients (with live connection counts) / create a client and return its `.creds` once |
| GET/PUT/DELETE | `/clients/{id}` | Read / update name, description, tags (optimistic `version`) / delete a revoked client's record so the name can be reused (412 while not revoked; the revocation stays in force) |
| PUT | `/clients/{id}/grants` | Replace grants (no new creds; NATS reconnects live sessions). At most 256 grants per client (HTTP tokens: 64); all clients share one account size limit (roughly 1,400 durable grants in total) and a change over it is refused with 422 |
| POST | `/clients/{id}/rotate` · `/revoke` · `/kick` | New creds (old revoked) · permanent revoke · disconnect |
| GET | `/clients/{id}/connections` | Live connections from CONNZ |
| GET/POST | `/tokens` | List / create an HTTP token (secret returned once). `expires_in_days` (default 365, max 3650) or `never_expires: true` (exclusive; ADR-0042): only narrow grants qualify, else 422 naming the grant: publish grants whose subjects start with literal `evt.<domain>.<entity>`, have at least 4 tokens and no `>` (`*` only from the 4th token on), and `state` grants that are one state name or a pattern without `>` whose first token is literal and not `pulse` (`car.driving`, `car.*`, `home.*.open`; ADR-0043). A never-expiring token returns `never_expires: true` and no `expires_at` |
| POST | `/tokens/{id}/revoke` | Revoke a token |
| DELETE | `/tokens/{id}` | Delete a revoked or expired token so the name can be reused (412 while active) |
| GET | `/states/engine` | States engine health (`states.read`): running, caught up, lag and checkpoint, evaluated, error, slow and aborted counters since pulsed started, and memory estimates. These are the values the `pulse_state_*` metrics report. 503 when the engine is not running |
| GET | `/states/keys` | Public keys that verify state change events and notifications (`states.read`; the same list is public at `/api/v1/state-keys`): `header`, `keys[]` (`id`, `algorithm` Ed25519, `public_key` base64url, `current`) |
| GET/POST | `/states` | List states (`states.read`; `limit` default 100, at most 500, `cursor` from the previous page's `next`; the page carries the configured `limits` and what is in use) / create a state (`states.write`; creating or editing a public state, or changing its visibility, needs recent authentication; `PUT` on `/states/{id}` replaces the whole definition, so a body that omits `change_events` or `enabled` sets them back to their default, true, which for a protected state publishes its value into EVENTS again). Errors: 422 for an invalid definition (with the compiler's message, or a limit: `PULSE_STATES_MAX`, `PULSE_STATES_MAX_WINDOWS`, the expression budget, public while `PULSE_STATES_PUBLIC` is off), 409 when the name is taken |
| GET/PUT/DELETE | `/states/{id}` | Read a state: definition, committed value with its source event and error counters, `backfilling` and `current.backfill_note`, and `window_status[]` (aggregates per window with `partial`, `complete_from`, `overflow`) / replace the definition with the `version` you read (412 when it changed; creating or editing a public state, or changing its visibility, needs recent authentication) / delete (`?confirm=<name>`) |
| POST | `/states/{id}/reset` | Clear a state to its initial value now (409 while it is being backfilled) |
| POST | `/states/{id}/backfill` | Re-derive a state from history (202; the engine runs it in the background, `backfilling` is true meanwhile; 422 for a disabled state) |
| POST | `/states/test` | Dry-run an unsaved definition (`states.read`): against a sample `event`, or the newest events matching its filters (at most 20, read under the explorer's budgets, needs `events.read`). Returns per event the `clear`/`set` results, the outcome, the value and the windows after it, and a simulated tick when the newest event leaves each window. Nothing is stored, published or audited, and no metric counts it. Its compile is bounded: the regular expressions of a definition share one budget (also enforced on create and update), at most two dry runs run at once (429 with `Retry-After` otherwise) and the 3 s deadline covers the compile |
| GET | `/audit` | Audit log, newest first; filters `action` (exact or `prefix.`), `actor`, `target`, `result`, `since`, `until`, `before_id` |

### MCP apps (ADR-0049)

| Method | Path | Purpose |
|---|---|---|
| GET | `/mcp/apps` | Whether MCP and OAuth are on, the MCP URL, the scopes apps can ask for, and the registered apps with their active connections (`clients.read`) |
| GET | `/mcp/requests?req=` | An app's pending authorization request for the consent page: app name and URI (self-asserted), redirect host, requested scopes, expiry, `can_approve` (any signed-in user; 404 when unknown or expired) |
| POST | `/mcp/requests/approve` | `{req, grants, tools?}`: approve with grants within the requested scopes, and optionally set the app's tool allowlist (`{all: true}` or `{all: false, tools: [...]}`; absent keeps it); returns `redirect_to` with the code (`clients.write` and recent authentication; 422 for grants beyond the scopes or unknown tools) |
| POST | `/mcp/requests/deny` | `{req}`: deny; returns `redirect_to` with `error=access_denied` |
| POST | `/mcp/connections/{id}/revoke` | Disconnect one connection; its tokens stop at once (`clients.write`) |
| DELETE | `/mcp/apps/{id}` | Delete an app and end all its connections; its tokens are kept as tombstones, refused without feeding the ban detector, until they would have expired (`clients.write`) |
| PUT | `/mcp/apps/{id}/tools` | `{all}` or `{all: false, tools}`: the MCP tools the app may list and call, from its next call (`clients.write`; ADR-0055) |
| PUT | `/mcp/tokens/{id}/tools` | The same for an HTTP token used as an MCP bearer token; the token API is unaffected (`clients.write`) |

### Explorer (`GET /events`)

Query: `stream` (default EVENTS), `subject` (repeatable, wildcards), `dir` (`backward` = newest first, default;
`forward`), `start_seq`, `start_time`, `end_time`, `to_seq`, `limit` (1–500), `type` (exact, or `(untyped)`), `header`
(`key=value`, repeatable), `contains` (payload substring), `json_path` + `json_value`, `cursor`.

The bounds work in both directions. Times are stream time (when NATS stored the event), inclusive, not the `ce-time`
header; sequences are stream sequences, inclusive.

- `start_time`: forward, the first event to read (not together with `start_seq`, which gives 400); newest first, the
  oldest event wanted.
- `start_seq`: forward, the first sequence to read; newest first, the newest sequence to read (the scan goes down from it).
- `end_time` and `to_seq`: nothing newer than them is read.
- `start_time` after `end_time`, or a forward `start_seq` after `to_seq`: 422.

Response: `events[]`, `next` (opaque cursor bound to the filters and bounds; reusing it with other filters is a 400), `scanned`,
`scanned_bytes`, `scanned_seq` (the last sequence the scan covered, in scan direction: the highest going forward, the
lowest newest first; 0 when nothing was scanned), `partial` + `reason` (`msgs`, `bytes`, `time`) when the scan budget
(50k messages, 64 MiB, 3 s) ran out before the page filled — continue with `next`. At most 4 queries run at once (429 otherwise).

Each event: `stream`, `seq`, `subject`, `stream_time`, `size` (bytes of subject, headers and payload), `headers`, `data` +
`encoding` (`utf8` or `base64`), envelope fields (`id`, `type`, `source`, `content_type`, `event_time`), `untyped`,
`subject_valid`, `blob`, and for subjects under `evt.pulse.state.>` `verified` (whether pulsed's state change
signature verifies; the live tail returns the same).

An event whose stored header block is malformed cannot be read through the server's direct get (a publisher with a raw
connection can store one). It does not fail the page: it is listed in place as a placeholder with `undecodable: true`,
a `reason`, and only `seq`, `subject`, `stream_time` and `size` (the subject length) set; `headers` and `data` are
empty. A placeholder is only listed when no content filter (`type`, `header`, `contains`, `json_path`) is set, since there
is nothing to test it against, and it counts toward `limit` and the scan. The client replay (`/api/v1/events`) lists
it the same way. `GET /events/{stream}/{seq}` for that one event answers 422 (the MCP `get_event` answers "event
not found"); the neighbouring events are unaffected. Placeholders are skipped by the state dry run. A start or end time
that falls on such an event is resolved from its stored time, so it does not fail the page either. Known gap: a query
with two or more subject filters going forward is read through a consumer, which hands over an event with a malformed
header block without its headers and does not mark it; use one subject filter, or read newest first, to get the
placeholder.

### Live tail (`GET /tail`)

Query: `stream`, `subject` (repeatable), `since` (stream time: replay from there before going live), `from_seq`
(stream sequence: replay from there before going live; not together with `since`), and the Explorer's content filters:
`type`, `header` (`key=value`, repeatable), `contains`, `json_path` + `json_value`. Header: `Last-Event-ID` (resume
after that sequence; it wins over `from_seq` and `since`).

The filters use the Explorer's matching and run before the rate limit, so events that do not match are skipped and never
counted as dropped. A bad filter, `since` with `from_seq`, or `json_path` without `json_value` (or the reverse) answers
422 before the stream opens. At most 10 sessions; 200 events/s per session — excess events are dropped and reported in a
`notice` (`dropped`, `reason`: `rate` or `slow_client`).

### Rollups

Counts come from headers-only consumers and are committed every 10 s together with the consumer checkpoint
(exactly once). Minute data covers 8 days, hourly 400 days, daily forever. The retention horizon is
`max_bytes / average daily bytes` and is meaningful after a day of traffic.

## Public API

Every route except health, the state keys and state reads needs `Authorization: Bearer pulse_<prefix>_<secret>`. A missing or invalid token gets 401 (and counts as a
failed login for the ban detector); a valid token without the needed grant gets 403. Tokens may be limited to
source networks. State reads differ (see below): no token and a token without a matching grant both get 404.

| Method | Path | Grant | Purpose |
|---|---|---|---|
| POST | `/api/v1/publish/{subject}` | publish | Body = payload. Headers: `Ce-Type`, `Ce-Source` (default `token:<name>`), `Idempotency-Key` (→ `Nats-Msg-Id`), `Content-Type`. 201 with `{stream, seq, id, duplicate}`. |
| POST | `/api/v1/publish` | publish (each) | `{events: [...]}`, up to 100; all are authorized before any is published. `data` (JSON value; a JSON string is stored as text) or `data_base64`. |
| POST | `/api/v1/request/{subject}?timeout_ms=` | request | NATS request/reply; returns the reply body and content type. 503 no responders, 504 timeout (max 30 s). |
| GET | `/api/v1/events?subject=&since=&until=&seq=&limit=&cursor=` | subscribe | Replay oldest first, paged. `since` and `until` are stream time, inclusive (422 when `since` is after `until`). `subject` must be within a grant. |
| GET | `/api/v1/tail?subject=&since=` | subscribe | SSE live events; resume with `Last-Event-ID`. |
| GET | `/api/v1/health` | none | Liveness. |
| GET | `/api/v1/state-keys` | none | Public keys that verify state change events and notifications (ADR-0045): `header`, `keys[]` (`id`, `algorithm` Ed25519, `public_key` base64url, `current`; current key first, retired keys after it). Public key material only. |
| GET | `/api/v1/states/{name}` | state (or none for a served public state) | The state: `{name, active, value, since, changed_at, expires_at, enabled}`. The times are included for a token with a matching `state` grant; on a public read only when the state sets `public_times`. `expires_at` is absent without a TTL or while cleared. Never the source subject, event ID, sequence or errors. |
| GET | `/api/v1/states/{name}/value` | state (or none for a served public state) | Only the value as JSON (`true`, `{"driving":true}`). |

Payloads above ~1 MiB get 413: store them as blobs (NATS clients) and publish a reference.

### State change events

Each committed change of a state's `active` or `value` is announced as a stored event in `EVENTS` (states with
`change_events` on, the default) and as a core NATS notification (every state, not stored). Both carry the same document
and are signed by pulsed (`Pulse-State-Signature`).

| | Stored event | Notification |
|---|---|---|
| Subject | `evt.pulse.state.changed.<name>` | `_sys.state.<name>` |
| `ce-type` | `pulse.state.changed.v1` | `pulse.state.changed.v1` |
| `ce-source` | `pulsed` | `pulsed` |
| `Nats-Msg-Id` | `state-<state id>-<revision>` | the same |
| Read with | a `subscribe` grant covering the subject (`evt.pulse.state.>`, `evt.>`, …), replay, tail, hooks | a `subscribe` grant on `_sys.state.>` or one name |

Data: `{name, active, value, since, changed_at, expires_at, cause, seq, revision}`. `cause` is `event`, `tick`, `ttl`, `reset` or
`backfill`; `seq` (the `EVENTS` sequence of the causing event) only for `event`; `expires_at` is absent without a TTL or
while cleared; `revision` grows with every committed change. The payload never contains the source event. At most one stored event per state per second in normal operation (later changes are coalesced into the latest value; the limit does not apply while pulsed drains at shutdown, and the `_sys.state.<name>` notification is not rate limited: it is sent after each commit with the latest value, so several changes in one commit batch produce one notification); the latest change is re-published
after a crash. Only pulsed publishes under `evt.pulse.state.>` (HTTP publish and the request bridge answer 403) and
`_sys.state.>` grants are subscribe-only. Visibility does not apply: whoever may subscribe to a state's change subject
reads its value, so a state that must stay behind its `state` grant sets `change_events: false`. A breaking payload
change would be `pulse.state.changed.v2`.

### State reads

A `state` grant's subject is one state name or a pattern with `*` and a final `>` (`car.driving`, `car.*`,
`home.>`, `>`); a token may hold several. `state` grants exist only on HTTP tokens: clients refuse them and they add
no NATS permission. A state marked public is served without a token only while `PULSE_STATES_PUBLIC=true`; with the
switch off it is served as protected.

| State | No `Authorization` | Invalid token | Valid token, no matching grant | Valid token, matching grant |
|---|---|---|---|---|
| Does not exist | 404 | 401 | 404 | 404 |
| Protected | 404 | 401 | 404 | 200 |
| Public, `PULSE_STATES_PUBLIC=true` | 200 | 401 | 200 | 200 |
| Public, `PULSE_STATES_PUBLIC=false` | 404 | 401 | 404 | 200 |

- Every 404 is the same body (`state not found`). 404s never count toward bans; 401 does, as on every token route.
- Requests without `Authorization` pass a per-address bucket of 2 requests/s (burst 10) besides the listener's 20/s;
  over it they get 429 with `Retry-After`. Banned addresses get 403 first.
- Every response, errors included, sets `Cache-Control`, `CDN-Cache-Control` and `Cloudflare-CDN-Cache-Control`
  to `no-store`, `Vary: Authorization`, `X-Content-Type-Options: nosniff` and `X-Robots-Tag: noindex`. 200s carry
  an `ETag`; `If-None-Match` with it gives 304. No CORS.
- Reads come from the engine's committed in-memory values; a state being backfilled reads its previous value until the
  backfill hands over.

### MCP (ADR-0049)

With `PULSE_MCP=true`, `POST /api/v1/mcp` serves the Model Context Protocol (stateless streamable HTTP, JSON responses;
clients send `Accept: application/json, text/event-stream`). Credentials: an HTTP token (its grants apply; personal
access tokens are refused) or, with `PULSE_MCP_OAUTH=true`, an OAuth access token issued to an approved app. No token:
401 with `WWW-Authenticate: Bearer realm="pulse"` (plus `resource_metadata` when OAuth is on), not a ban offence. An
invalid or revoked HTTP token, or an OAuth access token no row matches: 401 `error="invalid_token"`, a ban offence; a known OAuth token
that has expired or been replaced by a refresh gets the same 401 without the ban feed (the previous access token lives 60 s
after a refresh). Tools (ADR-0050), all run through the token API's checks: `whoami`, `system_info`; `search_events`
(time range, filters, 1–50 events a page, payloads cut at 1 KiB), `get_event` (by sequence, up to 64 KiB), `read_events`
(`subscribe` grant on the subject); `publish_event` (`publish` grant, reserved subjects refused, 64 KiB); `list_states` and
`read_state` (`state` grants, ungranted states read as not found; `verify` adds the signed latest change event);
`list_streams` and `stream_stats` (`subscribe` grant on the stream); `list_alerts` and `alert_history` (`subscribe` grant on
`_sys.alert.>`). Resources: `pulse://whoami`, `pulse://states`, `pulse://guide`. Prompts (ADR-0055): `summarize_events`, `state_changes_today`,
`explain_alert`. Each call, resource read and prompt get is audited as `mcp.call` and limited to 2/s (burst 60) per identity. An app or
token limited to some tools (ADR-0055) sees only those in `tools/list` (and only the prompts and resources whose tools it may use) and
gets a tool error, audited as denied, for any other. A deleted app's OAuth token gets 401 `invalid_token` without the ban feed.

OAuth endpoints (only with `PULSE_MCP_OAUTH=true`):

| Method | Path | Purpose |
|---|---|---|
| GET | `/.well-known/oauth-protected-resource/api/v1/mcp` (and without the path) | RFC 9728 resource metadata |
| GET | `/.well-known/oauth-authorization-server` | RFC 8414 server metadata |
| POST | `/oauth/register` | RFC 7591 registration of a public client (`redirect_uris`: https, or http on loopback; at most 5). 10/h per address, 100/h overall |
| GET | `/oauth/authorize` | Code flow: `response_type=code`, `client_id`, exact `redirect_uri`, `code_challenge` with `S256`, optional `scope` (`events:read`, `states:read`, `events:publish`; none named offers the two read scopes), `state`, `resource`. Redirects to the dashboard's consent page |
| POST | `/oauth/token` | `authorization_code` (with `code_verifier`) or `refresh_token`; form-encoded; no client secrets. A refresh needs `client_id`, and its `scope`, if sent, must be the connection's own. Access 1 h, refresh 30 d rotating |
| POST | `/oauth/revoke` | RFC 7009; ends the connection |

## Webhooks

### Inbound: `POST /hooks/{name}` (public listener)

Verified requests are published to the hook's subject (default `evt.hook.<name>.received`) and answered with
`202 {"seq": N, "duplicate": bool}`. Bad or missing signatures get 401 (no detail) and count toward bans; unknown or
disabled hooks get 404; bodies above 1 MiB (the NATS `max_payload`) get 413.

| Verifier | Check | Event fields |
|---|---|---|
| `github` | `X-Hub-Signature-256: sha256=<hex HMAC-SHA256(secret, body)>` | type `github.<X-GitHub-Event>`, id = `X-GitHub-Delivery` (2-minute de-duplication of redeliveries) |
| `stripe` | `Stripe-Signature: t=…,v1=…` over `"<t>.<body>"`, any `v1` may match, 5-minute tolerance | type `stripe.<type>`, id = event `id` |
| `hmac` | configurable header, hex/base64, optional prefix, optional timestamp header (signs `"<ts>.<body>"`) | type from config or `hook.<name>`, id = `Idempotency-Key` |
| `secret` | constant-time compare of a header value | as `hmac`; no replay protection — use only when the sender cannot sign |

### Outbound

Each outbound hook is a durable consumer on `EVENTS` that starts at events published after creation and delivers one
event at a time, in stream order. Requests: `POST <url>`, body = event payload, `Content-Type` from the event, plus
`Pulse-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, "<t>.<body>")>`, `Pulse-Event-Id`, `Pulse-Event-Type`,
`Pulse-Event-Source`, `Pulse-Event-Time`, `Pulse-Subject`, `Pulse-Stream-Seq`, `Pulse-Delivery-Attempt` and configured
headers. A 2xx response acknowledges; anything else is retried after 1 s, 2 s, 5 s, 15 s, 30 s, 1 m, 5 m, 10 m, 20 m,
40 m and 1 h (12 attempts), then recorded as dead and skipped. Delivery is at least once: receivers should de-duplicate
on `Pulse-Event-Id`. Destinations that resolve to loopback, private, link-local, CGNAT, multicast or metadata addresses
are refused unless allowlisted with `PULSE_OUTBOUND_ALLOW`.

Admin endpoints: `/hooks/inbound` (CRUD, `rotate_secret`), `/hooks/outbound` (CRUD, `/pause`, `/resume`, `/test`,
`/deliveries`), `/hooks/deliveries/{id}/retry`. Secrets are returned only when created or rotated. Replay jobs (ADR-0053, `webhooks.replay`,
administrators only): `POST /hooks/outbound/{id}/replays` (202), `GET /hooks/outbound/{id}/replays`, `GET /hooks/replays/{job}`,
`POST /hooks/replays/{job}/cancel`; replayed deliveries carry `Pulse-Replay: true` and `Pulse-Replay-Job`, and `replay_job` in the log.

## Edge

- **Real client IP:** `CF-Connecting-IP` is used only when the TCP peer is in Cloudflare's ranges *and* the connection
  presented a client certificate that verified against `PULSE_AOP_CA_FILE`; otherwise the peer address is used.
- **Bans:** banned addresses get 403 on every public route. Missing/invalid tokens and bad webhook signatures count as
  failures; so do NATS `CLIENT.AUTH.ERR` advisories.
- **`/ws`:** proxies to the NATS websocket listener for browser clients (`ws(s)://<host>/ws` with creds). The proxy
  replaces `X-Forwarded-For` with exactly the real client IP, because NATS trusts the first value.

Admin: `GET /security` (edge status, active bans, history, recent failures, offenders, allowlist), `POST /security/bans`,
`POST /security/bans/lift`, `POST /security/allowlist`, `POST /security/allowlist/remove`.

## Alerts

Admin: `GET /alerts` (rules with live instances, notifier counters, firing count), `POST /alerts/rules` (custom threshold
rule), `PUT /alerts/rules/{id}`, `DELETE /alerts/rules/{id}` (custom only; built-ins return 409), `POST /alerts/evaluate`,
`GET /alerts/history?rule=&before_id=&limit=`, `POST /alerts/notifiers/{name}/test` (502 with the reason on failure).

Built-in rules (ids = kinds): `disk_forecast` (30 d), `stream_usage` (85 %), `cert_expiry` (14 d), `backup_stale` (36 h,
reports *no data* until backups exist), `client_expiry` (30 d), `ban_storm` (10 in 10 min),
`slow_consumers` (new ones in 10 min; the message names the Pulse client or connection from the server's closed connection list, and keeps a count for what it cannot attribute), `dead_letters` (24 h), `nats_down` (held 60 s), `state_unverified` (state change
messages that failed signature verification in 60 min). Custom `threshold` rules count
events or payload bytes for the whole stream, one ce-type or one subject prefix over a window, `above` or `below` a
threshold (`below 1` is a dead-man switch). Prefixes of 1–2 tokens are counted per minute, 3 tokens per hour, 4 per day;
the window must be a multiple of that step, and only completed buckets count.

Each firing/resolved transition is written to the history and published (core NATS, APP account, not persisted) as:

```
subject:  _sys.alert.<rule id>                       e.g. _sys.alert.cert_expiry, _sys.alert.custom_xxxxx
ce-type:  pulse.alert.firing.v1 | pulse.alert.resolved.v1
ce-source: pulsed
data:     {"rule_id","rule_name","kind","key","state","severity","summary","value","since","at"}
```

Tools subscribe with a `subscribe` grant on `_sys.alert.>` (one of two grantable `_sys` subjects, with the state change notifications `_sys.state.>`; both are subscribe-only: `publish`, `request` and `reply` grants on them are refused with 422, every client's permissions deny publishing there, and HTTP publish and the request bridge refuse them with 403).

## Metrics (`GET /metrics` on the metrics listener)

| Metric | Type | Labels |
|---|---|---|
| `pulse_build_info` | gauge | `version` |
| `pulse_http_requests_total` | counter | `listener`, `route` (first path segment only), `method`, `code` |
| `pulse_http_request_duration_seconds` | histogram | `listener`, `route` |
| `pulse_ingest_events_total` | counter | `via` = http, hook, admin, mcp |
| `pulse_rollup_events_total`, `pulse_rollup_bytes_total` | counter | `stream` (all publishers, incl. raw NATS) |
| `pulse_auth_failures_total`, `pulse_bans_total` | counter | `source` |
| `pulse_bans_active` | gauge | — |
| `pulse_inbound_hooks_total`, `pulse_outbound_deliveries_total` | counter | `result` / `outcome` |
| `pulse_slow_consumer_disconnects_total` | counter | `client` (Pulse client name, or `other`) |
| `pulse_alerts_firing`, `pulse_alert_transitions_total`, `pulse_notifications_total` | gauge, counter, counter | `severity` / `rule`,`state` / `notifier`,`result` |
| `pulse_certificate_not_after_timestamp_seconds` | gauge | `certificate` |
| `pulse_state_eval_slow_total`, `pulse_state_eval_aborted_total` | counter, counter | — / `reason` (`cost`, `deadline`) |
| `pulse_state_events_unverified_total` | counter | `via` = monitor, hook (state change messages whose signature did not verify) |
| `pulse_mcp_tool_calls_total` | counter | `tool`, `outcome` = ok, denied, error |
| `pulse_state_reads_total` | counter | `result` = ok, not_modified, not_found, unauthorized, rate_limited (public state reads; no state names) |
| `pulse_acme_attempts_total`, `pulse_tail_sessions`, `pulse_nats_connected` | counter, gauge, gauge | `result` |
| `pulse_stream_{bytes,max_bytes,messages,consumers,first_timestamp_seconds}` | gauge | `stream` |
| `nats_up`, `nats_connections`, `nats_connections_total`, `nats_subscriptions`, `nats_*_msgs_total`, `nats_*_bytes_total`, `nats_slow_consumers_total`, `nats_mem_bytes`, `nats_cpu_percent` | gauge/counter | — (VARZ at scrape time, cached 5 s) |
| `nats_jetstream_{storage,storage_max,memory}_bytes`, `nats_jetstream_{streams,consumers,messages}`, `nats_jetstream_api_{requests,errors}_total` | gauge/counter | — (JSZ) |
| `pulse_store_disk_bytes`, `pulse_store_fs_{size,avail}_bytes` | gauge | — (measured from the store directory and statfs, cached 30 s; `pulse_store_disk_bytes` is absent when the directory walk fails) |

Plus the Go and process collectors (`go_*`, `process_*`).

## Backups

Admin: `GET /backups` (enabled, destination, schedule, retention, recipients, running operation, catalog, last
restore), `POST /backups/run` (202; 409 while busy), `POST /backups/prune`, `GET /backups/remote` (complete backups in the
object store, including earlier servers'), `POST /backups/{id}/plan` (dry run) and `POST /backups/{id}/restore`
(202, background job; `replace` needs `?confirm=<id>`). Plan and restore take `{"identity": "AGE-SECRET-KEY-1…",
"streams": [...], "replace": bool}`; the identity is used for that request only. A wrong identity, or an object that
fails its integrity check, returns 422.

## KV and objects

Admin: `GET /kv` (KV and object buckets), `POST /kv`, `DELETE /kv/{bucket}?confirm=`, `GET /kv/{bucket}/keys?filter=&limit=`
(latest revision per key; `truncated` when more exist), `GET|PUT|DELETE /kv/{bucket}/entry?key=` (value as utf8 or base64,
history; `?purge=true` drops history), `GET|PUT /kv/{bucket}/config` (description, history 1–64, `ttl_seconds`,
`max_bytes` with 0 or -1 for unlimited; omitted fields take their defaults), `POST /objects`, `DELETE /objects/{bucket}?confirm=`, `GET /objects/{bucket}`,
`GET /objects/{bucket}/download?name=` (attachment, `nosniff`), `PUT /objects/{bucket}/upload?name=` (raw body ≤ 64 MiB),
`DELETE /objects/{bucket}/object?name=`, `GET|PUT /objects/{bucket}/config` (description, `ttl_seconds`, `max_bytes`).
The managed `blobs` store is read-only here (409). Every change is audited.

`GET /system/config` returns the effective configuration for the Settings page; secrets appear only as set / not set.

