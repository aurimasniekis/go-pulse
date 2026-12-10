import { Card, Progress, Text, Tooltip } from '@mantine/core'
import type { ReactNode } from 'react'
import type { periodDelta } from '@/lib/overview'

/** "▲ 6%" against the previous period; rises read as ok, falls stay neutral (less traffic is not an error). */
export function Delta({ delta, label }: { delta: ReturnType<typeof periodDelta>; label: string }) {
  // Without a previous period to compare with, say so rather than show a bare "vs previous".
  if (!delta) return <>no earlier data to compare</>
  const arrow = delta.dir === 'up' ? '▲' : delta.dir === 'down' ? '▼' : '■'
  return (
    <>
      <Text span size="xs" fw={600} c={delta.dir === 'up' ? 'ok' : 'dimmed'} data-testid="kpi-delta">
        {arrow} {delta.pct}%
      </Text>{' '}
      {label}
    </>
  )
}

/** A KPI card: label, big number, an optional usage bar, one line of context. */
export function Kpi({ label, value, sub, bar, testId }: { label: string; value: ReactNode; sub?: ReactNode; bar?: { percent: number; tip: string }; testId?: string }) {
  return (
    <Card data-testid={testId} className="pulse-kpi">
      <Text size="xs" c="dimmed" fw={600}>
        {label}
      </Text>
      <Text fz={22} fw={650} lh={1.3}>
        {value}
      </Text>
      {bar && (
        <Tooltip label={bar.tip}>
          <Progress value={bar.percent} size={4} mt={6} color={bar.percent > 85 ? 'warn' : 'indigo'} aria-label={bar.tip} />
        </Tooltip>
      )}
      {sub && (
        <Text size="xs" c="dimmed" mt={2}>
          {sub}
        </Text>
      )}
    </Card>
  )
}
