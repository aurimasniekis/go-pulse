# AI apps (MCP)

Pulse can serve the [Model Context Protocol](https://modelcontextprotocol.io) so that AI apps such as Claude and ChatGPT
can read your events and states. An app only ever sees what its grants allow, through the same checks as the HTTP API,
and every tool call is written to the audit log.

Twelve tools, in three groups. Every one runs the checks of the HTTP API against the grants of the token or the approved
app, and a tool that is refused says so in plain text the model can read.

**Events**

| Tool | What it does | Needs |
|---|---|---|
| `search_events` | Events on a subject within a time range (`since`, `until`), newest first or oldest first, filtered by `type`, text or a JSON field; pages of 1–50 (default 20) with `next` | a `subscribe` grant covering the subject |
| `get_event` | One event by sequence number, with up to 64 KiB of payload | a `subscribe` grant covering its subject |
| `read_events` | Replay from a time or sequence, oldest first | a `subscribe` grant covering the subject |
| `publish_event` | Publish one event (payload up to 64 KiB; `id` makes a retry harmless) | a `publish` grant covering the subject |

**States**

| Tool | What it does | Needs |
|---|---|---|
| `list_states` | States the app may read, with current values (at most 200) | `state` grants |
| `read_state` | One state's value; with `verify` also its latest change event and whether pulsed's signature checks out | a `state` grant matching the name (and a `subscribe` grant on `evt.pulse.state.changed.<name>` for `verify`) |

**The server**

| Tool | What it does | Needs |
|---|---|---|
| `whoami` | Which identity the app uses, and its grants | — |
| `system_info` | Version, readiness and uptime (no addresses or settings) | — |
| `list_streams` | The streams the grants name, with totals | any `subscribe` grant |
| `stream_stats` | Overview of a stream: totals, events in the last hour and day, disk outlook | a `subscribe` grant on the stream |
| `list_alerts` | Alert rules and what is firing | a `subscribe` grant on `_sys.alert.>` |
| `alert_history` | Firing and resolved transitions, newest first | a `subscribe` grant on `_sys.alert.>` |

Three read-only resources hold what `whoami` and `list_states` return (`pulse://whoami`, `pulse://states`) and a short guide
(`pulse://guide`).

**Prompts.** Apps that support MCP prompts offer three ready-made requests. A prompt only writes the request for the model;
the tool calls that follow have their usual checks.

| Prompt | Arguments | Uses |
|---|---|---|
| `summarize_events` | `subject`, optional `since` and `until` (RFC 3339; default the last 24 hours) | `search_events` |
| `state_changes_today` | `name`, optional `since` (default midnight UTC) | `read_state`, `search_events` |
| `explain_alert` | optional `rule` (id or name; default what is firing now) | `list_alerts`, `alert_history` |

Answers are sized for a model's context. A search page holds at most 50 events and each payload is cut at 1 KiB
(`data_truncated` says so; `get_event` returns more). An event the grants do not cover reads as "event not found", the same
as one that does not exist. State change events (`evt.pulse.state.changed.…`) carry `verified`: do not rely on one where it
is `false`.

## Examples

Ask in plain language and the app picks the tools. For instance, with a token granting `subscribe` on `evt.home.>`:

- "What happened at the front door yesterday evening?" → `search_events` with `subject: "evt.home.door.>"`, `since`
  and `until` for the evening, then `get_event` for one event it wants in full.
- "Was the garage door opened more than twice today?" → `search_events` with a `type` filter and `since` at midnight, counting
  the events and following `next` if there are more pages.
- "Is the stream filling up?" → `stream_stats`: totals, the last hour and day, and when the disk would be full at this rate.

The same calls as raw requests (the endpoint takes JSON-RPC over POST):

```sh
curl -s https://events.example.com/api/v1/mcp \
  -H "Authorization: Bearer pulse_<prefix>_<secret>" \
  -H "Accept: application/json, text/event-stream" -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_events","arguments":{
        "subject":"evt.home.door.>","since":"2026-12-10T18:00:00Z","until":"2026-12-10T23:00:00Z","limit":10}}}'
```

```json
{ "name": "publish_event",
  "arguments": { "subject": "evt.home.note.created", "type": "home.note.v1", "id": "note-2026-12-10-1", "data": "{\"text\":\"Back at 9\"}" } }
```

## Turn it on

MCP is off by default. On the server:

```sh
PULSE_MCP=true                # serve https://events.example.com/api/v1/mcp
PULSE_MCP_OAUTH=true          # let remote apps (Claude, ChatGPT) connect with OAuth
```

OAuth needs the public URL over https (`PULSE_PUBLIC_URL`, by default from `PULSE_PUBLIC_HOST`) and a dashboard URL
(`PULSE_ADMIN_URL`) that you can open in your browser: apps send you there to approve them. If a firewall or CDN rule
limits paths on the public host, allow `/api/v1/mcp`, `/oauth/` and `/.well-known/oauth-`.

The **MCP apps** page in the dashboard (under Access) shows the MCP URL, whether OAuth is on, the tools and prompts, your
HTTP tokens and the connected apps.

## Limit an app to some tools

Grants decide what an app may read or publish. On top of that you can limit an app, or an HTTP token, to some of the
tools: on the MCP apps page, use **Limit tools** on its row, turn off **Every tool** and tick the tools it may use. For
an OAuth app you can also do it on the consent page when you approve it. A limit only narrows what the grants allow:

- the app sees only those tools when it asks which tools exist, and only the prompts whose tools it may use;
- a call to any other tool is refused with a message the model can read, and written to the audit log as denied;
- it applies from the app's next call, to every connection of an OAuth app, and stays when the app reconnects;
- for an HTTP token it only affects MCP, not what the token may do on the HTTP API.

By default every app and token may use every tool. `whoami` tells the app which tools it is limited to.

<Shot name="mcp-apps" themed alt="The MCP apps page with connection snippets, the server settings and the tools" caption="The MCP apps page" />

## Apps that accept a header: use an HTTP token

Create an [HTTP token](/clients/http#tokens) with only what the app should read, for example `state` on `home.*` and
`subscribe` on `evt.home.>`. Then add Pulse to the app as a streamable HTTP server with the token as a bearer token.

Claude Code:

```sh
claude mcp add --transport http pulse https://events.example.com/api/v1/mcp \
  --header "Authorization: Bearer pulse_<prefix>_<secret>"
```

Most other clients take a JSON configuration like this:

```json
{
  "mcpServers": {
    "pulse": {
      "type": "http",
      "url": "https://events.example.com/api/v1/mcp",
      "headers": { "Authorization": "Bearer pulse_<prefix>_<secret>" }
    }
  }
}
```

Revoking the token on the HTTP tokens page cuts the app off at once. Personal access tokens (dashboard credentials) are
not accepted.

## Remote apps: connect with OAuth

Apps that run in the cloud, such as Claude on the web and in the desktop app, or ChatGPT, cannot take a header. They use
OAuth instead, with `PULSE_MCP_OAUTH=true`:

- **Claude**: add a custom connector and enter `https://events.example.com/api/v1/mcp` as its URL.
- **ChatGPT**: with developer mode on, create a connector (app) with the same URL and OAuth authentication.

The app registers itself with Pulse and opens Pulse's consent page in your browser:

1. Sign in to the dashboard if you are not signed in (password or single sign-on).
2. Check that you started this from the app. The name is whatever the app registered, so the page marks it as
   unverified and shows where it will send you back to.
3. Type what the app may read: subject patterns for events and state names or patterns for states. Nothing is
   pre-filled, and the app cannot get more than the scopes it asked for. An app that also asks to publish (the
   `events:publish` scope) gets a row for the subjects it may publish on: give it narrow ones, since whatever listens
   there (states, outbound hooks) will act on what it publishes. For alerts, grant reading `_sys.alert.>`.
4. Approve (this needs the `clients.write` permission and may ask you to confirm your password or sign in again), or
   deny.

<Shot name="connect" themed alt="The consent page for an app that asks to read events and states and to publish, with the grants filled in" caption="The consent page: you type what the app may read and publish" />

The app then gets a one-hour access token, refreshed automatically for up to 90 days. After that, approve it again.

To cut an app off, use **Disconnect** or **Delete app** on the MCP apps page. Its tokens stop working on the next
request. A deleted app that keeps calling is refused as revoked: its old tokens are remembered until they would have
expired, so it does not get its address banned as if it were guessing tokens. A connection also stops working if the person who approved it is disabled or loses `clients.write`.
`PULSE_MCP_OAUTH_REGISTRATION=false` stops new apps from registering; apps that are already connected keep working and
can ask to be approved again (to cut one off, disconnect or delete it).

## What gets recorded

Each tool call, resource read and prompt writes an `mcp.call` entry to the audit log with the identity (`token:<name>` or `app:<connection>`),
the tool, what it asked for and whether it was allowed. Registrations, approvals, denials, connections, revocations and tool limits
are recorded as `oauth.*` entries (a token's tool limit as `token.mcp_tools`). The audit page's action filter `mcp.` shows only tool calls. The metric
`pulse_mcp_tool_calls_total` counts calls by tool and outcome.

## Limits

- 2 tool calls a second per identity (bursts of 60).
- Registration 10 an hour per address and 100 an hour in total; at most 100 apps that never connected are kept.
- Authorization requests expire after 10 minutes and codes after 1 minute; an app can have 20 open at a time.
- After a refresh the previous access token works for another minute, so a call in flight does not fail. A refresh names
  its `client_id` and, if it sends `scope`, the connection's own scope: the scope of a connection does not change.
- Limits on registration, authorization and token requests count an IPv6 caller by its /64.
- A known token that has expired or been replaced answers 401 `invalid_token`; only values that are no token at all count
  toward a ban.
- Redirect addresses must be https, or http on this computer (`127.0.0.1`, `localhost`, `[::1]`).
