import { Text } from '@mantine/core'
import type { ReactNode } from 'react'

/** Label and value rows of a card; `mono` marks values that are identifiers. */
export function KeyValueList({ rows, testId }: { rows: { label: string; value: ReactNode; mono?: boolean }[]; testId?: string }) {
  return (
    <dl className="pulse-kv" data-testid={testId} style={{ margin: 0 }}>
      {rows.map((r) => (
        <div key={r.label}>
          <Text component="dt" size="sm" c="dimmed">
            {r.label}
          </Text>
          <Text component="dd" size="sm" className={r.mono ? 'mono' : undefined} m={0}>
            {r.value}
          </Text>
        </div>
      ))}
    </dl>
  )
}
