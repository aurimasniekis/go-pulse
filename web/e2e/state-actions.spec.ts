import { expect, test, type APIRequestContext } from '@playwright/test'
import { csrf } from './admin'

// State actions and the state history (the state drawer's Actions and History tabs).
const run = Date.now().toString(36)
const state = `sa${run}.door`
const subject = `evt.sa${run}.door`

async function api<T>(request: APIRequestContext, method: string, path: string, data?: unknown): Promise<T> {
  const res = await request.fetch(`/api/admin/v1${path}`, { method, headers: csrf, ...(data === undefined ? {} : { data }) })
  if (!res.ok()) throw new Error(`${method} ${path}: ${res.status()} ${await res.text()}`)
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}

async function cleanup(request: APIRequestContext) {
  const res = await request.get('/api/admin/v1/states?limit=500')
  if (!res.ok()) return
  for (const s of ((await res.json()) as { states: { id: string; name: string }[] }).states.filter((x) => x.name.startsWith(`sa${run}.`))) {
    await request.delete(`/api/admin/v1/states/${s.id}?confirm=${encodeURIComponent(s.name)}`, { headers: csrf })
  }
}

test.afterEach(async ({ request }) => cleanup(request))

test('states: add a held-for alert action, see changes in the history', async ({ page, request }) => {
  const st = await api<{ id: string }>(request, 'POST', '/states', {
    name: state, filters: [`${subject}.>`], set: "type == 'door.opened.v1'", clear: "type == 'door.closed.v1'", value: "'open'", backfill: 'none',
  })
  const quiet = await api<{ id: string }>(request, 'POST', '/states', {
    name: `sa${run}.quiet`, filters: [`${subject}.>`], set: "type == 'door.opened.v1'", backfill: 'none', change_events: false,
  })
  await expect.poll(async () => (await api<{ backfilling: boolean }>(request, 'GET', `/states/${st.id}`)).backfilling).toBe(false)

  await page.goto('/states')
  await page.getByRole('button', { name: `Open ${state}`, exact: true }).click()
  await page.getByRole('tab', { name: 'Actions' }).click()
  await expect(page.getByTestId('state-actions-empty')).toBeVisible()
  await page.getByRole('button', { name: 'Add action' }).click()
  const form = page.getByRole('dialog', { name: 'Add action' })
  await form.getByLabel('Name').fill('door-open-long')
  await form.getByRole('textbox', { name: 'When' }).click()
  await page.getByRole('option', { name: 'Held for' }).click()
  await form.getByLabel('Held for (minutes)').fill('10')
  await form.getByLabel('Only if (optional)').fill("state.value == 'open'")
  await form.getByRole('button', { name: 'Add' }).click()
  const row = page.getByTestId('state-actions-table').getByRole('row', { name: /door-open-long/ })
  await expect(row).toContainText('Held for 10m')
  await expect(row).toContainText('Alert (warning)')

  // An invalid condition is refused with the compiler's message.
  await page.getByRole('button', { name: 'Add action' }).click()
  await form.getByLabel('Name').fill('broken')
  await form.getByLabel('Only if (optional)').fill('payload.x == 1')
  await form.getByRole('button', { name: 'Add' }).click()
  await expect(page.getByText(/condition/i).first()).toBeVisible()
  await page.addStyleTag({ content: '.mantine-Notifications-root { display: none !important; }' }) // the error toast covers Cancel
  await form.getByRole('button', { name: 'Cancel' }).click()
  await expect(form).toBeHidden()

  // Publish open, closed, open: the history shows the changes, newest first.
  for (const t of ['door.opened.v1', 'door.closed.v1', 'door.opened.v1']) {
    await api(request, 'POST', '/events', { subject: `${subject}.front`, type: t, data: '{}' })
    await page.waitForTimeout(1300) // change events are combined to one per second
  }
  await page.getByRole('tab', { name: 'History' }).click()
  await expect.poll(async () => page.getByTestId('history-entry').count(), { timeout: 15_000 }).toBeGreaterThanOrEqual(3)
  await expect(page.getByTestId('history-value').first()).toContainText('"open"')
  await expect(page.getByTestId('history-value').nth(1)).toContainText('cleared')

  // A state without change events says so.
  await page.keyboard.press('Escape')
  await page.getByRole('button', { name: `Open sa${run}.quiet`, exact: true }).click()
  await page.getByRole('tab', { name: 'History' }).click()
  await expect(page.getByTestId('state-history-off')).toBeVisible()
  await expect(page.getByTestId('state-history-empty')).toBeVisible()
  void quiet
})
