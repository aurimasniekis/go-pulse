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

/** An allowlist as the dashboard edits it: every tool, or only the named ones (ADR-0055). The server checks the names. */
export type ToolAccess = Schemas['ToolAccess']
export type MCPToolInfo = Schemas['MCPToolInfo']
export type MCPPromptInfo = Schemas['MCPPromptInfo']
export type MCPToken = Schemas['MCPToken']

/** The editable form of a stored allowlist: absent means every tool. */
export function toolAccessOf(tools: string[] | null | undefined): ToolAccess {
  return tools ? { all: false, tools: [...tools] } : { all: true }
}

/** What to send: every tool, or the chosen names sorted and once each. */
export function normalizeToolAccess(a: ToolAccess): ToolAccess {
  return a.all ? { all: true } : { all: false, tools: [...new Set(a.tools ?? [])].sort() }
}

/** Whether an allowlist differs from the stored one it was opened with (absent means every tool). */
export function toolAccessChanged(stored: string[] | null | undefined, a: ToolAccess): boolean {
  return JSON.stringify(normalizeToolAccess(toolAccessOf(stored))) !== JSON.stringify(normalizeToolAccess(a))
}

/** Why the allowlist cannot be saved yet, or null. */
export function toolAccessProblem(a: ToolAccess): string | null {
  return !a.all && (a.tools ?? []).length === 0 ? 'Choose at least one tool, or allow every tool.' : null
}

/** Short label for tables: "All tools" or "3 of 12 tools". */
export function toolsLabel(tools: string[] | null | undefined, total: number): string {
  return tools ? `${tools.length} of ${total} tools` : 'All tools'
}

/** The prompts an app sees with this allowlist: those whose tools are all allowed. */
export function promptsFor(prompts: MCPPromptInfo[], a: ToolAccess): MCPPromptInfo[] {
  return a.all ? prompts : prompts.filter((p) => p.tools.every((t) => (a.tools ?? []).includes(t)))
}
