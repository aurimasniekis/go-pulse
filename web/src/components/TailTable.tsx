import { Badge, Text } from '@mantine/core'
import { useMemo, type ReactNode } from 'react'
import type { EventDTO } from '@/api/client'
import type { FilterField } from '@/lib/explorer'
import { formatTime } from '@/lib/format'
import { gapHeadline, gapReason, gapText, type TailRow } from '@/lib/tail'
import { useEventColumns } from './EventTable'
import { VirtualTable, type Column } from './VirtualTable'

/** The Live tail grid: the Explorer's event columns, plus gap rows where events were sampled out or not kept. */
export function TailTable({
  rows,
  selected,
  onSelect,
  onFilter,
  height,
  empty,
  footer,
}: {
  rows: TailRow[]
  selected?: string
  onSelect: (e: EventDTO) => void
  onFilter: (field: FilterField, value: string) => void
  height: string
  empty: ReactNode
  footer?: ReactNode
}) {
  const base = useEventColumns(onSelect, onFilter)
  const columns = useMemo<Column<TailRow>[]>(
    () =>
      base.map((c) => ({
        ...c,
        render: (r: TailRow) => {
          if (r.kind === 'event') return c.render(r.event)
          switch (c.key) {
            case 'seq':
              return <Text size="sm" c="warn" className="mono" aria-hidden>…</Text>
            case 'time':
              return <Text size="sm" className="mono" c="dimmed">{formatTime(new Date(r.at).toISOString())}</Text>
            case 'subject':
              return <Text size="sm" c="warn" fs="italic" title={gapText(r)} truncate data-testid="tail-gap">{gapHeadline(r)}</Text>
            case 'type':
              return <Badge color="warn" variant="light" data-testid="tail-gap-reason">{gapReason(r)}</Badge>
            case 'preview':
              return <Text size="sm" c="dimmed" truncate>{r.lost ? 'Stored in the stream, but not kept here.' : 'Stored in the stream: the Explorer shows them.'}</Text>
            default:
              return null
          }
        },
      })),
    [base],
  )
  return (
    <VirtualTable
      testId="tail-table"
      label="Live events"
      rows={rows}
      columns={columns}
      rowKey={(r) => r.key}
      selectedKey={selected}
      onRowClick={(r) => r.kind === 'event' && onSelect(r.event)}
      rowHeight={28}
      height={height}
      empty={empty}
      footer={footer}
    />
  )
}
