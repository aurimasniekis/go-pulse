# Admin API

The dashboard is a client of the admin API, and everything it does is available to scripts through the SSH tunnel.
The full OpenAPI 3.1 description is generated from the code:
[`api/admin.openapi.json`](https://github.com/aurimasniekis/go-pulse/blob/main/api/admin.openapi.json). The public
API that tools use is described in [HTTP API](/clients/http)
([`api/public.openapi.json`](https://github.com/aurimasniekis/go-pulse/blob/main/api/public.openapi.json)).

## Listeners and authentication

| | |
|---|---|
| Listeners | The loopback admin listener (`PULSE_ADMIN_ADDR`, default `127.0.0.1:8080`, published on host loopback only, reached with `ssh -L 8080:127.0.0.1:8080 <vps>`); with `PULSE_ADMIN_PUBLIC=true` also the dashboard host on the public listener (behind Cloudflare and AOP) |
| Base path | `/api/admin/v1` (the dashboard is served at `/`; SSO redirects use `/auth/oidc/…`) |
| Authentication | A signed-in user's session cookie, or a personal access token (loopback listener; the public host only when enabled, from the token's networks). See [Users and single sign-on](/operators/users) |

Every operation needs a permission that the user's roles grant (administrator, operator, auditor, viewer); otherwise
**403**. Without a session the answer is **401**.

**Browser sessions.** `POST /auth/login` with `{"email","password"}` sets the session cookie (`__Host-pulse_session` on
https, `pulse_session` on the plain-http loopback listener) and returns `{mfa_pending, must_enroll, me}`; finish with
`POST /auth/mfa` (or TOTP enrollment). `GET /auth/me` returns the user, their permissions and the session's
`csrf_token`. Every `POST`, `PUT`, `PATCH` and `DELETE` with a session must send:

- `X-Pulse-CSRF: <csrf_token>` (the session's token; without it or with a wrong one: 403), and
- an `Origin` equal to the dashboard's own origin (browsers send it; cross-site requests get 403).

**Personal access tokens** for scripts, automation and the CLI: `Authorization: Bearer pulse_pat_…`. Accepted on the
loopback listener. On the public dashboard host they get 401 unless the server sets `PULSE_ADMIN_PUBLIC_TOKENS=true`
and the request comes from one of the networks the token was created with. No CSRF token or Origin needed, limited to
the token's role while the user still holds it.

**Errors** carry a stable `code` next to the RFC 9457 fields:

| `code` | Status | Meaning |
|---|---|---|
| `unauthorized` | 401 | No valid session or token; sign in |
| `reauth_required` | 401 | The action needs a sign-in from the last `PULSE_REAUTH_WINDOW` (5 min): `POST /auth/reauth` or an SSO step-up, then retry |
| `mfa_required` | 401 | Same, with a second factor (or the session still waits for its TOTP code) |
| `forbidden` | 403 | Missing permission, CSRF token or same origin |
| `invalid`, `not_found`, `conflict`, `precondition`, `rate_limited`, `unavailable` | 422, 404, 409, 412, 429, 503 | As named |

Other protections:

- **Host allowlist** on the loopback listener: only `127.0.0.1`, `localhost`, `::1` (any port) and `PULSE_ADMIN_HOSTS`;
  anything else gets **421** (DNS rebinding). The public listener routes only the configured dashboard host.
- **No CORS**, a strict Content-Security-Policy and `X-Frame-Options: DENY` on every response; HSTS on https.
- **Confirmation.** Destructive calls take `?confirm=<name>` that repeats the target's name: deleting a stream, a
  consumer, a KV bucket or an object store, a restore with `replace` (the backup id), and deleting events (the filter).

Every change is written to the audit log with the user (and the token, for token calls) as actor.

```sh
export PULSE_ADMIN_TOKEN=pulse_pat_…   # Account → Personal access tokens
curl -s -H "Authorization: Bearer $PULSE_ADMIN_TOKEN" http://127.0.0.1:8080/api/admin/v1/system/info | jq .version
curl -s -X POST -H "Authorization: Bearer $PULSE_ADMIN_TOKEN" http://127.0.0.1:8080/api/admin/v1/backups/run
```

## Conventions

- JSON request and response bodies.
- Errors are RFC 9457 problem details (`title`, `status`, `detail`, `errors[]`). 5xx responses never contain internal
  error text; it is logged instead. A request the browser canceled is logged as 499.
- Updates of clients carry the object's `version`: a stale version gets 409 (optimistic concurrency).
- Secrets (client creds, token values, hook secrets) appear only in the response that creates or rotates them.
- **Live data uses Server-Sent Events.** `event` messages carry `id: <stream sequence>`; reconnect with
  `Last-Event-ID` to resume. A comment keepalive is sent every 20 seconds.

## Endpoints

### System

| Method | Path | Purpose |
|---|---|---|
| GET | `/system/info` | Version, commit, profile, NATS connection and server stats (TLS, connection limit, routes, leaf nodes, cluster and leaf listeners, JetStream domain), JetStream usage, pulsed runtime, connect info |
| GET | `/system/connections` | NATS connections across accounts, busiest first (`sort`, `limit`) |
| GET | `/system/slow-consumers` | Slow consumers the server has counted (total and by kind) and the recent connections it closed as slow consumers: time, Pulse client, connection name, reason, pending bytes, subjects (`limit`) |
| GET | `/system/certificates` | Every certificate (names, issuer, serial, expiry, days left) and the ACME status |
| GET | `/system/config` | Effective configuration for the Settings page; secrets only as set / not set |

### Events and streams

| Method | Path | Purpose |
|---|---|---|
| GET | `/events` | Explorer page (filters below) |
| GET | `/events/{stream}/{seq}` | One event |
| GET | `/events/export` | Export the events the Explorer filters select as NDJSON or CSV, streamed and capped (below); audited |
| GET, POST | `/explorer/views` | Your saved Explorer views; save the current filters under a name |
| PUT, DELETE | `/explorer/views/{id}` | Rename a view or replace its filters; delete it |
| POST | `/events` | Publish one event as the operator (subject grammar enforced, audited) |
| POST | `/events/delete/preview` | What a deletion would delete, without changing anything (`events.delete`): same body as below; `events` (total), `subjects[]` with `stored` and `deleted` (absent with `before`, where only the total is counted), `subjects_total`, `truncated` (at most 1,000 listed) |
| POST | `/events/delete` | Delete events from `EVENTS` (`events.delete`: administrators, recent sign-in with a second factor; `?confirm=<filter>`). Body: `filter` (NATS wildcards, first token `evt`), and `before` (delete only events stored before this time) or `keep` (keep the newest N per subject). A filter with only wildcards after `evt`, such as `evt.>`, also needs `all_events: true`. Throughput counts and the subject index are corrected; subjects with no event left disappear. Answers `deleted`, `subjects_removed`, `batches`. 409 while another deletion, a backup, prune or restore runs. `before` must not be the zero time (422). If the scan stops early, 504 after the batches already deleted are corrected; repeat the request. `keep` can leave fewer than N if retention removes events during a long deletion. Audited as `events.delete.start` (before the first batch) and `events.delete` (with `deleted` and `complete`) |
| GET | `/tail` | Live tail (SSE): `stream`, `subject` (repeatable), `since` or `from_seq` (replay before going live), the Explorer's content filters (`type`, `header`, `contains`, `json_path` with `json_value`), `Last-Event-ID` (wins over `from_seq` and `since`). Filters that do not parse, or `since` with `from_seq`, answer 422 before the stream opens |
| GET | `/streams` | Streams in the APP account (`kind`: stream, kv, object; `managed` for `EVENTS` and `blobs`) |
| POST | `/streams` | Create a user stream (subjects may not overlap `evt.>`, `_sys.>`, `$…`, `_INBOX.>`) |
| GET, PUT, DELETE | `/streams/{name}` | Read, update, delete a user stream (`DELETE` needs `confirm`) |
| GET | `/streams/{name}/consumers` | Consumers with pending, ack-pending and redelivery counts |
| GET, PUT | `/streams/{name}/consumers/{consumer}` | Read a consumer; create or update a durable pull consumer |
| DELETE | `/streams/{name}/consumers/{consumer}` | Delete a consumer (`confirm`) |

`PUT /streams/{name}/consumers/{consumer}` creates or updates a durable pull consumer with explicit acks, named by the
path. The body takes `filter_subjects` (1–16, required, each within the stream's subjects), `description`,
`deliver_policy` (`all`, the default, `new`, `last`, `last_per_subject`, `by_start_sequence` with `opt_start_seq`,
`by_start_time` with `opt_start_time`), `ack_wait_seconds` (0: 30 s), `max_deliver` (0 or -1: unlimited) and
`max_ack_pending` (0: server default). Consumers on KV and object store streams are refused (422), so are consumers
pulsed created (409); NATS refuses changes to immutable settings such as the deliver policy (422).

`GET /events` takes `stream` (default `EVENTS`), `subject` (repeatable, wildcards), `dir` (`backward`, the default, is
newest first; `forward`), `start_seq`, `start_time`, `end_time`, `to_seq`, `limit` (1–500), `type` (exact, or `(untyped)`),
`header` (`key=value`, repeatable), `contains` (payload substring), `json_path` with `json_value`, and `cursor`. The
response has `events[]`, an opaque `next` cursor bound to the filters, `scanned`, `scanned_bytes`, `scanned_seq` (the last
sequence the scan covered, in scan direction: how far a partial page got), and `partial` with a `reason` (`msgs`,
`bytes`, `time`) when the scan budget ran out before the page filled. At most 4 queries run at once; more get 429.

`GET /events/export` takes the same filters (not `limit` or `cursor`), `format` (`ndjson` or `csv`) and `max` (default 10,000, at
most 50,000), and streams the events in the order asked, paging the same engine under its budgets. It is never unbounded: it
stops at `max` events, 1,000,000 scanned messages, 64 MiB or 60 s, and then ends with a marker, `{"_pulse_export":{"truncated":true,
"reason":"events","exported":N,"last_seq":S,"max":M}}` (NDJSON) or `# truncated: reason=events exported=N last_seq=S max=M` (CSV);
a complete export has none. Continue from `last_seq` with `start_seq` in the scan direction. CSV columns are `seq`, `stream_time`,
`subject`, `type`, `id`, `source`, `content_type`, `size`, `encoding`, `data`; cells starting with `=`, `+`, `-`, `@` or a control character get a
leading quote. At most two exports run at once (429 otherwise), and each one is audited as `events.export`. Saved views
(`/explorer/views`) belong to the signed-in user: up to 50, unique names (409), the filters validated like `GET /events` (422).

Time bounds are stream time (when NATS stored the event), not the `ce-time` header. `start_time` and `end_time` are
inclusive and work in both directions: with `dir=backward` the page is newest first within the range, `start_time` being
the oldest event wanted (going forward it is where to start, and excludes `start_seq`). `to_seq` is an inclusive upper
bound by sequence, in either direction. A start after the end answers 422. A cursor is bound to the bounds as well as the filters.

### Rollups

| Method | Path | Purpose |
|---|---|---|
| GET | `/overview` | KPIs, top domains, types and subjects, disk forecast, retention horizon, subject index stats |
| GET | `/throughput` | Time series: `range` (`1h`, `24h`, `7d`, `30d`, `1y`), `dim` (`total`, `type`, `p1`–`p4`), `top` |
| GET | `/subjects/tree` | One level of the subject tree below `prefix` |
| GET | `/subjects/info` | One indexed subject with its sampled JSON keys |

### Clients, tokens and audit

| Method | Path | Purpose |
|---|---|---|
| GET, POST | `/clients` | List clients (with live connection counts); create one and return its `.creds` once |
| GET, PUT, DELETE | `/clients/{id}` | Read; update name, description and tags; delete a revoked client so its name can be reused |
| PUT | `/clients/{id}/grants` | Replace the grants (live; no new creds) |
| POST | `/clients/{id}/rotate` | New creds; the old user key is revoked |
| POST | `/clients/{id}/revoke` | Permanent revoke |
| POST | `/clients/{id}/kick` | Disconnect live connections |
| GET | `/clients/{id}/connections` | Live connections |
| GET, POST | `/tokens` | List HTTP tokens; create one (the secret is returned once). `expires_in_days` (default 365, at most 3650) or `never_expires: true`, not both. `never_expires` needs narrow grants only, in any mix of publish grants (every subject must start with the literal tokens `evt.<domain>.<entity>`, have at least 4 tokens and contain no `>`; a `*` is allowed only from the 4th token on, as in `evt.phone.shortcut.*`) and `state` read grants (one state name, or a pattern without `>` whose first token is a literal other than `pulse`, as in `car.driving` or `car.*`); otherwise 422. A never-expiring token has `never_expires: true` and no `expires_at` |
| POST | `/tokens/{id}/revoke` | Revoke a token |
| DELETE | `/tokens/{id}` | Delete a revoked or expired token so its name can be reused |
| GET | `/audit` | Audit log, newest first: `action` (exact, or a prefix ending in `.`), `actor`, `target`, `result`, `since`, `until`, `before_id`, `limit` |

### MCP apps

| Method | Path | Purpose |
|---|---|---|
| GET | `/mcp/apps` | Whether MCP and OAuth are on, the MCP URL, the scopes apps can ask for, and the registered apps with their active connections (`clients.read`) |
| GET | `/mcp/requests?req=` | An app's pending authorization request for the consent page: app name and URI (self-asserted), redirect host, requested scopes, expiry, `can_approve` (any signed-in user; 404 when unknown or expired) |
| POST | `/mcp/requests/approve` | `{req, grants, tools?}`: approve with grants within the requested scopes, and optionally set the app's tools (`{all: true}` or `{all: false, tools: [...]}`; absent keeps the app's setting); returns `redirect_to` with the code (`clients.write` and recent authentication; 422 for grants beyond the scopes or unknown tools) |
| POST | `/mcp/requests/deny` | `{req}`: deny; returns `redirect_to` with `error=access_denied` |
| POST | `/mcp/connections/{id}/revoke` | Disconnect one connection; its tokens stop at once (`clients.write`) |
| DELETE | `/mcp/apps/{id}` | Delete an app and end all its connections (`clients.write`) |
| PUT | `/mcp/apps/{id}/tools` | `{all: true}` or `{all: false, tools: [...]}`: the MCP tools the app may list and call, from its next call (`clients.write`) |
| PUT | `/mcp/tokens/{id}/tools` | The same for an HTTP token used with MCP; what it may do on the token API does not change (`clients.write`) |

### Webhooks

| Method | Path | Purpose |
|---|---|---|
| GET, POST | `/hooks/inbound` | List; create an inbound hook (the secret is returned once) |
| PUT, DELETE | `/hooks/inbound/{id}` | Update (`rotate_secret` for a new secret); delete |
| GET, POST | `/hooks/outbound` | List; create an outbound hook |
| GET, PUT, DELETE | `/hooks/outbound/{id}` | Read, update (`rotate_secret`), delete |
| POST | `/hooks/outbound/{id}/pause`, `/resume` | Pause deliveries (keeps the position) or resume them |
| POST | `/hooks/outbound/{id}/test` | Send a test delivery |
| GET | `/hooks/outbound/{id}/deliveries` | Delivery log |
| POST | `/hooks/deliveries/{delivery}/retry` | Retry a delivery |
| GET, POST | `/hooks/outbound/{id}/replays` | A hook's replay jobs; start one (`webhooks.replay`, administrators): `filter`, `max_events` (≤ 10,000), `rate` (≤ 50 a second). Answers 202; 409 when the hook is paused or a job is running |
| GET | `/hooks/replays/{job}` | A replay job's progress: `state`, `scanned`, `sent`, `failed`, `skipped`, `reason` |
| POST | `/hooks/replays/{job}/cancel` | Cancel a running replay (`webhooks.replay`) |

### Security

| Method | Path | Purpose |
|---|---|---|
| GET | `/security` | Edge status, active bans, history, recent failures, offenders, allowlist |
| POST | `/security/bans` | Ban a network: `{"network", "duration_hours" (0 = no expiry), "reason"}` |
| POST | `/security/bans/lift` | Lift a ban: `{"network"}` |
| POST | `/security/allowlist`, `/security/allowlist/remove` | Add or remove a never-ban network |

### Alerts

| Method | Path | Purpose |
|---|---|---|
| GET | `/alerts` | Rules with live instances, notifier counters, firing count |
| POST | `/alerts/rules` | Create a custom threshold rule |
| PUT, DELETE | `/alerts/rules/{id}` | Update a rule; delete a custom rule (built-ins return 409) |
| POST | `/alerts/evaluate` | Evaluate every rule now |
| GET | `/alerts/history` | Transitions: `rule`, `before_id`, `limit` |
| POST | `/alerts/notifiers/{name}/test` | Send a test notification (502 with the reason on failure) |

### States

Reading needs `states.read` (every role); writing needs `states.write` (administrators and operators). Every definition change, reset and backfill is audited. See [States](/operators/states).

| Method | Path | Purpose |
|---|---|---|
| GET | `/states/engine` | Health of the States engine: `running`, `caught_up`, `lag_messages`, checkpoint and processed sequences, backfills, cover, states by visibility, evaluation counters since `pulsed` started (`evaluated_total`, `eval_errors_total`, `eval_slow_total`, `eval_aborted_total` by reason) and memory estimates, the numbers behind the `pulse_state_*` metrics |
| GET | `/states/keys` | Public keys that verify the `Pulse-State-Signature` header of state change events and notifications (also public at `/api/v1/state-keys`) |
| GET, POST | `/states` | List states (`limit` default 100, at most 500; `cursor` from the previous page's `next`; the page carries the configured `limits` and what is in use) / create one. 422 for an invalid definition (with the compiler's message) or a limit (`PULSE_STATES_MAX`, `PULSE_STATES_MAX_WINDOWS`, `PULSE_STATES_MAX_PROGRAM_BYTES`, public while `PULSE_STATES_PUBLIC` is off); 409 when the name is taken. Creating a public state, editing one that is or stays public, or changing a state's visibility, needs recent authentication |
| GET, PUT, DELETE | `/states/{id}` | Read a state: definition, committed value with its source event and error counters, `backfilling` and `window_status[]` (`partial`, `complete_from`, `overflow`) / replace the whole definition with the `version` you read (412 when it changed; omitted `change_events` and `enabled` return to `true`; recent authentication is required when the state is or stays public, or when its visibility changes) / delete (`?confirm=<name>`) |
| POST | `/states/{id}/reset` | Clear a state to its initial value now (409 while it is being backfilled) |
| GET, POST | `/states/{id}/actions` | List a state's actions with their counters and queued deliveries / add one (needs `webhooks.write` for a webhook action, `alerts.write` for an alert action; 422 for an invalid trigger, condition or target, 409 for a name in use) |
| PUT, DELETE | `/states/{id}/actions/{action}` | Replace an action (needs the write permission of the current and the new target) / delete it with its queued deliveries |
| GET | `/states/{id}/history` | The state's past values from its change events, newest first (`start_time`, `end_time`, `limit` up to 200, `cursor`; needs `events.read`); `change_events: false` when the state stores none |
| POST | `/states/{id}/backfill` | Re-derive a state from history (202; runs in the background; 422 for a disabled state) |
| POST | `/states/test` | Dry run of an unsaved definition (`states.read`) against a sample `event` or the newest matching events (at most 20; needs `events.read`): per event the results, the value and the windows after it, and a simulated tick at the end of each window. Stores, publishes, audits and counts nothing. At most two run at once (429 with `Retry-After` otherwise); a 3 s deadline covers the compile |

### Backups

| Method | Path | Purpose |
|---|---|---|
| GET | `/backups` | Settings, schedule, retention, recipients, running operation, catalog, last restore |
| POST | `/backups/run` | Back up now (202; 409 while another operation runs) |
| POST | `/backups/prune` | Apply retention now |
| GET | `/backups/remote` | Complete backups in the object store, including other servers' |
| POST | `/backups/{id}/plan` | Dry run of a restore |
| POST | `/backups/{id}/restore` | Restore in the background (202; `replace` needs `confirm=<id>`) |

Plan and restore take `{"identity": "AGE-SECRET-KEY-1…", "streams": [...], "replace": bool}`. The identity is used
for that request only. A wrong identity, or an object that fails its integrity check, returns 422.

### KV and objects

| Method | Path | Purpose |
|---|---|---|
| GET, POST | `/kv` | List KV and object buckets; create a KV bucket |
| DELETE | `/kv/{bucket}` | Delete a KV bucket (`confirm`) |
| GET, PUT | `/kv/{bucket}/config` | A KV bucket's description, history, TTL and size limit; update them |
| GET | `/kv/{bucket}/keys` | Keys with their latest revision (`filter`, `limit`; `truncated` when more exist) |
| GET, PUT, DELETE | `/kv/{bucket}/entry?key=` | A value (utf8 or base64) and its history; set; delete (`purge=true` drops history) |
| POST | `/objects` | Create an object store |
| GET, DELETE | `/objects/{bucket}` | List objects; delete the store (`confirm`) |
| GET, PUT | `/objects/{bucket}/config` | An object store's description, TTL and size limit; update them (not `blobs`) |
| GET | `/objects/{bucket}/download?name=` | Download (attachment, `nosniff`) |
| PUT | `/objects/{bucket}/upload?name=` | Upload a raw body up to 64 MiB |
| DELETE | `/objects/{bucket}/object?name=` | Delete an object |

The managed `blobs` store is read-only here (409).

### Sign-in and account

| Method | Path | Purpose |
|---|---|---|
| GET | `/auth/config` | Sign-in options: password sign-in on or off, SSO providers, whether SSO runs on this origin, whether the first administrator is still missing (public) |
| POST | `/auth/login` | Email and password; sets the session cookie (public) |
| POST | `/auth/mfa` | Finish signing in with a TOTP or recovery code |
| POST | `/auth/logout` | End the session; may return the provider's logout URL |
| GET | `/auth/me` | The user, permissions, session and CSRF token |
| POST | `/auth/reauth`, `/auth/reauth/totp` | Confirm it is you (password and code, or TOTP for SSO sessions whose provider allows it) |
| POST | `/auth/setup`, `/auth/recover` | Redeem the setup token (`pulsed admin bootstrap`) or a break-glass token (`pulsed admin recover`) (public) |
| POST | `/auth/invitations/{token}/accept`, `/auth/reset/{token}` | Accept an invitation, set a password with a password link (public) |
| GET, DELETE | `/account/sessions`, `/account/sessions/{id}` | Your sessions; end one |
| POST | `/account/password` | Change your password |
| POST, DELETE | `/account/totp/begin`, `/account/totp/confirm`, `/account/totp` | Enroll, replace or remove TOTP |
| POST | `/account/recovery-codes` | New recovery codes (shown once) |
| GET | `/account/identities` | Your linked SSO identities |
| GET, POST, DELETE | `/account/tokens`, `/account/tokens/{id}` | Your personal access tokens (the secret is returned once) |

SSO itself is a browser redirect: `GET /auth/oidc/{provider}/start?purpose=login|stepup|test|link&return_to=…` and
`GET /auth/oidc/callback`.

### Users and single sign-on

| Method | Path | Purpose |
|---|---|---|
| GET, POST | `/users` | List users; create one (no password: send a password link or link an SSO identity) |
| GET, PATCH, DELETE | `/users/{id}` | Read; change name, roles, status or MFA requirement; delete |
| POST | `/users/{id}/reset-link` | Single-use password link (1 h, shown once) |
| GET, DELETE | `/users/{id}/sessions` | The user's sessions; sign them out everywhere |
| POST | `/users/{id}/clear-throttle` | Clear sign-in throttling |
| GET, DELETE | `/users/{id}/tokens`, `/users/{id}/tokens/{token}` | The user's personal access tokens; revoke one |
| GET, POST, DELETE | `/users/{id}/identities` | Linked SSO identities; link one (provider and subject); unlink (`issuer`, `subject`) |
| POST | `/users/{id}/link-invite` | Single-use link that binds the next SSO login to this user (72 h) |
| GET, POST, DELETE | `/invitations`, `/invitations/{id}` | Pending invitations; invite by email with roles (link shown once); revoke |
| GET, POST | `/sso/providers` | SSO providers (with the redirect URI to register); add one |
| GET, PUT, DELETE | `/sso/providers/{id}` | Read; change (with `version`; the client secret is write-only); remove |
| GET, POST, DELETE | `/sso/providers/{id}/mappings`, `/sso/providers/{id}/mappings/{mapping}` | Group → role mappings |
| GET | `/sso/providers/{id}/test-result` | The result of your latest test login with that provider |
| GET, PUT | `/sso/settings` | Password sign-in on or off (SSO-only) |
