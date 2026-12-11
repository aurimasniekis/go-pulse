# AI apps (MCP)

Pulse can serve the [Model Context Protocol](https://modelcontextprotocol.io) so that AI apps such as Claude and ChatGPT
can read your events and states. An app only ever sees what its grants allow, through the same checks as the HTTP API,
and every tool call is written to the audit log.

This release has four read-only tools:

| Tool | What it does | Needs |
|---|---|---|
| `whoami` | Which identity the app uses, and its grants | — |
| `list_states` | States the app may read, with current values (at most 200) | `state` grants |
| `read_state` | One state's value | a `state` grant matching the name |
| `read_events` | Stored events on a subject, oldest first, 1–50 a call with paging | a `subscribe` grant covering the subject |

## Turn it on

MCP is off by default. On the server:

```sh
PULSE_MCP=true                # serve https://events.example.com/api/v1/mcp
PULSE_MCP_OAUTH=true          # let remote apps (Claude, ChatGPT) connect with OAuth
```

OAuth needs the public URL over https (`PULSE_PUBLIC_URL`, by default from `PULSE_PUBLIC_HOST`) and a dashboard URL
(`PULSE_ADMIN_URL`) that you can open in your browser: apps send you there to approve them. If a firewall or CDN rule
limits paths on the public host, allow `/api/v1/mcp`, `/oauth/` and `/.well-known/oauth-`.

The **MCP apps** page in the dashboard (under Access) shows the MCP URL, whether OAuth is on, and the connected apps.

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
   pre-filled, and the app cannot get more than the scopes it asked for.
4. Approve (this needs the `clients.write` permission and may ask you to confirm your password or sign in again), or
   deny.

The app then gets a one-hour access token, refreshed automatically for up to 90 days. After that, approve it again.

To cut an app off, use **Disconnect** or **Delete app** on the MCP apps page. Its tokens stop working on the next
request. A connection also stops working if the person who approved it is disabled or loses `clients.write`.
`PULSE_MCP_OAUTH_REGISTRATION=false` stops new registrations and pauses every OAuth connection.

## What gets recorded

Each tool call writes an `mcp.call` entry to the audit log with the identity (`token:<name>` or `app:<connection>`),
the tool, what it asked for and whether it was allowed. Registrations, approvals, denials, connections and revocations
are recorded as `oauth.*` entries. The audit page's action filter `mcp.` shows only tool calls. The metric
`pulse_mcp_tool_calls_total` counts calls by tool and outcome.

## Limits

- 2 tool calls a second per identity (bursts of 60).
- Registration 10 an hour per address and 100 an hour in total; at most 100 apps that never connected are kept.
- Authorization requests expire after 10 minutes and codes after 1 minute.
- Redirect addresses must be https, or http on this computer (`127.0.0.1`, `localhost`, `[::1]`).
