import { expect, test } from '@playwright/test'

test('overview: health strip, KPIs, streams and the NATS card render real data', async ({ page }) => {
  await page.goto('/')
  const strip = page.getByTestId('health-strip')
  await expect(strip).toBeVisible()
  await expect(strip.getByTestId('health-nats')).toContainText('Connected')
  await expect(strip.getByTestId('health-jetstream')).toContainText('streams')
  await expect(strip.getByTestId('health-states')).toContainText('lag')
  await expect(strip.getByTestId('health-alerts')).toBeVisible()
  await expect(page.getByTestId('kpi-events')).toContainText('Stored events')
  await expect(page.getByTestId('kpi-connections')).toContainText('subscriptions')
  await expect(page.getByTestId('throughput-chart')).toBeVisible()
  await expect(page.getByTestId('overview-streams').getByRole('row', { name: /EVENTS/ })).toContainText('managed')
  await expect(page.getByTestId('nats-card')).toContainText('Client TLS')
  await expect(page.getByTestId('storage-card')).toContainText('Subject index')
  await expect(page.getByTestId('live-indicator')).toContainText('every 10 s')
})

test('overview: the range and the stream live in the URL', async ({ page }) => {
  await page.goto('/')
  await page.getByTestId('range-select').getByText('7d', { exact: true }).click()
  await expect(page).toHaveURL(/range=7d/)
  await expect(page.getByTestId('kpi-24h')).toContainText('Events · 7 d')
  await page.reload()
  await expect(page.getByTestId('range-select').getByRole('radio', { name: '7d' })).toBeChecked()
  await page.goto('/?stream=EVENTS&range=1h')
  await expect(page.getByTestId('kpi-24h')).toContainText('Events · 1 h')
  await expect(page.getByTestId('stream-select')).toHaveValue('EVENTS')
  // an unknown range is the default, not an error
  await page.goto('/?range=nope')
  await expect(page.getByTestId('kpi-24h')).toContainText('Events · 24 h')
})

test('states: the engine strip and status pills', async ({ page }) => {
  await page.goto('/states')
  const strip = page.getByTestId('health-strip')
  await expect(strip.getByTestId('health-engine')).toContainText('lag')
  await expect(strip.getByTestId('health-definitions')).toContainText('states')
  await expect(strip.getByTestId('health-memory')).toContainText('windows')
  await expect(strip.getByTestId('health-errors')).toBeVisible()
  await expect(page.getByRole('button', { name: 'New state' })).toBeVisible()
})
