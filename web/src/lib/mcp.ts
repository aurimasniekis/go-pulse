import type { Grant, Schemas } from '@/api/client'

export type MCPScope = Schemas['Scope']
export type MCPRequest = Schemas['MCPRequest']
export type MCPApps = Schemas['MCPApps']
export type MCPApp = Schemas['App']
export type MCPConnection = Schemas['Connection']

/** The grant actions an app may receive for the scopes it asked for. */
export function allowedActions(scopes: MCPScope[]): Grant['action'][] {
  return [...new Set(scopes.map((s) => s.action as Grant['action']))]
}

/** One empty grant row per requested scope: the operator fills in the subjects or state names (nothing is pre-granted). */
export function initialGrants(scopes: MCPScope[]): Grant[] {
  return allowedActions(scopes).map((action) => ({ action, subject: '' }))
}

/** Why the grants cannot be approved yet, or null. The server checks the same and more. */
export function consentProblem(grants: Grant[], scopes: MCPScope[]): string | null {
  const filled = grants.filter((g) => (g.subject ?? '').trim() !== '')
  if (filled.length === 0) return 'Add at least one subject or state name, or deny the request.'
  const allowed = allowedActions(scopes)
  const extra = filled.find((g) => !allowed.includes(g.action))
  if (extra) return `The app did not ask for ${extra.action} access.`
  if (filled.length > 32) return 'An app has at most 32 grants.'
  return null
}

/** The grants to send: rows with a subject, trimmed. */
export function grantsToApprove(grants: Grant[]): Grant[] {
  return grants.filter((g) => (g.subject ?? '').trim() !== '').map((g) => ({ action: g.action, subject: (g.subject ?? '').trim() }))
}

/** Words for a grant action on the consent page. */
export function grantVerb(action: Grant['action']): string {
  return action === 'state' ? 'Read states' : action === 'subscribe' ? 'Read events' : action === 'publish' ? 'Publish events' : action
}

/** Short grant list for tables: "events evt.home.>, states car.*". */
export function grantSummary(grants: Grant[] | null | undefined): string {
  return (grants ?? []).map((g) => `${g.action === 'state' ? 'states' : g.action === 'subscribe' ? 'read events' : g.action === 'publish' ? 'publish' : g.action} ${g.subject ?? ''}`.trim()).join(', ')
}

/** Connection snippets for MCP clients that take a bearer token (an HTTP token with state or subscribe grants). */
export function mcpSnippets(url: string): Record<string, string> {
  const u = url || 'https://events.example.com/api/v1/mcp'
  return {
    'Claude Code': `claude mcp add --transport http pulse ${u} \\\n  --header "Authorization: Bearer pulse_<prefix>_<secret>"`,
    'JSON config': JSON.stringify({ mcpServers: { pulse: { type: 'http', url: u, headers: { Authorization: 'Bearer pulse_<prefix>_<secret>' } } } }, null, 2),
    curl: `curl -s ${u} \\\n  -H "Authorization: Bearer pulse_<prefix>_<secret>" \\\n  -H "Accept: application/json, text/event-stream" \\\n  -H "Content-Type: application/json" \\\n  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'`,
  }
}

/** The tools the MCP endpoint offers and the grant each needs (ADR-0050); the server enforces them, this is a reference. */
export interface MCPTool {
  name: string
  does: string
  needs: string
}

export const mcpTools: MCPTool[] = [
  { name: 'whoami', does: 'The connection and its grants', needs: 'nothing' },
  { name: 'system_info', does: 'Version, readiness and uptime', needs: 'nothing' },
  { name: 'search_events', does: 'Events in a time range, with filters', needs: 'subscribe grant covering the subject' },
  { name: 'get_event', does: 'One event with its payload', needs: 'subscribe grant covering its subject' },
  { name: 'read_events', does: 'Replay events from a time or sequence', needs: 'subscribe grant covering the subject' },
  { name: 'publish_event', does: 'Publish one event', needs: 'publish grant covering the subject' },
  { name: 'list_states', does: 'States and their values', needs: 'state grants (or public states)' },
  { name: 'read_state', does: 'One state, optionally with its signed change', needs: 'state grant; subscribe grant for the signed change' },
  { name: 'list_streams', does: 'Streams you may read, with totals', needs: 'any subscribe grant' },
  { name: 'stream_stats', does: 'Overview of a stream and disk outlook', needs: 'subscribe grant on the stream' },
  { name: 'list_alerts', does: 'Alert rules and what fires', needs: 'subscribe grant on _sys.alert.>' },
  { name: 'alert_history', does: 'Firing and resolved transitions', needs: 'subscribe grant on _sys.alert.>' },
]
