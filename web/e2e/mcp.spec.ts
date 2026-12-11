import { expect, test, type APIRequestContext } from '@playwright/test'
import { csrf } from './admin'

const run = Date.now().toString(36)
const publicURL = process.env.PULSE_E2E_PUBLIC_URL ?? 'http://127.0.0.1:8443'
const tokenName = `mcp-${run}`

async function cleanup(request: APIRequestContext) {
  const tokens = await request.get('/api/admin/v1/tokens')
  if (tokens.ok()) {
    for (const t of ((await tokens.json()) as { id: string; name: string; status: string }[]).filter((x) => x.name === tokenName)) {
      if (t.status === 'active') await request.post(`/api/admin/v1/tokens/${t.id}/revoke`, { headers: csrf })
      await request.delete(`/api/admin/v1/tokens/${t.id}`, { headers: csrf })
    }
  }
}

async function toolNames(request: APIRequestContext, secret: string): Promise<string[]> {
  const r = await request.post(`${publicURL}/api/v1/mcp`, {
    headers: { Authorization: `Bearer ${secret}`, Accept: 'application/json, text/event-stream', 'Content-Type': 'application/json' },
    data: { jsonrpc: '2.0', id: 1, method: 'tools/list' },
  })
  expect(r.status()).toBe(200)
  return ((await r.json()) as { result: { tools: { name: string }[] } }).result.tools.map((t) => t.name).sort()
}

test.beforeEach(async ({ request }) => cleanup(request))
test.afterEach(async ({ request }) => cleanup(request))

test('MCP apps: limit an HTTP token to some tools, and the MCP endpoint lists only those', async ({ page, request }) => {
  const created = await request.post('/api/admin/v1/tokens', { headers: csrf, data: { name: tokenName, grants: [{ action: 'subscribe', subject: `evt.mcp${run}.>` }] } })
  expect(created.ok()).toBeTruthy()
  const { secret } = (await created.json()) as { secret: string }
  expect((await toolNames(request, secret)).length).toBeGreaterThan(5)

  await page.goto('/mcp')
  const row = page.getByTestId(`mcp-token-${tokenName}`)
  await expect(row).toContainText('All tools')
  await row.getByRole('button', { name: `Limit the tools of ${tokenName}` }).click()
  const dialog = page.getByRole('dialog', { name: `Tools for ${tokenName}` })
  await dialog.getByRole('switch', { name: /Every tool/ }).click()
  // Turning off "every tool" ticks them all; untick down to two.
  for (const name of ['system_info', 'get_event', 'read_events', 'publish_event', 'list_states', 'read_state', 'list_streams', 'stream_stats', 'list_alerts', 'alert_history']) {
    await dialog.getByRole('checkbox', { name, exact: true }).uncheck()
  }
  await expect(dialog.getByTestId('tools-prompts')).toContainText('summarize_events')
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(row.getByTestId(`mcp-token-tools-${tokenName}`)).toHaveText('2 of 12 tools')
  expect(await toolNames(request, secret)).toEqual(['search_events', 'whoami'])

  // Back to every tool.
  await row.getByRole('button', { name: `Limit the tools of ${tokenName}` }).click()
  await dialog.getByRole('switch', { name: /Every tool/ }).click()
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(row).toContainText('All tools')
  expect((await toolNames(request, secret)).length).toBe(12)
})
