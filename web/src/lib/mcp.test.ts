import { expect, test } from 'vitest'
import { allowedActions, consentProblem, grantSummary, grantsToApprove, initialGrants, mcpSnippets, mcpTools, type MCPScope } from './mcp'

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

test('every tool is listed once with the grant it needs', () => {
  const names = mcpTools.map((t) => t.name)
  expect(new Set(names).size).toBe(names.length)
  expect(names).toEqual(expect.arrayContaining(['search_events', 'get_event', 'publish_event', 'list_streams', 'stream_stats', 'system_info', 'list_alerts']))
  expect(mcpTools.every((t) => t.does !== '' && t.needs !== '')).toBe(true)
  expect(grantSummary([{ action: 'publish', subject: 'evt.home.>' }])).toBe('publish evt.home.>')
})
