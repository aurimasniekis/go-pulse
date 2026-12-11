import { expect, test, type APIRequestContext } from '@playwright/test'
import { csrf } from './admin'

const run = Date.now().toString(36)
const publicURL = process.env.PULSE_E2E_PUBLIC_URL ?? 'http://127.0.0.1:8443'
const tokenName = `st-${run}`
const state = `st${run}.car`

// Whatever the test left behind (it failed half-way, or a retry starts again) is removed through the admin API: the
// state, then the token (revoked and deleted, so a retry can reuse the name).
async function cleanup(request: APIRequestContext) {
  const states = await request.get('/api/admin/v1/states?limit=100')
  if (states.ok()) {
    for (const s of ((await states.json()) as { states: { id: string; name: string }[] }).states.filter((x) => x.name === state)) {
      await request.delete(`/api/admin/v1/states/${s.id}?confirm=${encodeURIComponent(s.name)}`, { headers: csrf })
    }
  }
  const tokens = await request.get('/api/admin/v1/tokens')
  if (tokens.ok()) {
    for (const t of ((await tokens.json()) as { id: string; name: string; status: string }[]).filter((x) => x.name === tokenName)) {
      if (t.status === 'active') await request.post(`/api/admin/v1/tokens/${t.id}/revoke`, { headers: csrf })
      await request.delete(`/api/admin/v1/tokens/${t.id}`, { headers: csrf })
    }
  }
}

test.beforeEach(async ({ request }) => cleanup(request))
test.afterEach(async ({ request }) => cleanup(request))

test('states: grant a token, create a state, publish two events, see the value flip, read it over HTTP', async ({ page, request }) => {
  const subject = `evt.st${run}.car.ignition`

  // A never-expiring token with a narrow publish grant and a narrow state read grant.
  await page.goto('/tokens')
  await page.getByRole('button', { name: 'Create token' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create HTTP token' })
  await dialog.getByLabel('Name').fill(tokenName)
  await dialog.getByLabel('Grant 1 subject').fill(`${subject}.*`)
  await dialog.getByRole('button', { name: 'Add grant' }).click()
  await dialog.getByRole('textbox', { name: 'Grant 2 action' }).click()
  await page.getByRole('option', { name: 'state' }).click()
  const never = dialog.getByLabel('Never expires')
  await dialog.getByLabel('Grant 2 subject').fill('>')
  await expect(never).toBeDisabled()
  await expect(dialog.getByTestId('never-expires-reason')).toContainText("'>'")
  await dialog.getByLabel('Grant 2 subject').fill(`st${run}.*`)
  await expect(never).toBeEnabled()
  await never.check()
  await dialog.getByRole('button', { name: 'Create' }).click()
  const secret = (await page.getByTestId('secret-value').textContent())?.trim() ?? ''
  expect(secret).toMatch(/^pulse_[a-z0-9]{8}_/)
  await expect(page.getByTestId('snippets').getByRole('tab', { name: 'Read state' })).toBeVisible()
  await page.getByRole('button', { name: 'I saved it' }).click()
  await expect(page.getByTestId('tokens-table').getByRole('row', { name: new RegExp(tokenName) })).toContainText('Never')

  // Create the state, with a dry run before saving.
  await page.goto('/states')
  await page.getByRole('button', { name: 'New state' }).click()
  const form = page.getByRole('dialog', { name: 'Create state' })
  await form.getByRole('textbox', { name: 'Name' }).fill(state)
  await form.getByLabel('Subject filters').fill(`${subject}.>`)
  await page.keyboard.press('Enter')
  await form.getByLabel('Set when').fill("type == 'car.ignition.on.v1'")
  await form.getByLabel('Clear when').fill("type == 'car.ignition.off.v1'")
  await form.getByLabel('Value', { exact: true }).fill('{driving: true}')
  await form.getByLabel('Initial value (JSON)').fill('{"driving":false}')
  await expect(form.getByTestId('state-warnings')).toContainText('EVENTS')
  await form.getByRole('button', { name: 'Test', exact: true }).click()
  await expect(form.getByTestId('state-test-empty')).toBeVisible()
  await form.getByRole('button', { name: 'Create' }).click()
  await expect(page.getByRole('button', { name: `Open ${state}`, exact: true })).toBeVisible()

  const publish = (type: string, suffix: string) =>
    request.post(`${publicURL}/api/v1/publish/${subject}.${suffix}`, {
      headers: { Authorization: `Bearer ${secret}`, 'Ce-Type': type, 'Content-Type': 'application/json' },
      data: { ok: true },
    })
  const read = () => request.get(`${publicURL}/api/v1/states/${state}/value`, { headers: { Authorization: `Bearer ${secret}` } })

  await page.getByRole('button', { name: `Open ${state}`, exact: true }).click()
  const drawer = page.getByRole('dialog', { name: `State · ${state}` })
  await expect(drawer.getByTestId('state-curl')).toContainText(`/api/v1/states/${state}`)

  expect((await publish('car.ignition.on.v1', 'on')).status()).toBe(201)
  await expect(drawer.getByTestId('state-value')).toContainText('"driving": true', { timeout: 20_000 })
  await expect(drawer.getByTestId('state-source')).toContainText(subject)
  await expect.poll(async () => (await read()).status(), { timeout: 15_000 }).toBe(200)
  expect(await (await read()).json()).toEqual({ driving: true })

  expect((await publish('car.ignition.off.v1', 'off')).status()).toBe(201)
  await expect(drawer.getByTestId('state-value')).toContainText('"driving": false', { timeout: 20_000 })
  await expect.poll(async () => (await read()).json(), { timeout: 15_000 }).toEqual({ driving: false })

  // Protected: not readable without a token (indistinguishable from a missing state).
  expect((await request.get(`${publicURL}/api/v1/states/${state}/value`)).status()).toBe(404)

  // Reset and delete.
  await drawer.getByRole('button', { name: 'Reset', exact: true }).click()
  const reset = page.getByRole('dialog', { name: `Reset ${state}` })
  await reset.getByLabel('confirmation').fill(state)
  await reset.getByRole('button', { name: 'Reset' }).click()
  await expect(page.getByRole('alert').filter({ hasText: 'State reset' })).toBeVisible()
  await drawer.getByRole('button', { name: 'Delete', exact: true }).click()
  const del = page.getByRole('dialog', { name: `Delete ${state}` })
  await del.getByLabel('confirmation').fill(state)
  await del.getByRole('button', { name: 'Delete' }).click()
  await expect(page.getByRole('button', { name: `Open ${state}`, exact: true })).toHaveCount(0)

  await page.goto('/tokens')
  await page.getByRole('button', { name: `Revoke ${tokenName}` }).click()
  const confirm = page.getByRole('dialog', { name: `Revoke ${tokenName}` })
  await confirm.getByLabel('confirmation').fill(tokenName)
  await confirm.getByRole('button', { name: 'Revoke' }).click()
})
