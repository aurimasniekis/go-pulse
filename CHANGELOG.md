# Changelog

All notable changes are documented here. Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/);
versioning: [docs/VERSIONING.md](docs/VERSIONING.md).

## [Unreleased]

## [0.2.4] - 2026-12-20

### Changed

- Build tooling security update: the dashboard and the TypeScript SDK now build with vite 8.3.8 (was 8.3.5).

### Documentation

- Upgrading to 0.2.3 lists the `pulse_slow_consumer_disconnects_total{client}` metric and `GET /system/slow-consumers`.
- The plan records the dashboard event deletion (PL-BUS-010) as tested.

## [0.2.3] - 2026-12-19

### Added

- The `slow_consumers` alert names who was disconnected. pulsed reads the NATS server's closed connection list (CONNZ `state=closed`, the only place the server keeps the identity of a slow consumer) and maps the connection back to the Pulse client, e.g. "1 new slow consumers in the last 10 minutes: media-indexer (client), 1 slow-consumer disconnect, pending 3.2 MiB". Connections that are not Pulse clients are named by their own connection name or address; routes, gateways and entries that aged out of the closed list stay a count ("N not attributed").
- `GET /system/slow-consumers` (`system.read`): the server's slow consumer count by kind and the recent slow-consumer disconnects (time, Pulse client, connection name, reason, pending bytes, subjects). `GET /system/info` adds `server.slow_consumers_by_kind` and `commit`.
- Dashboard: a *Slow consumers* card on the System page lists those disconnects; the Overview's slow count and the firing alert link to it. The Overview shows the pulsed version and commit in its header and its Server card.
- New counter `pulse_slow_consumer_disconnects_total{client}`, by Pulse client name (`other` for connections that are not Pulse clients).
- Deleting events by subject filter: `POST /events/delete?confirm=<filter>` deletes events of `EVENTS` matching a filter within `evt.>`, either all of them, those stored before a time (`before`) or all but the newest N per subject (`keep`); `POST /events/delete/preview` shows what would go, from subject counts. The throughput counts and the subject index are corrected so they equal a fresh count of what is left, exactly once even across a crash; subjects with no event left leave the Subjects tree. One deletion at a time, never beside a backup, prune or restore (409). New permission `events.delete` (administrators), with a recent sign-in and second factor; every deletion is audited as `events.delete.start` (before the first batch) and `events.delete` (the outcome, with `complete`); a scan that stops early answers 504 and can be repeated. A scheduled backup that meets the deletion's lock retries every five minutes instead of skipping the day. The EVENTS rollup worker pauses while a deletion runs, so the charts catch up afterwards.
- Dashboard: **Delete events…** on the Subjects page (per row and in a subject's panel) and in the Explorer (from the applied subject filter), for administrators (`events.delete`). A dialog previews the count and subjects (all matching, older than a time, or keep the newest N per subject), asks you to type the filter, then shows the result or a partial (504) or busy (409) answer. New operator page *Deleting events* on what a deletion does and does not remove (backups, States, delivered webhooks, consumers).

### Upgrading

- **Migrations.** pulsed applies SQLite migration 0019 (`event_purge_batches`, the event deletion journal) at start. It only moves forward, so take the backup first.
- **Configuration.** No changes: no new, renamed or removed `PULSE_*` variables.
- **New permission.** `events.delete` (administrators only, with a recent sign-in and a second factor) gates deleting events from `EVENTS` by subject filter. Operators, auditors and viewers do not see the action. See [Upgrading to 0.2.3](https://aurimasniekis.github.io/go-pulse/operators/upgrades#upgrading-to-0-2-3).

## [0.2.2] - 2026-12-15

### Added

- `GET /system/info` reports `disk`: the bytes the JetStream store directory really uses on disk (after S2 compression) and the size and free space of its filesystem (`store_bytes` and `pulse_store_disk_bytes` are left out when the directory cannot be fully read, for example on a permission error, instead of reporting 0). New gauges `pulse_store_disk_bytes`, `pulse_store_fs_size_bytes` and `pulse_store_fs_avail_bytes`.

### Changed

- Dashboard: the Overview card now labels JetStream's figure "JetStream data (uncompressed)" against its limit and shows the real "On disk (compressed)" size against the filesystem; the System page does the same. The Storage & retention "Limit" row is now "EVENTS limit", with a hint that the forecast counts uncompressed bytes. The figure was never disk usage: JetStream counts message bytes before compression.
- The `stream_usage` alert's description and message now say it measures JetStream's uncompressed stored data against its storage limit (the quota), not disk usage.

### Upgrading

No migrations and no configuration changes. pulsed reads the NATS store directory to report on-disk usage; the reference
compose already gives it the NATS data volume. See [Upgrading to 0.2.2](https://aurimasniekis.github.io/go-pulse/operators/upgrades#upgrading-to-0-2-2).

## [0.2.1] - 2026-12-11

### Fixed

- Dashboard: added a favicon (SVG, PNG fallbacks and apple-touch-icon) from the Pulse logo.
- Dashboard: roomier table rows, so tag chips and badges no longer touch the row borders (dense tables are unchanged).
- Dashboard: Clients page columns rebalanced; grants show as wrapped chips with "+N more" and the full list on hover.

### Upgrading

No migrations and no configuration changes: see [Upgrading to 0.2.1](https://aurimasniekis.github.io/go-pulse/operators/upgrades#upgrading-to-0-2-1).

## [0.2.0] - 2026-12-11

### Known limitations

- No external review: nobody other than the author has reviewed the code, the key handling or the backup format.
- The reference deployment is not yet verified on a real VM behind Cloudflare (firewall, ban enforcement, IPv6 client
  addresses and host roles were tested in containers only).
- The sizing spike (about 10 GB of events, 5,000 subjects) has not been run, so the memory budget and the
  subject-cardinality guideline are provisional.
- Webhook verifiers are tested against documented vectors, not live GitHub or Stripe deliveries; single sign-on is
  tested against an in-process identity provider, not a live one such as Keycloak or Entra ID.
- The MCP server is tested against in-process clients, not live Claude or ChatGPT connections, and state actions are
  not verified against live Telegram or Discord notifiers.
- A `subscribe` grant can pull from another client's consumer on the same stream if it knows the consumer's name.
- `EVENTS` cannot be shrunk from Pulse: a lower `PULSE_EVENTS_MAX_BYTES` is ignored with a warning.
- Exactly-once delivery beyond JetStream's two-minute de-duplication window is not provided, and shared-secret webhooks
  have no replay protection.
- No visual regression tests for the dashboard; browser tests run in Chromium only.
- States are read from `EVENTS` only (one ordered consumer, no user streams), a state cannot read another state's
  value, and a decay tick does not re-run `set` or `clear`. The SSE watch, a NATS read path with SDK helpers and `pulse
  state get` in the CLI are not in this release.
- The prod-profile refusals do not yet cover every unsafe combination, and the refusal to put the database on a network filesystem is implemented but untested.
- The Terraform provider's `pulse_state_action` resource and MCP tool allowlists arrive with the provider's own release.

### Security

- Changes that widen access, so review them before you enable the features: the MCP server with its OAuth 2.1 flow and
  new credential types (ADR-0049, ADR-0050); `publish_event`, the first MCP tool that publishes, behind the
  `events:publish` scope and a `publish` grant; the `webhooks.replay` permission for replaying stored events to a
  webhook (ADR-0053); state actions, which send state values to outbound webhooks and alert notifiers (ADR-0054);
  and a `blobs` grant that may now delete consumers. The MCP server is off by default.
- Hardening: corrupt or stale MCP tool allowlists fail closed, deleted MCP apps are remembered so their tokens stay
  refused, client account updates that shrink the account are always applied, and the state-read grant check no longer depends on whether the state exists.

### Added

- `pulse sub --until <time|duration>`: stop the subscription (exit 0) once events pass that stored time, inclusive, for replay
  windows. It takes the same forms as `--since` (a duration counts back from now) and works with `--since`, `--seq` and `--new`;
  once the local clock is past the time, it ends when the server has nothing left to deliver (not on a quiet period), and fails after 2 minutes without progress. A date-only value is local midnight. `--since` after `--until`, `--new` with a past `--until`, and `--durable` are errors. SDK: `pulse.Event.Pending` (JetStream NumPending) and `Subscription.Pending(ctx)`, the number of matching events the subscription has not finished with (still to be delivered, or delivered but not yet handled or dropped), counted in consumer sequences so other subjects and a start past the end never hold it up.

- State actions: call an outbound webhook or send an alert when a state is set, cleared or changes, or has held its value
  for a while, with an optional condition, a cooldown and a switch to leave the value out. Firings are queued in the same
  transaction as the change, so a crash or restart neither loses nor repeats one; backfills, and changes more than 5 minutes
  old when processed, never fire. Webhook actions use the hook's signing, destination checks, retries and delivery log
  (`Pulse-Event-Id` for de-duplication); alert actions use the alert history and notifiers, and resolve when the state next
  changes. Admin API `/states/{id}/actions`, metric `pulse_state_actions_total`, database migration 0018. See ADR-0054.
- State history: `GET /states/{id}/history` and a timeline on the state's page list its past values from its change events,
  with a time range and paging.
- Dashboard: the state drawer has Overview, History and Actions tabs. Actions show a dropped counter and mark an action
  whose hook was deleted.
- Explorer saved views are kept in pulsed, per user (`/explorer/views`: list, save, rename, replace, delete; at most 50
  per user), so they follow you across browsers; views kept in the browser by earlier versions can be imported once. See
  ADR-0052.
- Explorer export streams from the server (`GET /events/export`, NDJSON or CSV) for the applied filters instead of the loaded rows,
  within the Explorer's read budgets and hard caps (10,000 events by default, at most 50,000; 1,000,000 scanned messages, 64 MiB,
  60 s). A stopped export ends with a marker line and the dashboard says why and where to continue. CSV cells that could run as
  spreadsheet formulas are quoted. A client that stops reading is dropped by a per-write deadline and frees its export slot. Every export is audited
  (`events.export`).
- Replay stored events to an outbound webhook (`POST /hooks/outbound/{id}/replays`; Webhooks page and Explorer, administrators
  only through the new `webhooks.replay` permission): filters and time range, oldest first, through the normal delivery path
  (signature, SSRF guard, delivery log), marked with `Pulse-Replay` headers and a `replay_job` in the log, capped (10,000
  events), rate limited (50 a second), cancellable, with visible progress and audit entries. See ADR-0053.

- MCP server (`PULSE_MCP`, off by default): AI apps read events and states over the Model Context Protocol at
  `/api/v1/mcp` on the public listener, with the same grant checks as the HTTP API. HTTP tokens work as bearer tokens;
  with `PULSE_MCP_OAUTH`, remote apps such as Claude and ChatGPT connect with OAuth 2.1 (metadata, dynamic registration,
  PKCE, refresh rotation, revocation) after an operator approves them on a consent page with the grants they may use.
  Twelve tools: `whoami`, `system_info`, `search_events` (time range, type, text and JSON filters, newest first, paged),
  `get_event`, `read_events`, `publish_event`, `list_states`, `read_state` (optionally with the signed latest change and its
  verification), `list_streams`, `stream_stats`, `list_alerts` and `alert_history`, plus three read-only resources. Each runs the
  HTTP API's grant checks; pages hold at most 50 events of at most 1 KiB of payload; every call is audited (`mcp.call`) and
  counted (`pulse_mcp_tool_calls_total`). Publishing needs the new `events:publish` scope and a `publish` grant the operator types
  at consent. See the "AI apps (MCP)" guide and ADR-0049 and ADR-0050.
- Dashboard: an MCP apps page (connection snippets, the tools and the grant each needs, OAuth status, connected apps with
  disconnect and delete) and the consent page for apps connecting with OAuth.
- MCP tool allowlists: an operator can limit an OAuth app or an HTTP token to some MCP tools, on the MCP apps page
  (**Limit tools**) or, for an app, on the consent page. Tools outside the list are hidden from `tools/list` and refused on
  every call (audited as denied); the grants still apply to the tools that are allowed. The default stays every tool.
  Admin API: `PUT /mcp/apps/{id}/tools`, `PUT /mcp/tokens/{id}/tools`, `tools` on `/mcp/requests/approve`; `/mcp/apps` also
  lists the tools, prompts and active HTTP tokens. See ADR-0055.
- MCP prompts: `summarize_events`, `state_changes_today` and `explain_alert`, offered only to apps that may use the tools
  they need, rate limited and audited like tool calls.
- Python and TypeScript SDKs verify state change signatures, as the Go SDK does: subscriptions on `evt.pulse.state.>` drop and
  report events that fail (`state_keys`/`stateKeys`, `state_keys_func`/`stateKeysFunc`, opt-out `unverified_state_changes`/
  `unverifiedStateChanges`), with `verify_state_change`/`verifyStateChange` and `fetch_state_keys`/`fetchStateKeys` for direct use.
  The Python package now depends on PyNaCl.
- Conformance vectors for the state signature (`sdk/conformance/statesig.json`): fixed test keys, valid messages and negative
  cases (wrong subject, ID or body, unknown key, malformed or duplicate headers, mismatched `Nats-Subject`). The Go, Python and
  TypeScript tests all read them, so a plain NATS client can check its own verifier against them.
- Python and TypeScript SDKs: `respond` serves request/reply (needs a `reply` grant). `make test-sdk-interop` now covers
  request/reply and state change verification from Python and TypeScript, against a Go requester and responder, under the
  ADR-0044 reply grants.
- Admin API: `/mcp/apps`, `/mcp/requests` (get, approve, deny), `/mcp/connections/{id}/revoke`, `DELETE /mcp/apps/{id}`.
- Admin API: `GET /states/engine` reports the States engine's health (lag, progress, evaluation, error and abort counters
  since start, memory) from what the `pulse_state_*` metrics already measure.
- Admin API: `GET /system/info` `server` also reports TLS settings, the connection limit, routes, leaf nodes, the cluster and
  leaf listeners and the JetStream domain.
- Explorer API: `end_time` and `to_seq` bound a query by stream time or sequence in both directions, `start_time` now also works
  newest first (as the oldest event wanted), and pages report `scanned_seq`, the last sequence the scan covered. A start after the
  end answers 422. Times are stream time, not `ce-time`.
- Public API: `GET /events` takes `until` (stream time, inclusive).
- Live tail (admin): `type`, `header`, `contains` and `json_path`/`json_value` filters with the Explorer's semantics, and a
  `from_seq` parameter to replay from a sequence before going live.

### Changed

- Built with Go 1.27.5; `golang.org/x/net` and the other `golang.org/x/` modules are refreshed.
- Docs: the README and the website cover States and AI apps (MCP): feature entries, a refreshed screenshot table (Overview,
  Live tail, States, the MCP apps page and the consent page among them), and a dashboard guide section for the MCP apps
  page and the consent page. The screenshots were regenerated for the current dashboard (the MCP apps entry in the
  sidebar, the MCP settings) and the screenshot stack now runs with MCP and OAuth on.
- Docs site tooling: vite and esbuild are pinned to patched versions through a pnpm override (vite 6.4.6, esbuild 0.25.12),
  which closes the nine Dependabot alerts in `site/pnpm-lock.yaml`. The site content is unchanged.
- Python and TypeScript SDKs: a subscription to events under `evt.pulse.state.>` (or `evt.>`) now verifies each state change
  signature before yielding it. An existing subscriber that has no state keys stops receiving those events (a single
  `StateKeysMissing` error is reported through `on_error`/`onError`) until it passes `state_keys`/`stateKeys` or
  `state_keys_func`/`stateKeysFunc`, or opts out with `unverified_state_changes`/`unverifiedStateChanges`. Python now depends on
  `pynacl>=1.5,<2`.
- MCP OAuth (security review of the first release, ADR-0050): a known OAuth token that has expired or been replaced by a
  refresh answers 401 without feeding the ban detector (only values that are no token do), and the previous access token
  works for 60 seconds after a refresh; the registration, authorization, token and revoke limits count IPv6 callers by /64
  and a refused request never spends the shared ceiling; an app has at most 20 open authorization requests and expired ones
  are deleted when a new one is stored; a refresh needs `client_id` and may not name a scope other than the connection's.
- `PULSE_MCP_OAUTH_REGISTRATION=false` now stops only new registrations: apps that are already connected keep working
  (before, it also stopped their tokens).
- Dashboard: new design tokens for light and dark (indigo accent, four status tones, 12/13/14/16/20 px type, 28 px action
  icons, sentence-case badges and table headers, focus ring), checked by a contrast test; a refreshed sidebar and header with a
  firing-alert count on the Alerts entry, an icon on every page header, and shared empty-state and card-heading components.
- Dashboard: helper text now sits under its input (label, input, description, error) in every form, and monospace
  fields no longer make their label monospace.
- Dashboard: every status badge, alert and button uses one of four status tones through `statusColor()` instead of
  per-page hues.
- Dashboard: Settings is split into Preferences (this browser), Server configuration (read-only) and Single sign-on;
  the server configuration moved to `/settings?tab=server`. The drawer-or-route rule is recorded in ADR-0047.
- Dashboard: the Overview opens with a health strip (NATS, JetStream, States engine, backups, certificates, alerts), a stream
  picker and a range control kept in the URL (`?stream=&range=`), KPIs with the change against the previous period, a streams
  table with fill bars, NATS server and storage cards (TLS, mode, leaf nodes and routes, connections, slow consumers,
  JetStream errors) and a needs-attention list built from firing alerts, state errors, failed webhooks and active bans. Cards
  for pages a user may not read are left out.
- Dashboard: the Explorer is redesigned. A shared filter bar (Field wrapper, labelled Order control) takes a range picker with a
  start and an end, either of them optional, for both newest-first and oldest-first reads (`start_time`, `end_time`, `to_seq`
  in the URL); the Audit filters and the Alerts history use the same range picker. A scan strip shows the last scanned
  sequence, the share of the stream scanned, the matches, the browser-timed seconds, **Continue scan** and **Scan to end**, and a
  partial scan with no match yet reads "No match yet", never "No events match". The table is an ARIA grid with keyboard
  navigation, a compact or comfortable density, a row-actions menu and a client-side NDJSON export of the loaded rows. The
  detail opens in a docked pane (JSON / Text / Hex payload, previous and next, copy as curl with a placeholder token, JSON,
  payload, replay command or link, and filter by a value); the focused event is the `focus` URL parameter. Filters can be saved
  as views in the browser's storage. Shortcuts: `f` subject filter, `j` `k` or `[` `]` step, `Esc` close.
- Dashboard: Live tail is redesigned on the shared filter bar (stream, subjects, type, headers, payload contains, JSON path and
  value; the filters are kept in the URL and a change applies by itself while the tail runs). **Pause** now buffers: events keep
  arriving, a counter shows "N new", and Resume shows every one of them (before, a paused tail dropped them). The list also
  freezes while the pointer is over it. Events sampled out by the 200/s limit show as gap rows and in a sampling meter; the
  connection chip reads live, connecting, reconnecting (the browser resumes by itself after the last event it got), stopped or
  failed, and after a stop or a failure **Fill the gap** replays stored events from the last sequence seen (`from_seq`) and
  skips repeats. A row opens in the Explorer at its sequence (`focus` and a `to_seq` just above it, with the same filters).
  Filters can be saved as views in the browser's storage. Shortcuts: `p` pause, `s` start or stop, `c` clear, `f` subject
  filter, `j` `k` or `[` `]` step, `e` open in the Explorer, `Esc` close.
- Dashboard: the States page shows an engine strip (health and lag, definitions in use, memory, errors since start) and a
  status pill per state (active, cleared, backfilling, disabled); the create button is now "New state".
- Docs: the dashboard guide and every screenshot in `site/public/screenshots` show the v0.2.0 interface (placeholder data),
  including the Overview, Explorer, Live tail, States and the three Settings tabs, with the keyboard shortcuts.
- Dashboard (States): a state grant on a token is checked against the state name grammar as you type; the "wide" badge
  marks every filter that matches events of every domain (`evt.*.…`), not only `evt.>`; a dry run's result is marked
  stale once the definition is edited after it; a list with more than one page loaded (a search) refreshes once a minute
  instead of every 10 seconds.
- Docs: the States guide lists the expression builtins (allowed, changed from expr-lang, Pulse-only and disabled),
  checked against the code by a test, and says that change announcements go out once per commit batch with the latest
  value.

### Fixed

- `pulsed banagent` no longer logs a WARN when pulsed is still starting: failed polls of the ban feed before the first
  success (for up to 30 seconds) log at INFO. A feed that is lost after it has worked, or that stays down past that,
  still warns.
- MCP: an allowlist that names no tools is now reported as `[]` by the admin API (apps, pending requests, tokens, and `mcp_tools` of an HTTP token) instead of being left out, which read as "every tool". The access check already allowed no tools; only the report was wrong.
- MCP consent: approving a consent page no longer puts back a tool list that an operator narrowed after the page was opened;
  the page sends its tools only when the operator changed them there. A stored tool list that is corrupt (a JSON `null`)
  now allows no tools instead of every tool.
- MCP: deleting an app no longer makes its old tokens look like guessed ones. The tokens are remembered (as hashes) until a
  day after they would have expired, so a deleted app that keeps calling gets 401 `invalid_token` without feeding the ban
  detector.
- Client account updates that shrink the account (for example after a revocation) are always applied, even when the
  account is over the size limit, so the sync no longer fails on the size guard in that state.
- The Explorer, the replay API and the dashboard no longer fail a whole page because one stored event has an unreadable
  header block: it is listed in place as a marked placeholder (`undecodable`, with its sequence, subject and stored
  time, and no headers or payload), and reading that one event answers a clear error (422; the MCP `get_event` answers
  "event not found"). Newest-first paging past two or more adjacent unreadable events, and a start or end time that
  lands on one, no longer repeat or fail the page.
- A manual webhook retry and the state change recovery check drop the read headers of a stored event before using it,
  and are covered by tests with a publisher-set `Nats-Subject` header.
- A `blobs` grant lets a client delete the object-store read consumers it creates, on the blobs stream only, which
  quiets a permissions violation the TypeScript client caused.
- A state read checks the token's grants whether or not the state exists, so a missing state and an ungranted one do the
  same work. The public state document's `$schema` link is documented, and tests pin the ETag's visibility prefix and
  that publishing to the reserved state and alert subjects stays denied for a broad publish grant.
- States: a value that a backfill re-derived while rebuilding windows could be committed and announced with
  `window.<name>.partial == true` until the next decay tick when a bucket boundary fell between
  the newest replayed event and the time the backfill started. The hand-over now runs the decay tick that is already due,
  so the first committed value reads the windows at engine time (ADR-0051). Complete history is still claimed only from
  where the backfill started reading.
- States: a definition compile stopped because pulsed was shutting down is no longer kept as the definition's compile
  error.

## [0.1.9] - 2026-12-01

### Known limitations

- No external review: nobody other than the author has reviewed the code, the key handling or the backup format.
- The reference deployment is not yet verified on a real VM behind Cloudflare (firewall, ban enforcement, IPv6 client
  addresses and host roles were tested in containers only).
- The sizing spike (about 10 GB of events, 5,000 subjects) has not been run, so the memory budget and the
  subject-cardinality guideline are provisional.
- Webhook verifiers are tested against documented vectors, not live GitHub or Stripe deliveries; single sign-on is
  tested against an in-process identity provider, not a live one such as Keycloak or Entra ID.
- A `subscribe` grant can pull from another client's consumer on the same stream if it knows the consumer's name.
- `EVENTS` cannot be shrunk from Pulse: a lower `PULSE_EVENTS_MAX_BYTES` is ignored with a warning.
- Exactly-once delivery beyond JetStream's two-minute de-duplication window is not provided, and shared-secret webhooks
  have no replay protection.
- No visual regression tests for the dashboard; browser tests run in Chromium only.
- States are read from `EVENTS` only (one ordered consumer, no user streams), a state cannot read another state's
  value, and a decay tick does not re-run `set` or `clear`. The SSE watch, a NATS read path with SDK helpers, `pulse
  state get` in the CLI and a history chart on the state page are not in this release.
- Right after a state is created, enabled or backfilled, a window's partial flag can read true for up to one bucket width before it clears; counts are correct.
- The prod-profile refusals do not yet cover every unsafe combination, and the refusal to put the database on a network filesystem is implemented but untested.

### Security
- Grants under `_sys.alert.` are now subscribe-only. Before, a client or HTTP token could be given `publish`,
  `request` or `reply` on `_sys.alert.>` and forge alert notifications. Creating or changing a client or token
  with such a grant now fails with 422 ("alert subjects are subscribe-only"). Nothing breaks on upgrade: grants
  already stored are kept and load as before, but they no longer do anything, because the NATS permissions of every
  client now deny publishing to `_sys.alert.>` (applied at the next account push), and the HTTP publish and request
  bridge refuse those subjects for every token. Review existing grants and remove any `publish`, `request` or
  `reply` grant on `_sys.alert.` subjects; `subscribe` is unchanged.
- Grants under `_sys.state.` (state change notifications) are subscribe-only, like `_sys.alert.`: `subscribe`
  grants on `_sys.state.>` (or a narrower subject) are now accepted on clients and HTTP tokens, while `publish`,
  `request` and `reply` grants there are refused with 422 ("state change notifications are subscribe-only"). Every
  client's NATS permissions now deny publishing to `_sys.state.>` (applied at the next account push), and the HTTP
  publish and request bridge refuse those subjects with 403 for every token.

### Added
- **States** (see [States](https://aurimasniekis.github.io/go-pulse/operators/states/)): a state is a current value that
  pulsed derives from events (for example "is the car moving?"), kept by an engine that reads `EVENTS` in order,
  served over HTTP and rebuilt from history when needed. The entries below describe its parts: the engine, the
  expression sandbox, windows, backfill, the admin API, the dashboard page, HTTP reads and signed change messages.
  Settings: `PULSE_STATES_MAX` (default 4096, 1 to 16384), `PULSE_STATES_MAX_WINDOWS` (default
  `min(1024, 4 × PULSE_STATES_MAX)`), `PULSE_STATES_MAX_PROGRAM_BYTES` and `PULSE_STATES_PUBLIC` (default `false`: public
  states are served as protected until it is on).
- **Change events in `EVENTS`.** Every committed change of a state is also stored as an ordinary event
  `evt.pulse.state.changed.<name>` (type `pulse.state.changed.v1`, source `pulsed`, signed; at most one per state per second in normal operation, not limited while draining at shutdown) for states with `change_events` on, the default. Ordinary `subscribe` grants, outbound webhooks, replay and
  the explorer see them, and **whoever may subscribe to a state's change subject reads its value, whatever the state's
  visibility**: set `change_events` to false for a state whose value must stay behind its `state` grant. **On upgrade, a
  subscriber, durable consumer or outbound webhook whose filter covers `evt.pulse.state.changed.*` (for example
  `evt.>`) starts receiving these events once a state publishes them**; narrow the filter or turn the state's change
  events off to avoid it. Go SDK subscribers receive them only once given the signing keys. Nobody but pulsed can publish
  under `evt.pulse.state.>`. The core notification `_sys.state.<name>` is not rate limited either: it is sent after each commit with the latest value (several changes in one commit batch produce one notification).
- Dashboard: a **States** page under Events (permissions `states.read` and `states.write`). It lists states with
  their value, visibility and error counters and shows the configured limits. A detail view shows the current value,
  the source event, per-window aggregates with partial, overflow and backfilling badges and a copyable `curl` for the
  read URL, with reset, backfill and delete. The editor covers filters, expressions, windows, TTL, visibility, change
  events and backfill, warns when a state is public or publishes its value into EVENTS, and has a dry-run **Test**
  panel. The HTTP token form now offers the `state` grant (a state name or pattern); **Never expires** stays
  available for narrow `state` grants, exactly as the server decides.
- States admin API: `GET/POST /api/admin/v1/states` (paged list, create), `GET/PUT/DELETE /states/{id}` (the state with
  its value, `backfilling` and per-window aggregates; replace with the `version` you read; delete with
  `?confirm=<name>`), `POST /states/{id}/reset`, `POST /states/{id}/backfill` and `POST /states/test`, a dry run of an
  unsaved definition against the newest matching events (at most 20; the API also takes a sample `event`), with the windows after each event
  and a simulated tick at the end of each window. New permission `states.write` (administrators and operators);
  `states.read` stays with every role. Creating a public state, editing one that is or stays public, or changing a state's visibility, needs recent authentication. Invalid expressions are
  refused with 422 and the compiler's message. Every definition change, reset and backfill is audited. The regular
  expressions of one definition share a compile budget that refuses expensive ones at create time (enforced on create, update and the dry run). The dry run answers 429 with
  `Retry-After` while two dry runs are in progress, and it does not count `pulse_state_eval_errors_total`. A `PUT`
  replaces the whole definition: omitting `change_events` or `enabled` sets them back to true.
- State reads over HTTP: `GET /api/v1/states/{name}`
  returns `{name, active, value, since, changed_at, expires_at, enabled}` and `GET /api/v1/states/{name}/value` only
  the value. HTTP tokens get a new grant action `state` whose subject is one state name or a pattern (`car.driving`,
  `car.*`, `home.>`); clients refuse it. A protected state needs a token with a matching `state` grant; a state
  marked public is readable without a token only while `PULSE_STATES_PUBLIC=true`. Without a token, and for a token
  without a matching grant, missing, protected and (with the switch off) public states all give the same 404, which
  does not count toward bans; an invalid token gets 401 and does. Requests without a token are limited to 2 per
  second (burst 10) per address. Responses are never cached (`no-store` for browsers and CDNs, `Vary:
  Authorization`), carry an `ETag` and answer `If-None-Match` with 304. Timestamps appear on public reads only for
  states with `public_times`. New metric `pulse_state_reads_total{result}`.
- Never-expiring HTTP tokens may now also carry narrow `state` grants: one state name, or a pattern without `>`
  whose first token is literal and not `pulse` (`car.driving`, `car.*`, `home.*.open`). Any mix of narrow publish grants and such `state` grants qualifies, including a token with only `state` grants (a widget that only reads). Broad patterns (`>`, `*`, `car.>`, `*.driving`) and every action other
  than publish and state are still refused with 422 naming the grant; the publish rule is unchanged. Expiring tokens
  may hold any state pattern, `pulse.*` included.
- States backfill: creating or enabling a state, or changing its
  filters, rules, initial value, TTL or backfill settings, now re-derives its value from `EVENTS` instead of starting
  empty: `last` (the default) from the newest message of each matching subject (at most 1 000 subjects; beyond that
  the state starts from its initial value and says why), `replay` from every matching event of the last
  `backfill_seconds`, `none` from the initial value. New or changed windows are rebuilt from the stream (at most
  200 000 messages or 60 s per catch-up, one at a time; events published since the change always count); when a cap
  moves the start forward or older events were discarded, the window reads `partial` from where its data starts.
  Live events are applied exactly once around the hand-over. The request is stored with the definition, so a restart resumes an unfinished backfill; meanwhile the
  state keeps its previous value. When the engine finds its checkpoint ahead of `EVENTS` (a restored stream), every
  enabled state is backfilled and its windows rebuilt. Database migration 0014. New metrics:
  `pulse_state_backfill_messages_total`, `pulse_state_backfill_seconds`, `pulse_state_backfill_partial_total` and
  `pulse_state_backfill_failures_total`.
- New setting `PULSE_STATES_MAX_PROGRAM_BYTES` (default `64MiB`, 1MiB to 4GiB): a global budget for the estimated size of all compiled state expressions. Creating a state, or updating one so its expressions grow, beyond the budget is refused with 422. The estimate is deterministic and covers the expression tree, string literals and, for regular expressions, an upper bound of the compiled program; regular expressions also have hard limits beyond their instruction count, so expensive ones are refused at create time. Lowering the budget deletes nothing; it logs a warning at start. The estimate of each state is kept with it (database migration 0013, refilled at start).
- States engine: the evaluation engine now runs inside pulsed. With no states defined it
  reads nothing. It evaluates states from one ordered consumer on `EVENTS`, commits values with its checkpoint, and
  applies TTLs. Each change is announced on `_sys.state.<name>` and, for states with change events on, stored as an
  event `evt.pulse.state.changed.<name>` (type `pulse.state.changed.v1`, at most one per state per second in normal operation). Database
  migration 0012 adds the cause of a state's last change. New metrics: `pulse_states`, `pulse_state_events_total`,
  `pulse_state_changes_total{cause}`, `pulse_state_eval_errors_total`, `pulse_state_lag_messages`,
  `pulse_state_change_events_total{result}` and `pulse_state_change_events_coalesced_total`.
- State change events and `_sys.state` notifications are signed by pulsed (Ed25519, header `Pulse-State-Signature`),
  so readers can authenticate them. The key is added to `keys.enc` at the next start; existing keys are unchanged.
  Outbound webhooks skip state change events that fail verification, the explorer and the live tail return
  `verified` for these subjects, and the new metric `pulse_state_events_unverified_total{via}` with the built-in alert
  `state_unverified` reports failures. The public keys are at `GET /api/v1/state-keys` (no token needed) and at
  `GET /api/admin/v1/states/keys` (new permission `states.read`, held by every role). The Go SDK adds `pulse.VerifyStateChange` and the `statesig` package.
- The Go SDK verifies state change events by default on every `Subscribe`: a subscription delivers only the messages
  under `evt.pulse.state.>` whose signature verifies and reports the others to `OnError` as `pulse.ErrStateUnverified`
  (a durable subscription terms a definite failure; with `pulse.StateKeysFunc` it naks one whose key is not known yet,
  and with a static `pulse.StateKeys` list it terms one with an unknown key). Supply the keys with
  `pulse.StateKeys` (pin them; the keys are listed at `GET /api/v1/state-keys`) or `pulse.StateKeysFunc`
  (with `pulse.FetchStateKeys(ctx, client, baseURL)`, which reads the public endpoint without a token); `pulse.UnverifiedStateChanges()` opts out. Without keys these events are dropped
  and `pulse.ErrStateKeysMissing` is reported once, so an existing SDK subscriber on `evt.>` receives state change
  events only once it has keys. A durable with `pulse.StateKeysFunc` terms (and reports as `ErrStateUnverified`) a
  state change event whose keys could not be obtained after `pulse.StateMaxDeliveries` deliveries (default 10, about
  8.5 minutes; every durable, or at the bound durable's `MaxDeliver` when lower; raise it with `StateMaxDeliveries` for a long outage) and reports it once as `pulse.ErrStateDropped`
  (which also matches `ErrStateUnverified`), so a
  lasting key fetch outage cannot fill the server's `MaxAckPending` and stall the ordinary events of a
  durable.
- States windows: windowed aggregates. A state can keep up to 4 sliding windows (1 minute
  to 7 days) with count, sum, min, max, average and distinct keys, stored as 60 buckets per window and committed with
  the state values. As time passes and events leave a window, the state's value is re-evaluated (a decay tick, about
  1 s after the bucket boundary) so counts fall back without new events; no tick runs while the engine is catching up
  after a restart. New metrics: `pulse_state_ticks_total`, `pulse_state_memory_bytes` and
  `pulse_state_window_memory_bytes` (estimated memory of definitions and values, and of windows).

### Changed
- A client can now hold up to 256 grants (was 64), in the API and the OpenAPI document, so a client with one durable
  consumer per subscription fits. HTTP tokens keep their limit of 64 grants. All clients share one account size limit
  (roughly 1,400 durable grants in total); a change over it is refused with 422.
- Subjects under `evt.pulse.state.>` are reserved for pulsed, which publishes state change events there. Every client's NATS permissions now deny publishing there, even with an `evt.>` publish grant
  (existing clients get this with the next account push, at start and every minute after). HTTP publish (single and
  batch), the request bridge and the dashboard's publish answer 403 for these subjects. New publish, request or reply
  grants (tokens and clients) and inbound webhooks under them are refused with 422; a webhook stored earlier with such
  a subject answers 403 and publishes nothing. Subscribing to them stays an
  ordinary `subscribe` grant.

### Fixed
- The dashboard's NATS server views work again after nats-server restarts (pulsed re-resolves the server ID on reconnect).
- Event reads, the explorer and hook retries consistently use the subject, sequence and time JetStream stored.
- States: expensive anchored regular expressions (`^`) are refused with 422 at create time. Ordinary patterns are not affected.

## [0.1.8] - 2026-11-30

### Added
- HTTP tokens can be created without expiry (`never_expires: true` on `POST /tokens`) for phone and IoT publishers that
  are hard to rotate. Only publish-only tokens qualify, and every subject must start with literal
  `evt.<domain>.<entity>`, have at least 4 tokens and no `>` (`*` from the 4th token on); other requests get 422. Such
  a token stays active until it is revoked. Token responses gain `never_expires` and omit `expires_at` for these
  tokens. Existing tokens and the defaults (365 days, at most 3650) are unchanged. The database migration makes
  `http_tokens.expires_at` nullable. The dashboard's token form has a **Never expires** option (enabled only when the
  grants qualify, with the reason when not) and the list shows **Never**; the website documents the rule.
- States expressions: the sandbox that evaluates state expressions, built on the new
  dependency `github.com/expr-lang/expr` v1.18.1. Expressions are limited in size (2 KiB, 256 nodes), memory and
  work (a deterministic cost budget per evaluation, with a 40 ms time limit as a backstop), and cannot read the clock
  or use regular expressions built from event data. Only an allowlist of expression functions is available, and
  the ones that could be slow or order-dependent (`uniq`, `keys`, `values`, `toPairs`, `toJSON`, `fromJSON`, `replace`,
  `trim`) are bounded, sorted or capped. New metrics: `pulse_state_eval_slow_total`
  (evaluations slower than 25 ms) and `pulse_state_eval_aborted_total{reason}` (evaluations stopped by the cost
  budget or the time limit).
- States storage: database migration 0011 (states, current values, window buckets and
  distinct keys) and the store behind it, with validation (names, filters, windows, size limits), audit entries
  (`state.create`, `state.update`, `state.delete`, `state.reset`) and optimistic concurrency. New settings:
  `PULSE_STATES_MAX` (maximum number of states, default 4096, 1 to 16384), `PULSE_STATES_MAX_WINDOWS` (windows in total, default `min(1024, 4 × PULSE_STATES_MAX)`, from 0 to `4 × PULSE_STATES_MAX` and at most 16384) and `PULSE_STATES_PUBLIC` (allow public states, default false). Lowering a
  limit never deletes anything; it only blocks creating more.

### Security
- A `reply` grant now answers only the clients allowed to request the subject it serves (a `request` or `publish`
  grant that overlaps it) and the HTTP request bridge. Generated client permissions no longer enable NATS response
  permissions, so the fixed denies apply to responses too (ADR-0044). Requesters must use their Pulse inbox prefix,
  as the SDKs do.
- The HTTP request bridge uses its own NATS connection and a random reply subject per request.
- nats-server is updated to v2.15.3.

### Changed
- Responders (clients with a `reply` grant) reconnect once after the upgrade, and again when the set of clients
  allowed to request from them changes. A responder that answers a reply subject outside those clients' inboxes now
  gets a permissions violation.

The known limitations that still hold are listed under Release status in the
[security model](https://aurimasniekis.github.io/go-pulse/security/).

## [0.1.7] - 2026-11-19

Includes every change from 0.1.6, which was tagged but not published: its image failed the release's vulnerability
scan.

### Security
- `golang.org/x/net` is updated to v0.62.0 for CVE-2026-78661 (denial of service in `x/net/html` through crafted
  HTML).

The known limitations that still hold are listed under Release status in the
[security model](https://aurimasniekis.github.io/go-pulse/security/).

## [0.1.6] - 2026-11-19

Tagged but not published: the release workflow stopped at its vulnerability scan (CVE-2026-78661, fixed in 0.1.7).
No image or GitHub release exists for 0.1.6.

### Added
- `Subscription.Drain(ctx)` in the Go SDK: a graceful stop that lets delivered events finish and ack before the
  subscription closes. `Stop()` can leave an event delivered during shutdown unacked, so it is redelivered only after
  AckWait.

### Security
- Built with Go 1.27.4 (GO-2026-6859: an HTTP/1 server crash caused by a `MaxBytesReader` header race in `net/http`,
  fixed in 1.27.4).

## [0.1.5] - 2026-10-29

Includes every change from 0.1.4, which was tagged but not published: its image failed the release's vulnerability
scan.

### Security
- `github.com/go-jose/go-jose/v4` is updated to v4.1.6 for CVE-2026-116587 (denial of service when parsing JWKs that
  contain RSA keys). `pulsed` parses the JWKS of configured single sign-on providers with it, so a hostile or
  compromised provider could cause a denial of service.

## [0.1.4] - 2026-10-29

Tagged but not published: the release workflow stopped at its vulnerability scan (CVE-2026-116587, fixed in 0.1.5).
No image or GitHub release exists for 0.1.4.

### Fixed
- The System page and a client's page show each connection's round-trip time in milliseconds, like the NATS card,
  instead of the raw NATS value (`1.371958ms` next to `910µs`).
- An event's size is the same everywhere: subject, headers and payload, as in the Explorer list and the rollups. The
  event detail (`GET /api/admin/v1/events/{stream}/{seq}`) and the live tail (dashboard and `GET /api/v1/tail`)
  counted only the subject and payload.
- Connection snippets for a new client or HTTP token show only what its grants allow. A client without a subscribe
  grant no longer gets a subscribe example on `evt.example.>`, a client with only a durable grant gets a durable
  subscription, and a token gets only the publish, replay and tail examples its grants allow.
- The Audit page shows the whole actor (it was cut off at about 20 characters, such as `user:alex@example.c`); long
  values are truncated with the full text on hover.

## [0.1.3] - 2026-10-26

### Added
- Personal access tokens can name source networks. With the new `PULSE_ADMIN_PUBLIC_TOKENS=true` (off by default; needs
  `PULSE_ADMIN_PUBLIC`), such a token also works on the public dashboard host, but only from those networks, so
  automation like Terraform in CI can reach the admin API without an SSH tunnel. Set networks on the Account page or
  with `pulsed admin token --cidr`; each must be at least /16 (IPv4) or /48 (IPv6). Tokens without networks stay
  loopback-only, and refused tokens on the public host count towards a ban.

### Security
- Opting in with `PULSE_ADMIN_PUBLIC_TOKENS` relaxes the earlier rule that personal access tokens work only on the
  loopback listener. A token with networks can be used by anyone who can send traffic from those networks; keep them
  narrow and prefer the operator role for automation.

## [0.1.2] - 2026-10-26

### Fixed
- The disk forecast no longer fires for a new or quiet stream. When the stream would take more than about 292 years to
  fill, the date overflowed to one in the past, so the alert reported "-106752.0 days" and the Overview showed a date
  in 1734. Forecasts beyond 100 years now have no date, like a stream with no traffic.
- The documented nftables edge rule (operator firewall guide and bans page) now matches only traffic addressed to the
  host (`fib daddr type local`). The old rule also dropped the containers' own outbound HTTPS, which broke ACME
  certificates, the Cloudflare ban-list sync and the Cloudflare range refresh.

## [0.1.1] - 2026-10-25

### Added
- The single sign-on groups claim can name a nested claim with a dotted path, such as `porch.groups` for Porch. A
  top-level claim with exactly that name still takes precedence, so names like `https://example.com/groups` keep
  working.

## [0.1.0] - 2026-10-25

First release. Pulse is a personal durable event bus on NATS JetStream: tools publish and subscribe with their own
least-privilege credentials, any tool can replay history from a timestamp, and one server with a dashboard manages
clients, webhooks, bans, alerts and backups. The image is `docker.io/aurimasniekis/pulsed:0.1.0` (also
`ghcr.io/aurimasniekis/pulsed:0.1.0`) for linux/amd64 and linux/arm64.

> **Not externally reviewed.** Nobody other than the author has reviewed the code, the key handling or the backup
> format.

### Known limitations

- Pre-1.0: interfaces may change between minor versions ([docs/VERSIONING.md](docs/VERSIONING.md)).
- The reference deployment (firewall, ban enforcement, IPv6 client addresses, host roles) was tested in containers,
  including a Debian 13 converge test, but not yet on a real VPS behind Cloudflare.
- The memory budget for the 2 vCPU / 2 GB target and the subject-cardinality guideline are provisional: the sizing
  spike (about 10 GB of events, 5,000 subjects) has not been run.
- Webhook verifiers are tested against documented vectors, not live GitHub or Stripe deliveries; single sign-on is
  tested against an in-process identity provider, not a live one such as Keycloak or Entra ID.
- A `subscribe` grant can pull from another client's consumer on the same stream if it knows the consumer's name.
- `EVENTS` cannot be shrunk from Pulse: a lower `PULSE_EVENTS_MAX_BYTES` is ignored with a warning.
- No visual regression tests for the dashboard; browser tests run in Chromium only.

### Added
- `pulsed version|healthcheck`; embedded dashboard shell (Mantine 8, TanStack Router); distroless image; CI and release
  workflows.
- `pulsed init` (sealed key store, operator mode `nats.conf`, bootstrap TLS, banagent token), `pulsed serve`
  (SQLite state, SYS/APP connections, APP account sync), client identities with per-client scoped signing keys,
  `pulsed keys export`, dev compose stack, reference prod compose.
- Envelope package and SDK conformance vectors, `EVENTS` and `blobs` ensured at start, Go SDK (`pkg/pulse`),
  `pulse context|pub|sub`, sizing spike tooling (`make spike`, operator-triggered).
- Admin API (system, streams, consumers, explorer, SSE tail) and public listener skeleton on Huma v2, Host
  allowlist and CSRF header on the admin listener, `pulsed openapi`, generated TypeScript client types.
- Dashboard Explorer, Live tail and Streams & consumers pages, NATS status in the header, Playwright smoke tests.
- Rollups (minute/hour/day counts by prefix and type, exactly once), subject index, disk forecast; Overview and
  Subjects pages; admin publish endpoint and "Publish event" in the Explorer.
- HTTP tokens and the public ingress API (publish, batch, request bridge, replay, SSE tail); client, token and
  audit admin APIs; Clients, HTTP tokens and Audit pages with show-once secrets and connection snippets.
- Inbound webhooks (GitHub, Stripe, HMAC, shared secret) and outbound webhooks (ordered, retried, signed,
  SSRF-guarded) with a delivery log; Webhooks page.
- Automatic bans (NATS, HTTP, webhooks) enforced over HTTP, in nftables (`pulsed banagent`) and optionally in a
  Cloudflare IP list; origin TLS with hot reload and Authenticated Origin Pulls; Cloudflare-aware client IP; `/ws`
  proxy; Security page. Prod now requires `PULSE_AOP_CA_FILE` for the public listener.
- Let's Encrypt for raw NATS (`PULSE_ACME_*`): DNS-01 via Cloudflare, served next to the internal leaf by SNI,
  verified after reload, renewed early; `GET /system/certificates`; System page with server, NATS, JetStream and
  certificate status; `make test-acme` (pebble).
- Prometheus `/metrics` (pulsed, NATS, JetStream, streams, Go runtime); alert engine with built-in and custom
  threshold rules, `_sys.alert.<rule>` events and history; Telegram and Discord notifiers (`PULSE_TELEGRAM_*`,
  `PULSE_DISCORD_*`); Alerts page; System page with runtime, server stats and connections; Grafana Alloy in the dev
  stack and a reference config.
- Nightly age-encrypted backups to S3 (`PULSE_BACKUP_*`): SQLite, `keys.enc` and every stream as NATSARC1
  snapshots stored deduplicated; verification, GFS retention, authenticated restores from the Backups page and
  `pulsed backup keygen|list|run|restore`; SeaweedFS in the dev stack.
- KV & Objects browser, Settings page (effective configuration, display time zone), audit time filters, and a
  Playwright check of every page.
- Python SDK (`sdk/python`) and TypeScript SDK (`@pulse/sdk`, node and browser over `/ws`) with conformance and
  Go ↔ Python ↔ TS interop tests.
- `pulse` CLI: `tail`, `req`, and `streams`, `clients ls|create|rotate|revoke`, `backup ls|run|restore` through the
  admin API tunnel. Operator guides in `docs/operator/` (deployment, keys, TLS, bans, backups, upgrades,
  troubleshooting).
- Apache-2.0 license, a README, `SECURITY.md` and `CONTRIBUTING.md`, and a documentation website built from
  `site/` (VitePress) and deployed to GitHub Pages, with screenshots from a throwaway stack (`make screenshots`).
- Dashboard users and single sign-on: local accounts with Argon2id passwords,
  mandatory TOTP for administrators and operators, recovery codes, invitations and password links; administrator,
  operator, auditor and viewer roles with a permission on every admin operation; server-side sessions with CSRF tokens
  and re-authentication for sensitive actions; OpenID Connect providers (PKCE, group → role mappings, just-in-time
  users, linking, test logins, SSO-only, step-up); personal access tokens for the CLI; `pulsed admin bootstrap|recover|token`;
  the dashboard optionally on the public listener on its own or the API hostname (`PULSE_ADMIN_PUBLIC`,
  `PULSE_ADMIN_PUBLIC_HOST`, `PULSE_ADMIN_URL`); `PULSE_SESSION_IDLE`, `PULSE_SESSION_MAX`, `PULSE_REAUTH_WINDOW`,
  `PULSE_MFA_REQUIRED_ROLES`; `pulse_dashboard_logins_total`; `make dev-admin`.
- Admin API endpoints for declarative tooling such as the
  [Terraform provider](https://github.com/aurimasniekis/terraform-provider-pulse): `DELETE /clients/{id}` and
  `DELETE /tokens/{id}` remove revoked (or, for tokens, expired) records so their names can be reused, keeping client
  revocations in force; `GET|PUT /streams/{name}/consumers/{consumer}` reads and creates or updates a durable pull
  consumer; `GET|PUT /kv/{bucket}/config` and `GET|PUT /objects/{bucket}/config` read and update a bucket's
  description, history, TTL and size limit. Consumers report `ack_wait_seconds`, `max_deliver`, `max_ack_pending`
  and the start position; KV buckets report `description` and `max_bytes`, object stores `max_bytes`.

### Security
- No anonymous dashboard access: every admin operation is authorized by role; failed dashboard sign-ins are
  throttled, audited and, on the public listener, count toward bans (`dashboard` source).
- Outbound webhook delivery errors never include the destination URL, which can carry a secret.

[Unreleased]: https://github.com/aurimasniekis/go-pulse/compare/v0.2.4...HEAD
[0.2.4]: https://github.com/aurimasniekis/go-pulse/compare/v0.2.3...v0.2.4
[0.2.3]: https://github.com/aurimasniekis/go-pulse/compare/v0.2.2...v0.2.3
[0.2.2]: https://github.com/aurimasniekis/go-pulse/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/aurimasniekis/go-pulse/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.9...v0.2.0
[0.1.9]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.8...v0.1.9
[0.1.8]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.7...v0.1.8
[0.1.7]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.6...v0.1.7
[0.1.6]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.5...v0.1.6
[0.1.5]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.4...v0.1.5
[0.1.4]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.3...v0.1.4
[0.1.3]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/aurimasniekis/go-pulse/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/aurimasniekis/go-pulse/releases/tag/v0.1.0
