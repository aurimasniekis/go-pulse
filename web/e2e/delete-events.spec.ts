import { expect, test } from '@playwright/test'
import { csrf } from './admin'

const run = Date.now().toString(36)
const domain = `evt.e2edel${run}`

// Deleting needs a recent sign-in with a second factor; the e2e session signs in with TOTP just before the run.
test('delete events: preview, typed confirmation, result, and the events are gone', async ({ page, request }) => {
  for (const [subject, n] of [[`${domain}.keep.item`, 2], [`${domain}.drop.item`, 3]] as const) {
    for (let i = 0; i < n; i++) {
      const r = await request.post('/api/admin/v1/events', { headers: csrf, data: { subject, type: 'e2e.del.v1', content_type: 'application/json', data: JSON.stringify({ i }) } })
      expect(r.status()).toBe(201)
    }
  }
  const filter = `${domain}.drop.>`
  await page.goto(`/explorer?subject=${filter}`)
  await page.getByRole('button', { name: 'Delete events…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Delete events' })
  await expect(dialog.getByTestId('delete-filter')).toHaveValue(filter)
  const del = dialog.getByRole('button', { name: /^Delete/ })
  await expect(del).toBeDisabled()
  await dialog.getByRole('button', { name: 'Preview' }).click()
  await expect(dialog.getByText('3 events would be deleted')).toBeVisible()
  await expect(dialog.getByTestId('delete-subjects')).toContainText(`${domain}.drop.item`)
  await expect(del).toBeDisabled()
  await dialog.getByLabel('confirmation').fill(filter)
  await del.click()
  await expect(dialog.getByTestId('delete-result')).toContainText('3 events deleted')

  const left = await request.get(`/api/admin/v1/events?subject=${domain}.>`)
  const subjects = ((await left.json()) as { events: { subject: string }[] }).events.map((e) => e.subject)
  expect(subjects).toHaveLength(2)
  expect(subjects.every((s) => s.endsWith('.keep.item'))).toBe(true)
})
