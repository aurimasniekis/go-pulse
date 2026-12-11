import { expect, test } from 'vitest'
import { allowedActions, consentProblem, grantSummary, grantsToApprove, initialGrants, mcpSnippets, normalizeToolAccess, promptsFor, toolAccessChanged, toolAccessOf, toolAccessProblem, toolsLabel, type MCPScope } from './mcp'

const events: MCPScope = { scope: 'events:read', action: 'subscribe', description: 'Read stored events' }
const states: MCPScope = { scope: 'states:read', action: 'state', description: 'Read states' }

test('the consent form starts with one empty row per requested scope and grants nothing by itself', () => {
  expect(initialGrants([events, states])).toEqual([
    { action: 'subscribe', subject: '' },
    { action: 'state', subject: '' },
  ])
  expect(allowedActions([states, states])).toEqual(['state'])
  expect(consentProblem(initialGrants([events]), [events])).toMatch(/at least one/)
})

test('grants outside the requested scopes are refused before the server sees them', () => {
  expect(consentProblem([{ action: 'subscribe', subject: 'evt.home.>' }], [states])).toMatch(/did not ask for subscribe/)
  expect(consentProblem([{ action: 'state', subject: 'car.*' }, { action: 'state', subject: '' }], [states])).toBeNull()
})

test('only filled rows are sent, trimmed, without extra fields', () => {
  expect(grantsToApprove([{ action: 'state', subject: ' car.* ' }, { action: 'subscribe', subject: '' }])).toEqual([{ action: 'state', subject: 'car.*' }])
  expect(grantSummary([{ action: 'state', subject: 'car.*' }, { action: 'subscribe', subject: 'evt.home.>' }])).toBe('states car.*, read events evt.home.>')
})

test('snippets use the server URL and a token placeholder, never a real token', () => {
  const s = mcpSnippets('https://events.example.com/api/v1/mcp')
  expect(Object.keys(s)).toEqual(['Claude Code', 'JSON config', 'curl'])
  for (const v of Object.values(s)) {
    expect(v).toContain('https://events.example.com/api/v1/mcp')
    expect(v).toContain('pulse_<prefix>_<secret>')
  }
  expect(JSON.parse(s['JSON config']).mcpServers.pulse.type).toBe('http')
})

test('publish grants read as publish', () => {
  expect(grantSummary([{ action: 'publish', subject: 'evt.home.>' }])).toBe('publish evt.home.>')
})

test('a tool allowlist: absent is every tool, a list is sorted and deduplicated, an empty list cannot be saved', () => {
  expect(toolAccessOf(undefined)).toEqual({ all: true })
  expect(toolAccessOf(['whoami'])).toEqual({ all: false, tools: ['whoami'] })
  expect(normalizeToolAccess({ all: false, tools: ['whoami', 'read_state', 'whoami'] })).toEqual({ all: false, tools: ['read_state', 'whoami'] })
  expect(normalizeToolAccess({ all: true, tools: ['whoami'] })).toEqual({ all: true })
  expect(toolAccessChanged(undefined, { all: true })).toBe(false)
  expect(toolAccessChanged(['whoami', 'read_state'], { all: false, tools: ['read_state', 'whoami'] })).toBe(false)
  expect(toolAccessChanged(undefined, { all: false, tools: ['whoami'] })).toBe(true)
  expect(toolAccessChanged(['whoami'], { all: true })).toBe(true)
  expect(toolAccessProblem({ all: false, tools: [] })).toMatch(/at least one tool/)
  expect(toolAccessProblem({ all: true })).toBeNull()
  expect(toolsLabel(undefined, 12)).toBe('All tools')
  expect(toolsLabel(['a', 'b'], 12)).toBe('2 of 12 tools')
})

test('an app sees a prompt only with every tool it uses', () => {
  const prompts = [
    { name: 'summarize_events', title: 'S', tools: ['search_events'] },
    { name: 'explain_alert', title: 'E', tools: ['list_alerts', 'alert_history'] },
  ]
  expect(promptsFor(prompts, { all: true })).toHaveLength(2)
  expect(promptsFor(prompts, { all: false, tools: ['search_events', 'list_alerts'] }).map((p) => p.name)).toEqual(['summarize_events'])
})
