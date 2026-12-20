# Metrics

pulsed serves Prometheus metrics on its metrics listener, `PULSE_METRICS_ADDR` (default `127.0.0.1:9464`), published
on host loopback only. See [monitoring and alerts](/operators/monitoring) for how to scrape and use them.

## Endpoints on the metrics listener

| Path | Response |
|---|---|
| `GET /metrics` | Prometheus text format |
| `GET /healthz` | `200 ok`: the process is up |
| `GET /readyz` | `200 ready` once pulsed is serving, `503 not ready` before; used by `pulsed healthcheck` |
| `GET /internal/v1/bans` | The ban feed for banagent; needs its bearer token |

The public listener has its own liveness routes, `GET /healthz` and `GET /api/v1/health`.

## pulsed

| Metric | Type | Labels |
|---|---|---|
| `pulse_build_info` | gauge | `version` |
| `pulse_nats_connected` | gauge | — (1 while pulsed's NATS connection is up) |
| `pulse_http_requests_total` | counter | `listener`, `route`, `method`, `code` |
| `pulse_http_request_duration_seconds` | histogram | `listener`, `route` (SSE streams count until they end) |
| `pulse_ingest_events_total` | counter | `via`: `http`, `hook`, `admin`, `mcp` |
| `pulse_rollup_events_total`, `pulse_rollup_bytes_total` | counter | `stream` (every publisher, including raw NATS) |
| `pulse_auth_failures_total` | counter | `source` |
| `pulse_bans_total` | counter | `source`: `nats`, `http_token`, `webhook`, `dashboard`, `manual` |
| `pulse_dashboard_logins_total` | counter | `method`: `password`, `oidc`, `breakglass`, `token`; `result`: `ok`, `failed`, `throttled`, `error` |
| `pulse_bans_active` | gauge | — |
| `pulse_inbound_hooks_total` | counter | `result`: `accepted`, `rejected`, `error` |
| `pulse_outbound_deliveries_total` | counter | `outcome`: `delivered`, `retry`, `dead`, `manual`, `test` |
| `pulse_alerts_firing` | gauge | `severity` |
| `pulse_alert_transitions_total` | counter | `rule`, `state`: `firing`, `resolved` |
| `pulse_slow_consumer_disconnects_total` | counter | `client`: the Pulse client's **name** (a rename starts a new series; a deleted client, or a connection that is not a Pulse client, counts as `other`). pulsed reads the server's closed connection list whenever the VARZ slow consumer total grew (checked every alert evaluation tick, whether or not the `slow_consumers` rule is enabled), so a disconnect is counted within one interval. Bounded: only the newest 200 slow-consumer closes within the last 2048 closed connections are looked at per read, and closes from before pulsed started are not counted |
| `pulse_notifications_total` | counter | `notifier`, `result`: `sent`, `failed`, `suppressed` |
| `pulse_certificate_not_after_timestamp_seconds` | gauge | `certificate` |
| `pulse_acme_attempts_total` | counter | `result`: `ok`, `error` |
| `pulse_states` | gauge | `visibility`: `protected`, `public` (states defined) |
| `pulse_state_events_total` | counter | — (events the engine evaluated: those matching at least one state's filters) |
| `pulse_state_changes_total` | counter | `cause`: `event`, `tick`, `ttl`, `reset`, `backfill` (committed changes of a state's active or value) |
| `pulse_state_eval_errors_total` | counter | — (evaluations that failed; the state is left unchanged) |
| `pulse_state_eval_slow_total` | counter | — (state expression evaluations that took longer than 25 ms) |
| `pulse_state_lag_messages` | gauge | — (messages matching the engine's filters it has not processed yet) |
| `pulse_state_memory_bytes`, `pulse_state_window_memory_bytes` | gauge | — (estimated memory for definitions, compiled expressions and values; for window buckets and distinct keys) |
| `pulse_state_ticks_total` | counter | — (window decay ticks committed) |
| `pulse_mcp_tool_calls_total` | counter | `tool` (the MCP tool name); `outcome`: `ok`, `denied`, `error` |
| `pulse_state_reads_total` | counter | `result`: `ok`, `not_modified`, `not_found`, `unauthorized`, `rate_limited` (reads on the public API) |
| `pulse_state_actions_total` | counter | `outcome`: `queued`, `suppressed`, `skipped`, `error`, `dropped` (firings) and `delivered`, `retry`, `dead` (deliveries) |
| `pulse_state_change_events_total` | counter | `result`: `published`, `duplicate`, `error` (change events stored in `EVENTS`) |
| `pulse_state_change_events_coalesced_total` | counter | — (changes not published on their own because a newer change of the same state replaced them within a second) |
| `pulse_state_backfill_messages_total` | counter | — (messages read from `EVENTS` by backfills) |
| `pulse_state_backfill_seconds` | histogram | — (duration of a backfill, start to hand-over) |
| `pulse_state_backfill_partial_total` | counter | — (backfills committed with incomplete history) |
| `pulse_state_backfill_failures_total` | counter | — (catch-ups that did not reach the live engine within 60 s after three restarts with a halved span) |
| `pulse_state_events_unverified_total` | counter | `via`: `monitor` (pulsed's own watch of the state change subjects), `hook` (an outbound webhook skipped it) — messages on the state change subjects whose signature did not verify |
| `pulse_state_eval_aborted_total` | counter | `reason`: `cost` (the evaluation's cost budget ran out), `deadline` (the 40 ms time limit) |
| `pulse_backups_total` | counter | `result`: `ok`, `failed` |
| `pulse_backup_uploaded_bytes_total` | counter | — (encrypted bytes, after deduplication) |
| `pulse_tail_sessions` | gauge | — |
| `pulse_stream_bytes`, `pulse_stream_max_bytes`, `pulse_stream_messages`, `pulse_stream_consumers` | gauge | `stream` (`max_bytes` is -1 when unlimited) |
| `pulse_stream_first_timestamp_seconds` | gauge | `stream` (the oldest stored message: the real retention horizon) |

`route` is the first path segment only (`/api/admin/v1/clients`, `/api/v1/publish`, `/hooks`, `/ws`, `ui`), never an ID,
name or subject. Only the API's known segments become labels; anything else is `/api/admin/v1/other` or
`/api/v1/other`, so requests without a session cannot create new label values. Dashboard requests on the public
listener are counted under `listener="public"`.

## NATS

Collected from the NATS server's VARZ and JSZ at scrape time and cached for 5 seconds.

| Metric | Type |
|---|---|
| `nats_up` | gauge (1 when the server answered) |
| `nats_connections`, `nats_subscriptions` | gauge |
| `nats_connections_total` | counter |
| `nats_in_msgs_total`, `nats_out_msgs_total`, `nats_in_bytes_total`, `nats_out_bytes_total` | counter |
| `nats_slow_consumers_total` | counter |
| `nats_mem_bytes`, `nats_cpu_percent` | gauge |
| `nats_jetstream_storage_bytes`, `nats_jetstream_storage_max_bytes`, `nats_jetstream_memory_bytes` | gauge |
| `nats_jetstream_streams`, `nats_jetstream_consumers`, `nats_jetstream_messages` | gauge |
| `nats_jetstream_api_requests_total`, `nats_jetstream_api_errors_total` | counter |

Store size on disk, measured by pulsed rather than taken from JSZ (the directory walk is cached 30 s):

| Metric | Type | Meaning |
|---|---|---|
| `pulse_store_disk_bytes` | gauge | Bytes the JetStream store directory really uses on disk (after compression); absent when pulsed cannot fully read the directory |
| `pulse_store_fs_size_bytes`, `pulse_store_fs_avail_bytes` | gauge | Size and available bytes of the filesystem holding the store |

Plus the standard Go and process collectors (`go_*`, `process_*`).

## Useful queries

```txt
# Events stored per minute, all publishers
sum(rate(pulse_rollup_events_total{stream="EVENTS"}[5m])) * 60

# Days until a certificate expires
(pulse_certificate_not_after_timestamp_seconds - time()) / 86400

# Fill level of EVENTS
pulse_stream_bytes{stream="EVENTS"} / pulse_stream_max_bytes{stream="EVENTS"}

# Failed dashboard sign-ins
sum by (method) (rate(pulse_dashboard_logins_total{result=~"failed|throttled"}[15m]))

# Public API error rate
sum(rate(pulse_http_requests_total{listener="public",code=~"5.."}[5m]))
```
