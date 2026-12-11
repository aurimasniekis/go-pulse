import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router'
import { act, screen } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { render } from '@testing-library/react'
import { expect, test } from 'vitest'
import { Delta, Kpi } from '@/components/Kpi'
import { KeyValueList } from '@/components/KeyValueList'
import { HealthStrip } from '@/components/HealthStrip'
import type { HealthItem } from '@/lib/overview'
import { periodDelta } from '@/lib/overview'
import { cssVariablesResolver, theme } from '@/theme/theme'
import { renderWithTheme } from '@/test/render'

async function renderRouted(node: React.ReactElement) {
  const router = createRouter({ routeTree: createRootRoute({ component: () => node }), history: createMemoryHistory({ initialEntries: ['/'] }) })
  await act(async () => {
    render(
      <MantineProvider theme={theme} cssVariablesResolver={cssVariablesResolver}>
        <RouterProvider router={router} />
      </MantineProvider>,
    )
  })
}

const items: HealthItem[] = [
  { key: 'nats', title: 'NATS', tone: 'ok', value: 'Connected · 2.15.3', meta: 'RTT 0.4 ms · up 12 d', to: '/system' },
  { key: 'alerts', title: 'Alerts', tone: 'danger', value: '1 firing', meta: 'slow_consumers · 6m', to: '/alerts' },
  { key: 'memory', title: 'Memory', tone: 'gray', plain: true, value: '1.8 MiB', meta: 'windows 640 KiB' },
]

test('the health strip renders one card per item, linked, with the tone as data and in words', async () => {
  await renderRouted(<HealthStrip items={items} />)
  const nats = screen.getByTestId('health-nats')
  expect(nats).toHaveAttribute('href', '/system')
  expect(nats).toHaveAttribute('data-tone', 'ok')
  expect(nats).toHaveTextContent('Connected · 2.15.3')
  expect(screen.getByTestId('health-alerts')).toHaveAttribute('data-tone', 'danger')
  expect(screen.getByRole('link', { name: /Alerts: 1 firing/ })).toBeInTheDocument()
  // a card without a target is not a link and a plain figure has no status dot
  const plain = screen.getByTestId('health-memory')
  expect(plain.tagName).toBe('DIV')
  expect(plain.querySelector('.pulse-dot')).toBeNull()
  expect(nats.querySelector('.pulse-dot')).not.toBeNull()
})

test('a KPI shows its delta against the previous period, or only the label without one', () => {
  renderWithTheme(
    <>
      <Kpi label="Events · 24 h" value="41,302" sub={<Delta delta={periodDelta(106, 100)} label="vs previous 24 h" />} bar={{ percent: 42, tip: '42% used' }} testId="k1" />
      <Kpi label="Events · 1 y" value="9" sub={<Delta delta={periodDelta(5, 0)} label="vs previous 1 y" />} testId="k2" />
    </>,
  )
  expect(screen.getByTestId('k1')).toHaveTextContent('▲ 6% vs previous 24 h')
  expect(screen.getByTestId('k1').querySelector('[role="progressbar"]')).not.toBeNull()
  expect(screen.getByTestId('k2')).toHaveTextContent('no earlier data to compare')
  expect(screen.getByTestId('k2').querySelector('[data-testid="kpi-delta"]')).toBeNull()
})

test('the key-value list pairs each label with its value', () => {
  renderWithTheme(<KeyValueList testId="kv" rows={[{ label: 'Server', value: 'nats-1 · 2.15.3', mono: true }, { label: 'Mode', value: 'Standalone (no cluster)' }]} />)
  const dl = screen.getByTestId('kv')
  expect(dl.querySelectorAll('dt')).toHaveLength(2)
  expect(dl.querySelector('dd.mono')).toHaveTextContent('nats-1 · 2.15.3')
})
