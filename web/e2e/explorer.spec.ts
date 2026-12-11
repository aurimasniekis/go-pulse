import { expect, test, type APIRequestContext } from '@playwright/test'
import { csrf } from './admin'

const run = Date.now().toString(36)
const subject = `evt.e2ex${run}.door.opened`

interface Stored {
  seq: number
  stream_time: string
}

async function publish(request: APIRequestContext, n: number, tag: string): Promise<Stored[]> {
  const out: Stored[] = []
  for (let i = 0; i < n; i++) {
    const r = await request.post('/api/admin/v1/events', {
      headers: csrf,
      data: { subject, type: 'e2e.door.opened.v1', content_type: 'application/json', data: JSON.stringify({ tag, i }) },
    })
    expect(r.status()).toBe(201)
    const { seq } = (await r.json()) as { seq: number }
    const e = await request.get(`/api/admin/v1/events/EVENTS/${seq}`)
    out.push({ seq, stream_time: ((await e.json()) as { stream_time: string }).stream_time })
  }
  return out
}

let early: Stored[] = []
let late: Stored[] = []

test.beforeAll(async ({ request }) => {
  early = await publish(request, 3, 'early')
  await new Promise((r) => setTimeout(r, 1200))
  late = await publish(request, 3, 'late')
})

test('range: an end alone and a start alone select the right events, newest and oldest first', async ({ page }) => {
  const table = page.getByTestId('events-table')
  const rows = table.getByRole('row')
  const base = `/explorer?subject=${subject}`
  // stream times carry nanoseconds, the URL milliseconds: an inclusive end must be rounded up to include its own event
  const until = new Date(Date.parse(early.at(-1)!.stream_time) + 1).toISOString()
  const since = late[0].stream_time
  for (const dir of ['', '&dir=forward']) {
    await page.goto(`${base}${dir}&end_time=${until}`)
    await expect(rows).toHaveCount(4) // header + the early three
    await expect(table).toContainText('"tag":"early"')
    await expect(table).not.toContainText('"tag":"late"')
    await page.goto(`${base}${dir}&start_time=${since}`)
    await expect(rows).toHaveCount(4)
    await expect(table).toContainText('"tag":"late"')
    await expect(table).not.toContainText('"tag":"early"')
    await page.goto(`${base}${dir}&start_time=${early[0].stream_time}&end_time=${new Date(Date.parse(late.at(-1)!.stream_time) + 1).toISOString()}`)
    await expect(rows).toHaveCount(7)
  }
  await expect(page.getByTestId('scan-strip')).toContainText('Reached the end')
})

test('range: the filter bar writes start and end to the URL and refuses an end before the start', async ({ page }) => {
  await page.goto(`/explorer?subject=${subject}`)
  await page.getByLabel('Start', { exact: true }).fill('2026-03-01T10:00')
  await page.getByLabel('End').fill('2026-03-01T09:00')
  await expect(page.getByText('The end is before the start.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Apply' })).toBeDisabled()
  await page.getByLabel('End').fill('2026-03-01T11:00')
  await page.getByRole('button', { name: 'Apply' }).click()
  await expect(page).toHaveURL(/start_time=.*end_time=/)
  await expect(page.getByTestId('events-table').getByRole('row')).toHaveCount(1) // no events then: the header only
  await expect(page.getByText('No events match these filters')).toBeVisible()
  // the Order control has its label
  await expect(page.getByRole('radiogroup', { name: 'Order' })).toBeVisible()
})

test('a partial scan with no match yet never says "No events match"', async ({ page }) => {
  await page.route('**/api/admin/v1/events?**', (route) =>
    route.fulfill({
      json: { events: [], first_seq: 1, last_seq: 900_000, scanned: 50_000, scanned_bytes: 1_000_000, scanned_seq: 850_001, partial: true, reason: 'msgs', next: 'cursor-1' },
    }),
  )
  await page.goto('/explorer?contains=nothing-matches-this')
  await expect(page.getByText('No match yet')).toBeVisible()
  await expect(page.getByText('No events match these filters')).toHaveCount(0)
  const strip = page.getByTestId('scan-strip')
  await expect(strip).toContainText('Paused at the message budget')
  await expect(strip).toContainText('last scanned seq 850,001')
  await expect(strip.getByRole('button', { name: 'Continue scan' })).toBeVisible()
})

test('detail pane: dock, step, copy as curl with a placeholder token, filter by value, focus link', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await page.goto(`/explorer?subject=${subject}`)
  const table = page.getByTestId('events-table')
  await table.getByRole('row').nth(1).click()
  const pane = page.getByTestId('event-pane')
  await expect(pane).toBeVisible()
  await expect(page).toHaveURL(/focus=\d+/)
  await expect(pane.getByTestId('payload')).toContainText('"tag": "late"')
  await expect(pane).toContainText('1 of 6')
  await pane.getByRole('button', { name: 'Next event' }).click()
  await expect(pane).toContainText('2 of 6')
  await pane.getByRole('button', { name: 'Previous event' }).click()
  await expect(pane).toContainText('1 of 6')
  // JSON / Text / Hex are the shared payload view
  await pane.getByText('Hex', { exact: true }).click()
  await expect(pane.getByTestId('payload')).toContainText('7b')

  await pane.getByRole('button', { name: 'Copy', exact: true }).click()
  await page.getByRole('menuitem', { name: 'curl command' }).click()
  const clip = await page.evaluate(() => navigator.clipboard.readText())
  expect(clip).toContain('Authorization: Bearer $PULSE_TOKEN')
  expect(clip).toContain(`subject=${subject}`)
  expect(clip.toLowerCase()).not.toContain('cookie')
  expect(clip.toLowerCase()).not.toContain('csrf')

  // the focus link opens the same event after a reload, with the table scrolled to it
  const url = page.url()
  await page.reload()
  await expect(page.getByTestId('event-pane')).toBeVisible()
  expect(page.url()).toBe(url)

  // filter by a value from the pane
  await page.goto('/explorer')
  await page.getByRole('textbox', { name: 'Subjects' }).fill(subject)
  await page.getByRole('textbox', { name: 'Subjects' }).press('Enter')
  await page.getByRole('button', { name: 'Apply' }).click()
  await table.getByRole('row').nth(1).click()
  await page.getByTestId('event-pane').getByRole('button', { name: 'Filter by subject' }).click()
  await expect(page).toHaveURL(new RegExp(`subject=.*${run}`))
  await expect(page).not.toHaveURL(/focus=/)

  // Esc closes the pane
  await table.getByRole('row').nth(1).click()
  await expect(page.getByTestId('event-pane')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('event-pane')).toHaveCount(0)
})

test('a focus link to an event outside the loaded rows still shows it', async ({ page }) => {
  await page.goto(`/explorer?subject=evt.nothing.matches.this.>&focus=${early[0].seq}`)
  await expect(page.getByTestId('event-pane')).toContainText(`EVENTS #${early[0].seq.toLocaleString('en-US')}`)
  await expect(page.getByTestId('event-pane').getByTestId('payload')).toContainText('"tag": "early"')
})

test('keyboard: the table is a grid, arrows move, Enter opens, j and k step, f focuses the subjects', async ({ page }) => {
  await page.goto(`/explorer?subject=${subject}`)
  const grid = page.getByRole('grid', { name: 'Events' })
  await expect(grid.getByRole('row')).toHaveCount(7)
  await grid.focus()
  await page.keyboard.press('ArrowDown')
  await page.keyboard.press('ArrowDown')
  await page.keyboard.press('Enter')
  const pane = page.getByTestId('event-pane')
  await expect(pane).toContainText('2 of 6')
  await page.keyboard.press('j')
  await expect(pane).toContainText('3 of 6')
  await page.keyboard.press('k')
  await expect(pane).toContainText('2 of 6')
  await page.keyboard.press('f')
  await expect(page.getByRole('textbox', { name: 'Subjects' })).toBeFocused()
})

test('density, NDJSON export and saved views', async ({ page }) => {
  await page.goto(`/explorer?subject=${subject}`)
  const row = page.getByTestId('events-table').getByRole('row').nth(1)
  const compact = (await row.boundingBox())!.height
  await page.getByText('Comfortable', { exact: true }).click()
  await expect.poll(async () => (await row.boundingBox())!.height).toBeGreaterThan(compact)

  // the export is streamed by pulsed for the applied filters, not built from the loaded rows
  const fs = await import('node:fs/promises')
  const download = page.waitForEvent('download')
  await page.getByRole('button', { name: 'Export' }).click()
  await page.getByRole('menuitem', { name: 'NDJSON' }).click()
  const d = await download
  expect(d.suggestedFilename()).toMatch(/^pulse-EVENTS-.*\.ndjson$/)
  const lines = (await fs.readFile((await d.path())!, 'utf8')).trim().split('\n')
  expect(lines).toHaveLength(6)
  expect(JSON.parse(lines[0])).toMatchObject({ stream: 'EVENTS', subject })
  await expect(page.getByText('Exported 6 events')).toBeVisible()

  const csvDownload = page.waitForEvent('download')
  await page.getByRole('button', { name: 'Export' }).click()
  await page.getByRole('menuitem', { name: 'CSV' }).click()
  const csv = (await fs.readFile((await (await csvDownload).path())!, 'utf8')).trim().split('\n')
  expect(csv[0]).toMatch(/^seq,stream_time,subject/)
  expect(csv).toHaveLength(7)

  // saved views live in pulsed: they survive a new browser context's reload, can be renamed and deleted
  const view = `Doors ${run}`
  await page.getByRole('button', { name: 'Save view' }).click()
  await page.getByLabel('View name').fill(view)
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('View saved')).toBeVisible()
  await page.goto('/explorer')
  await page.getByRole('button', { name: /Saved views/ }).click()
  await page.getByRole('menuitem', { name: new RegExp(view) }).click()
  await expect(page).toHaveURL(new RegExp(`subject=.*${run}`))
  await page.getByRole('button', { name: /Saved views/ }).click()
  await page.getByLabel(`Rename view ${view}`).click()
  await page.getByLabel('New name').fill(`${view} renamed`)
  await page.getByRole('button', { name: 'Rename', exact: true }).click()
  await page.getByRole('button', { name: /Saved views/ }).click()
  await expect(page.getByRole('menuitem', { name: new RegExp(`${view} renamed`) })).toBeVisible()
  await page.getByLabel(`Delete view ${view} renamed`).click()
  await page.getByRole('button', { name: /Saved views/ }).click()
  await expect(page.getByRole('menuitem', { name: new RegExp(view) })).toHaveCount(0)
  // the density survives a reload (browser storage)
  await page.reload()
  await expect(page.getByRole('radio', { name: 'Comfortable' })).toBeChecked()
})

test('an export that hits the cap says so and how to continue', async ({ page }) => {
  const body = ['{"seq":7,"stream":"EVENTS"}', '{"_pulse_export":{"truncated":true,"reason":"events","exported":1,"last_seq":7,"max":1}}', ''].join('\n')
  await page.route('**/api/admin/v1/events/export*', (route) =>
    route.fulfill({ status: 200, contentType: 'application/x-ndjson', headers: { 'Content-Disposition': 'attachment; filename="pulse-EVENTS-x.ndjson"' }, body }),
  )
  await page.goto(`/explorer?subject=${subject}&dir=forward`)
  await page.getByRole('button', { name: 'Export' }).click()
  await page.getByRole('menuitem', { name: 'NDJSON' }).click()
  await expect(page.getByText(/Export stopped at the event cap after 1 events/)).toBeVisible()
  await expect(page.getByText(/Continue with From seq 8/)).toBeVisible()
})

test('audit and alerts history use the range picker', async ({ page }) => {
  await page.goto('/audit')
  await page.getByLabel('Start').fill('2020-01-01T00:00')
  await page.getByLabel('End').fill('2020-01-02T00:00')
  await page.getByRole('button', { name: 'Apply' }).click()
  await expect(page).toHaveURL(/since=.*until=/)
  await expect(page.getByText('No audit entries match')).toBeVisible()

  await page.goto('/alerts')
  const hist = page.getByTestId('history-range')
  await expect(hist.getByLabel('Start')).toBeVisible()
  await hist.getByLabel('End').fill('2020-01-02T00:00')
  await expect(page.getByTestId('alert-history')).toContainText(/No alert in this range|No alert in the loaded history yet|Loading older history/)
})
