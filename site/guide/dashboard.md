# The dashboard

The dashboard is a React app embedded in `pulsed`. It is served with the admin API on `127.0.0.1:8080`, reached
through `ssh -L 8080:127.0.0.1:8080 <vps>`, and, when you enable it, behind Cloudflare (on its own hostname or the API
hostname). Every page needs a signed-in user; every change is recorded in the audit log under that user.

## Signing in

<Shot name="login" themed alt="Pulse sign-in page" caption="Sign in with a password and TOTP, or with single sign-on" />


Sign in with your email, password and a TOTP code, or with a single sign-on button when a provider is configured. The
first administrator comes from a one-time setup link (`pulsed admin bootstrap`); everyone else gets an invitation or a
password link from an administrator. Sessions end after 30 minutes of inactivity and 12 hours at most.

Your **role** decides what you see: pages and buttons you have no permission for are hidden. Viewers read the
dashboards and events; auditors also read the audit log and users; operators run the bus (clients, tokens, webhooks,
streams, bans, alerts, backups); administrators also manage users, single sign-on and restores.

Some actions (showing a new secret, deleting a stream, managing users, restoring) ask you to confirm it is you when you
last signed in more than 5 minutes ago: your password and code, or a fresh login at your identity provider. The action
then continues.

Administrators and operators enroll TOTP at their first password sign-in: scan the QR code, enter a code and save the
recovery codes.

<Shot name="totp-enroll" alt="TOTP enrollment at first sign-in: a QR code, the secret and a field for the first code" caption="TOTP enrollment at first sign-in" />

The user menu (top right) has your **Account** page: change your password, enroll or replace TOTP, new recovery codes,
your sessions, linked SSO identities, and personal access tokens for the CLI and for automation such as Terraform
(optionally limited to source networks). See [Users and single sign-on](/operators/users).

<Shot name="account" alt="Account page with profile, two-factor authentication, password, sessions, SSO identities and personal access tokens" caption="Account" />

The sidebar has three groups: **Events**, **Access** and **Operations**. Press <kbd>⌘K</kbd> / <kbd>Ctrl K</kbd> (or
<kbd>/</kbd>) to jump to any page. The theme follows your system, or switch it in the header; the header also shows
whether `pulsed` is connected to NATS.

<Shot name="command-palette" alt="The command palette over the Overview page, listing the pages to jump to" caption="Jump to any page with ⌘K" />

## Events

### Overview

The first page. A **health strip** across the top shows NATS, JetStream, the States engine, backups, certificates and
alerts, each with its tone and a link to its page. Two selections sit above the cards: a **stream** and a **range** (1 h,
24 h, 7 d, 30 d or 1 y). Both are kept in the URL, so a view can be bookmarked. The overview figures refresh every 15 seconds, most other cards every 5 to 30 seconds, and the throughput chart every 15 seconds for the 1 h range and every 60 seconds for longer ranges.

<Shot name="overview" themed alt="Overview with the health strip, KPI cards, throughput chart, and the streams and NATS server cards" caption="Overview" />

The KPI row has six cards: **Stored events** (the stream's total, with the age of its oldest event), **Events** for the range with the change against the period before it, the **rate** over the last hour with its peak, the **stream size** against its limit, the **retention horizon** (how much history fits in `max_bytes` at the current daily volume; meaningful after a day of traffic), and **Connections**, with subscriptions and slow consumers (the count links to the System page, which names them). The throughput chart follows the same stream and range; it can be split by total, by type or by domain (the first subject tokens), and count events or bytes.

The **Streams** card lists each stream with a fill bar against its limit. The **Server** card shows the pulsed version and commit (also in the page header), the NATS server and mode, client TLS, leaf nodes and routes, connections, memory and CPU, slow consumers and **JetStream API errors**. **Storage & retention** shows the average bytes per day, the stream's limit, how much history it holds and when it reaches the limit, the subject index (subjects indexed against its cap) and the JetStream store's disk use against its maximum. The **top** card ranks domains and types over the last 24 hours and subjects over 7 days; *Rank by* switches between Domains, Types and Subjects, and clicking an entry opens it in the Explorer.

**Needs attention** lists what wants a look: firing alerts, States evaluation errors, outbound webhooks whose last
delivery failed for good or that are paused with events waiting, and active bans. Each entry links to its page. Only the health items and the needs-attention entries depend on your role: items for pages you may not read are left out.

### Explorer

Browse stored events in any stream, newest or oldest first, by subject filters, type (or `(untyped)`), headers,
payload text or a JSON path and value, with the sequence and stored-time bounds described below. Times are stream
time (when NATS stored the event), not the event's own `ce-time`. Filters on type, headers and payload run in `pulsed`
within a scan budget (50,000 messages, 64 MB or 3 seconds per page); when the budget runs out, **Continue scan** picks
up where it stopped. The URL holds the filters, so a view can be bookmarked. **Publish event** sends one event as the
operator.

<Shot name="publish-event" alt="The Publish event dialog with a subject, type, payload and extra headers" caption="Publish event" />

<Shot name="explorer" themed alt="The Explorer with filters and a table of events" caption="Explorer" />

The sequence fields are **From seq** (oldest first: the first sequence to read, scanning up), **Start at seq** (newest first: the newest sequence to read, scanning down) and **Up to seq**, an inclusive ceiling that bounds the read in either direction. An oldest-first **From seq** can't be combined with a range start, and From seq can't be above Up to seq; the form flags either clash. The time field is **Stored time**: a preset (such as Last hour, or Custom) with a **Start** and an **End**, both optional.

A strip above the table shows how far the scan got: the last scanned sequence, its share of the stream, the matches loaded and the
seconds spent (timed by the browser). A page that scanned its budget without a match reads "No match yet", not "No events match":
**Continue scan** goes on, **Scan to end** loops until the end of the range. The range has a start and an end, either optional,
and works newest first and oldest first. **Export** (NDJSON or CSV) streams the whole range the filters select from
`pulsed`, not just the rows loaded in the table: within the Explorer's scan budgets and never more than 10,000 events, 64 MiB or
60 s. When it stops early the dashboard says why and which sequence to continue from, and the file itself ends with a marker line
(see [the admin API](/reference/admin-api)). CSV cells that could run as a spreadsheet formula are prefixed with a quote. Every
export is recorded in the audit log. **Views** keeps the current filters (stream, subjects, order, range, type, headers, payload)
under a name in your account, so they follow you across browsers; open, rename or delete them from the menu. A relative range such as
"last 24 hours" is recomputed when you open the view. Views kept in the browser by earlier versions can be imported once from the
same menu. Administrators also get **Replay to webhook**, which re-sends the events matching the current filters to an outbound
webhook (see [Webhooks](#webhooks)).

<Shot name="explorer-views" themed alt="The Explorer's Saved views menu listing three views with rename and delete buttons" caption="Views: saved filters, kept in pulsed" />

<Shot name="explorer-export" themed alt="The Explorer's Export menu with NDJSON and CSV" caption="Export the whole range" />

<Shot name="explorer-replay" themed alt="The Replay events to a webhook dialog with the webhook, filters, time range, event cap and rate" caption="Replay to webhook" />

Click a row (or focus the table and use the arrow keys and Enter) to dock the event beside the table: envelope, headers, payload
as JSON, text or hex, previous and next, **Copy** (a curl command with a `$PULSE_TOKEN` placeholder, the event as JSON, the
payload, the replay command or a link) and a filter button next to the subject, type and headers. `j` and `k` step, `Esc`
closes, `f` jumps to the subject filter. The pane's event is the `focus` parameter in the URL. The **Keys** button lists these shortcuts.

<Shot name="event-detail" alt="An event's detail pane with envelope fields, headers and payload" caption="Event detail" />

### Live tail

New events as they arrive, filtered by subject and, as in the Explorer, by type, headers and payload (the server applies
the filters, so events that do not match never count against the rate limit). Each session is limited to 200 events per second; excess events are sampled out and counted, and the Explorer
still has every stored event. At most 10 tail sessions run at once.

Edit the filters while the tail runs and it follows them. **Pause** holds new events instead of dropping them: a counter
shows how many are waiting and **Resume** shows them all; the list also stands still while the pointer is over it. Sampled-out
events appear as gap rows and in the sampling meter. The chip shows the connection (live, reconnecting, stopped, failed); after
a stop or a failure **Fill the gap** replays what was stored since the last event you saw, at the same 200 events per second (the excess shows as gap rows) and only as far back as the stream's retention keeps events. Open a row's details, then
**Explorer**, to see it in the Explorer at its sequence. Filters can be saved as views in the Explorer. The **Keys** button lists the shortcuts.

<Shot name="tail" alt="Live tail of incoming events" caption="Live tail" />

### States

Under Events. A state is a current value derived from events (for example "is the car moving?"). The page opens with an **engine strip**: the engine's health and lag behind the stream, the definitions in use against
their limits, the memory the windows hold, and the errors since start. Each state shows a status pill (**active**,
**cleared**, **backfilling** or **disabled**), its visibility and its error count; **New state** creates one.

<Shot name="states" themed alt="The States page with its engine strip and a table of states, each with a status pill" caption="States" />

A detail view has three tabs. **Overview** has
the current value, the source event, per-window aggregates with partial, overflow and backfilling badges and a copyable
`curl` for the read URL, with reset, backfill and delete. **History** is a timeline of the state's past values for a time
range, read from its change events (with **Load older** for earlier pages; unverified entries are marked, and a state with
change events off says there is nothing to show; needs `events.read`). **Actions** lists the webhooks and alerts the state
triggers (on set, clear, change or held for a while) with how often each fired, and adds, edits and deletes them.

<Shot name="state-history" themed alt="A state's History tab: a timeline of past values with times and causes" caption="A state's history" />

<Shot name="state-actions" themed alt="A state's Actions tab with a held-for alert and a webhook action and their counters" caption="A state's actions" />
 The editor covers filters, expressions, windows, TTL,
visibility, change events and backfill; it warns when a state is public or publishes its value into `EVENTS`, and its
**Test** panel dry-runs the unsaved definition against the newest matching events (at most 20). It needs
`states.read`; changing needs `states.write`, and creating a public state, editing one that is or stays public, or changing a state's visibility, asks you to confirm it is you. See
[States](/operators/states).

### Subjects

Every subject seen in `EVENTS` as a tree, with all-time counts, first and last seen, the last type, and JSON keys sampled
from payloads. The index holds up to 50,000 subjects.

<Shot name="subjects" alt="The subject tree with counts and sampled JSON keys" caption="Subjects" />

Administrators also see **Delete events…**: a trash button on each row and a button in a subject's panel (the Explorer has the
same button and starts from its subject filter). The dialog takes a subject filter and either all matching events, those
older than a time, or all but the newest N of each subject. **Preview** shows how many events would go and from which
subjects without changing anything; then you type the filter to confirm, and the dialog asks you to re-authenticate if your
sign-in is older than the reauthentication window (5 minutes by default): the second factor for password accounts, a fresh login at the identity provider for SSO. The result says how many events and subjects were removed; a deletion that stopped early
(504) or met a backup or another deletion (409) says so and can be repeated. Backups, States, webhook deliveries and
consumers are not undone: see [Deleting events](/operators/deleting-events). The action is hidden without the
`events.delete` permission.

### Streams

The streams in the APP account with size, message count, limits and consumers (pending, ack pending, redeliveries).
`EVENTS` and `blobs` are managed by `pulsed`; you can create, edit and delete your own streams for subjects outside
`evt.>`, and delete stale consumers. See [Streams, KV and objects](/operators/streams).

<Shot name="streams" alt="Streams with their size, message count and limits" caption="Streams" />

Click a stream for its configuration, state and consumers.

<Shot name="stream-detail" alt="The EVENTS stream's page with its configuration, state and consumers" caption="A stream and its consumers" />

### KV & Objects

Browse and edit key-value buckets (latest value and history per key) and object stores (upload, download, delete).
The managed `blobs` store is read-only here.

<Shot name="kv" alt="A KV bucket with keys and a value's history" caption="A KV bucket" />

<Shot name="objects" alt="An object store with uploaded files, their sizes and download links" caption="An object store" />

## Access

### Clients

Tool identities on NATS: grants, status, expiry, tags and live connections. Create a client, edit its grants without
new credentials, **rotate** (new `.creds`, old ones revoked), **revoke** permanently, or **Disconnect** its live
connections. New `.creds` are shown once with connection snippets.

<Shot name="clients" themed alt="Clients with grants, status, expiry and connection counts" caption="Clients" />

<Shot name="client-creds" alt="The once-only credentials dialog with Go, Python, TypeScript and CLI snippets" caption="New credentials, shown once" />

A client's page has its identity, grants and live connections, with **Rotate**, **Revoke** and **Disconnect**.

<Shot name="client-detail" alt="A client's page with its identity, grants and live connections" caption="A client and its connections" />

### HTTP tokens

Bearer tokens for tools that use the [HTTP API](/clients/http) instead of NATS. Each token has its own grants, an
expiry and optionally a list of source networks. Tokens are stored only as hashes and shown once. The create form's
**Never expires** option is enabled only when the grants qualify (narrow grants only, in any mix of publish grants (every subject must start with the literal tokens `evt.<domain>.<entity>`, have at least 4 tokens and contain no `>`; a `*` is allowed only from the 4th token on, as in `evt.phone.shortcut.*`) and `state` read grants (one state name, or a pattern without `>` whose first token is a literal other than `pulse`, as in `car.driving` or `car.*`); otherwise it is disabled
with the reason. Such tokens show **Never** in the Expires column until you revoke them.

<Shot name="tokens" alt="HTTP tokens with grants, networks and last use" caption="HTTP tokens" />

### MCP apps

How AI apps connect over the [Model Context Protocol](/clients/mcp): the MCP URL with snippets for apps that take a
bearer token, whether OAuth is on, the tools with the grant each needs, and the prompts with the tools they use. The
**HTTP tokens** card and the **Connected apps** table show which tools each token or app may use (**All tools** or, for
example, **3 of 12 tools**). **Limit tools** opens a dialog: turn off **Every tool** and tick the tools it may use; it
also lists the prompts the app will get. Connected apps can be disconnected or deleted. When an app connects with OAuth,
the consent page shows what it asks for, the grants you type, and the same tool choice, starting from the app's current
setting.

<Shot name="mcp-apps" themed alt="The MCP apps page with connection snippets, the server settings and the tools" caption="MCP apps" />

<Shot name="mcp-connected" themed alt="The connected apps table with each app's grants, who approved it, when it was last used and when it expires, and buttons to disconnect or delete it" caption="Connected apps" />

#### The consent page

When a remote app connects with OAuth, it sends you to `/connect` on the dashboard. Sign in if you are not signed in. The
page names the app as it registered itself (anyone can register under any name, so it is marked unverified), shows
where it will send you back to and what it asks for, and offers a row per kind of access it asked for. Nothing is
pre-filled: type the event subjects and state names it may use, optionally limit the tools it may call, and approve, or deny. Approving needs `clients.write` and
may ask you to confirm your password; the request expires after a few minutes if you do nothing.

<Shot name="connect" themed alt="The consent page for an app that asks to read events and states and to publish, with the grants filled in" caption="Approving an app: you type the grants" />

### Webhooks

**Inbound** hooks turn signed requests from GitHub, Stripe or any HMAC sender into events. **Outbound** hooks deliver
events matching a filter to a URL, signed and retried, with a delivery log, pause and resume, test deliveries and
manual retries. Administrators can also **replay** stored events to an outbound hook (the replay button on its row, or
**Replay to webhook** in the Explorer): choose the filters and time range, an event cap and a rate, and watch the job's
progress and cancel it from the same dialog. Replayed deliveries carry `Pulse-Replay` headers and a **replay** badge in the
delivery log. See [Webhooks in and out](/clients/webhooks#replaying-stored-events).

<Shot name="webhooks" alt="Inbound webhooks with their URLs, subjects and accepted and rejected counts" caption="Inbound webhooks" />

<Shot name="webhooks-outbound" alt="Outbound webhooks with filters, destinations, pending events and the last delivery" caption="Outbound webhooks" />

<Shot name="webhook-deliveries" alt="An outbound hook's delivery log with delivered and retried attempts" caption="An outbound hook's delivery log" />

### Security

Active bans with their source and expiry, recent authentication failures, repeat offenders, the allowlist (including
the built-in never-ban ranges) and the ban history. Ban or lift an address by hand. The edge status shows whether
Authenticated Origin Pulls and the Cloudflare ranges are in effect. See [Firewall and bans](/operators/bans).

<Shot name="security" themed alt="The Security page with active bans and recent failures" caption="Security" />

### Audit

Every admin change and security-relevant action, newest first: who (the actor), what, on which target, and the
result. Filter by action (exact or prefix such as `client.`), actor, target, result and time range.

<Shot name="audit" alt="The audit log with filters" caption="Audit" />

### Users

For administrators (auditors can look): every user with their roles, how they signed in last, whether TOTP is enrolled,
and their status. Create users, change roles, disable or delete them, issue a single-use password link, sign a user out
everywhere, clear sign-in throttling, and manage their SSO identities and personal access tokens. The **Invitations**
tab invites people by email with preset roles and lists pending invitations. See
[Users and single sign-on](/operators/users).

<Shot name="users" alt="Users with their roles, sign-in methods, status and last sign-in" caption="Users" />

<Shot name="user-detail" alt="A user's page with roles, sign-in methods, sessions, SSO identities and personal access tokens" caption="A user's page" />

## Operations

### System

The `pulsed` version and runtime, the NATS server (TLS, connection limit, cluster and leaf listeners, JetStream domain)
and JetStream usage, connections across accounts, and every certificate (internal CA, NATS leaf, Let's Encrypt, origin,
AOP CA) with its expiry and the ACME status. **Connect** shows the URLs tools use and the internal CA to copy.

<Shot name="system" themed alt="System page with server, NATS, JetStream and certificates" caption="System" />

### Alerts

Built-in and custom rules with their current state, the notifiers (Telegram, Discord) with sent, failed and suppressed
counts and a **Test** button, and the history of firing and resolved transitions. Custom rules count events or bytes for
the stream, a type or a subject prefix over a window, above or below a threshold (`below 1` is a dead-man switch). See
[Monitoring and alerts](/operators/monitoring).

<Shot name="alerts" alt="Alert rules, notifiers and history" caption="Alerts" />

### Backups

The backup catalog: when each backup ran, its size, what that run uploaded, and whether every referenced object was
verified in the bucket. **Back up now**, apply retention, and restore streams from any backup with your age identity.

<Shot name="backups" alt="The backup catalog with verified backups" caption="Backups" />

A restore starts with a dry run that lists every stream in the backup, its messages and sequence range, and whether it
exists now. Existing streams are skipped unless you choose **Replace** and type the backup ID.

<Shot name="backup-restore" alt="The restore dialog with the dry-run list of streams" caption="Restoring streams" />

### Settings

Three tabs. **Preferences** sets display options for this browser only: the color scheme (System, Light or Dark) and the time zone for timestamps.
**Server configuration** (`/settings?tab=server`) shows `pulsed`'s effective configuration, read-only; secrets appear
only as set or not set. `pulsed` is configured with `PULSE_*` environment variables: change them in the deployment and
restart. **Single sign-on** (administrators, `/settings?tab=sso`) adds OpenID Connect providers, maps provider groups to
roles, runs a test login, and turns password sign-in off once SSO works.

<Shot name="settings" alt="Preferences with the color scheme (System, Light or Dark) and the display time zone" caption="Settings: preferences" />

<Shot name="settings-server" alt="Server configuration: the effective PULSE_* settings, with secrets shown only as set or not set" caption="Settings: server configuration" />

<Shot name="sso" alt="Single sign-on settings with the configured identity provider, group mappings and the sign-in options" caption="Settings: single sign-on" />

Next: [Clients & SDKs](/clients/).
