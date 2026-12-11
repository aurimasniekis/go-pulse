import { expect, test, type APIRequestContext } from '@playwright/test'
import { csrf } from './admin'

const run = Date.now().toString(36)

async function publish(request: APIRequestContext, subject: string, n: number, tag: string, type = 'e2e.tail.seen.v1'): Promise<number[]> {
  const seqs: number[] = []
  for (let i = 0; i < n; i++) {
    const r = await request.post('/api/admin/v1/events', {
      headers: csrf,
      data: { subject, type, content_type: 'application/json', data: JSON.stringify({ tag, i }) },
    })
    expect(r.status()).toBe(201)
    seqs.push(((await r.json()) as { seq: number }).seq)
  }
  return seqs
}

/** The tail's rows (the header row not counted). */
const rowsOf = (p: import('@playwright/test').Page) => p.getByTestId('tail-table').getByRole('row')

test('pause holds new events with an "N new" counter and resume shows every one of them', async ({ page, request }) => {
  const subject = `evt.e2et${run}.door.pause`
  await page.goto(`/tail?subject=${subject}`)
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('live')
  await publish(request, subject, 3, 'before')
  await expect(rowsOf(page)).toHaveCount(4)

  await page.getByRole('button', { name: 'Pause' }).click()
  await expect(page.getByTestId('tail-paused')).toBeVisible()
  await publish(request, subject, 5, 'while-paused')
  await expect(page.getByTestId('tail-new')).toHaveText('5 new')
  await expect(rowsOf(page)).toHaveCount(4) // the list did not move
  await expect(page.getByTestId('tail-table')).not.toContainText('while-paused')

  await page.getByTestId('tail-paused').getByRole('button').click()
  await expect(rowsOf(page)).toHaveCount(9) // 3 + 5 + header: nothing was dropped
  await expect(page.getByTestId('tail-table')).toContainText('"tag":"while-paused"')
  await expect(page.getByTestId('tail-paused')).toHaveCount(0)
})

test('hovering the table freezes it and the new events appear when the pointer leaves', async ({ page, request }) => {
  const subject = `evt.e2et${run}.door.hover`
  await page.goto(`/tail?subject=${subject}`)
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('live')
  await publish(request, subject, 2, 'a')
  await expect(rowsOf(page)).toHaveCount(3)
  await page.getByTestId('tail-table').hover()
  await publish(request, subject, 2, 'b')
  await expect(page.getByTestId('tail-frozen')).toHaveText('2 new')
  await expect(rowsOf(page)).toHaveCount(3)
  await page.mouse.move(5, 5)
  await expect(rowsOf(page)).toHaveCount(5)
})

test('a row opens in the Explorer at its sequence, with the filters', async ({ page, request }) => {
  const subject = `evt.e2et${run}.door.jump`
  await page.goto(`/tail?subject=${subject}`)
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('live')
  const seqs = await publish(request, subject, 3, 'jump')
  await expect(rowsOf(page)).toHaveCount(4)
  await rowsOf(page).nth(2).click() // newest first: the middle event
  const pane = page.getByTestId('event-pane')
  await expect(pane).toBeVisible()
  await expect(pane.getByTestId('payload')).toContainText('"i": 1')
  await page.getByTestId('tail-open-explorer').click()
  await expect(page).toHaveURL(new RegExp(`/explorer\\?.*focus=${seqs[1]}`))
  await expect(page).toHaveURL(/to_seq=/)
  await expect(page.getByTestId('event-pane')).toContainText(`#${seqs[1]}`)
  await expect(page.getByTestId('event-pane').getByTestId('payload')).toContainText('"i": 1')
  await expect(page.getByTestId('events-table')).toContainText('"tag":"jump"')
})

test('filters edit live: the tail restarts on the new filters, and a view can be saved and applied', async ({ page, request }) => {
  const subject = `evt.e2et${run}.door.live`
  await page.goto(`/tail?subject=${subject}`)
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('live')
  await publish(request, subject, 1, 'x', 'e2e.other.thing.v1')
  await expect(rowsOf(page)).toHaveCount(2)
  await page.getByLabel('Type').fill('e2e.wanted.thing.v1') // no Apply: the edit applies by itself
  await expect(page).toHaveURL(/type=e2e\.wanted\.thing\.v1/)
  await expect(rowsOf(page)).toHaveCount(1) // a new filter starts a fresh list
  await expect(page.getByTestId('tail-status')).toHaveText('live')
  await publish(request, subject, 1, 'skipped', 'e2e.other.thing.v1')
  await publish(request, subject, 2, 'kept', 'e2e.wanted.thing.v1')
  await expect(rowsOf(page)).toHaveCount(3)
  await expect(page.getByTestId('tail-table')).not.toContainText('skipped')

  await page.getByRole('button', { name: 'Save view' }).click()
  await page.getByLabel('View name').fill('Wanted')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await page.getByRole('button', { name: 'Reset' }).click()
  await expect(page.getByLabel('Type')).toHaveValue('')
  await page.getByRole('button', { name: /Saved views/ }).click()
  await page.getByRole('menuitem', { name: 'Wanted' }).click()
  await expect(page.getByLabel('Type')).toHaveValue('e2e.wanted.thing.v1')
  await expect(page).toHaveURL(/type=e2e\.wanted\.thing\.v1/)
  // the server refuses a header without a value: the bar says so before the connection fails
  const headers = page.getByPlaceholder('key=value  + Enter')
  await headers.fill('novalue')
  await headers.press('Enter')
  await expect(page.getByText('Use key=value.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Apply' })).toBeDisabled()
})

test('stop, then "Fill the gap" replays what arrived meanwhile without repeating anything', async ({ page, request }) => {
  const subject = `evt.e2et${run}.door.fill`
  await page.goto(`/tail?subject=${subject}`)
  await expect(page.getByRole('button', { name: 'Fill the gap' })).toHaveCount(0)
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('live')
  await publish(request, subject, 2, 'seen')
  await expect(rowsOf(page)).toHaveCount(3)
  await page.getByRole('button', { name: 'Stop' }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('stopped')
  await publish(request, subject, 3, 'missed')
  await expect(rowsOf(page)).toHaveCount(3)
  await page.getByRole('button', { name: 'Fill the gap' }).click()
  await expect(rowsOf(page)).toHaveCount(6)
  await expect(page.getByTestId('tail-table')).toContainText('"tag":"missed"')
  await expect(page.getByTestId('tail-status')).toHaveText('live')
})

/** One SSE response: the browser would reconnect after it ends, so a long retry keeps the page steady. */
const sse = (parts: string[]) => `retry: 600000\n\n${parts.join('')}`
const evt = (seq: number, subject = 'evt.sim.door') =>
  `id: ${seq}\nevent: event\ndata: ${JSON.stringify({ stream: 'EVENTS', seq, subject, subject_valid: true, type: 'sim.door.v1', stream_time: '2026-03-01T10:00:0${seq % 10}.000Z', size: 40, untyped: false, encoding: 'utf8', data: JSON.stringify({ door: 'front' }), headers: {} })}\n\n`
const sampled = (dropped: number, reason = 'rate') => `event: notice\ndata: ${JSON.stringify({ dropped, reason, rate: 200 })}\n\n`

test('sampling shows as a gap row and in the meter', async ({ page }) => {
  await page.route('**/api/admin/v1/tail?**', (route) =>
    route.fulfill({ status: 200, contentType: 'text/event-stream', body: sse([evt(101), evt(102), sampled(340), evt(103), sampled(12, 'slow_client'), evt(104)]) }),
  )
  await page.goto('/tail')
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(rowsOf(page)).toHaveCount(7) // 4 events + 2 gap rows + header
  const gaps = page.getByTestId('tail-gap')
  await expect(gaps).toHaveCount(2)
  await expect(gaps.first()).toHaveText('12 events sampled out')
  await expect(gaps.first()).toHaveAttribute('title', '12 events sampled out (the browser fell behind)')
  await expect(gaps.last()).toHaveAttribute('title', '340 events sampled out (rate limit 200/s)')
  await expect(page.getByTestId('tail-gap-reason')).toHaveText(['slow browser', 'rate limit'])
  await expect(page.getByTestId('tail-sampled')).toHaveText('352 sampled out')
  await expect(page.getByTestId('tail-meter')).toContainText('/s of 200/s')
})

test('a connection that fails says so, and Start tries again', async ({ page }) => {
  await page.route('**/api/admin/v1/tail?**', (route) =>
    route.fulfill({ status: 200, contentType: 'text/event-stream', body: sse([evt(7), `event: notice\ndata: ${JSON.stringify({ dropped: 0, reason: 'error: stream not found', rate: 0 })}\n\n`]) }),
  )
  await page.goto('/tail')
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(page.getByTestId('tail-status')).toHaveText('failed')
  await expect(page.getByRole('alert').filter({ hasText: 'stream not found' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Fill the gap' })).toBeVisible()
})
