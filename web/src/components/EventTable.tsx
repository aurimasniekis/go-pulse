import { ActionIcon, Badge, Menu, Text } from '@mantine/core'
import { useClipboard } from '@mantine/hooks'
import { IconDots } from '@tabler/icons-react'
import { useMemo, type ReactNode } from 'react'
import type { EventDTO } from '@/api/client'
import { densityRowHeight, eventKey, type Density, type FilterField } from '@/lib/explorer'
import { formatBytes, formatTime, preview, shellQuote } from '@/lib/format'
import { notifyOk } from '@/lib/notify'
import { VirtualTable, type Column } from './VirtualTable'

/** The Type cell: an undecodable placeholder is marked as such instead of reading as an untyped event. */
export function typeCell(e: EventDTO): ReactNode {
  if (e.undecodable) return <Badge color="warn" variant="light">undecodable</Badge>
  return e.untyped ? <Badge color="gray" variant="outline">untyped</Badge> : <Text size="sm" truncate>{e.type}</Text>
}

/** The Payload cell: a placeholder says why there is nothing to show. */
export function payloadCell(e: EventDTO): ReactNode {
  return (
    <Text size="sm" className="mono" c="dimmed" fs={e.undecodable ? 'italic' : undefined} truncate>
      {e.undecodable ? `unreadable: ${e.reason ?? 'malformed header block'}` : preview(e.data, e.encoding)}
    </Text>
  )
}

/** The event columns with the row-actions menu, shared by the Explorer and the Live tail. */
export function useEventColumns(onSelect: (e: EventDTO) => void, onFilter: (field: FilterField, value: string) => void): Column<EventDTO>[] {
  const clip = useClipboard()
  return useMemo<Column<EventDTO>[]>(() => {
    const copy = (v: string, what: string) => {
      clip.copy(v)
      notifyOk(`Copied ${what}`)
    }
    return [
      { key: 'seq', header: 'Seq', width: '84px', align: 'right', render: (e) => <Text size="sm" className="mono">{e.seq}</Text> },
      { key: 'time', header: 'Stored', width: '184px', render: (e) => <Text size="sm" className="mono">{formatTime(e.stream_time)}</Text> },
      {
        key: 'subject',
        header: 'Subject',
        width: 'minmax(180px, 1.2fr)',
        render: (e) => (
          <Text size="sm" className="mono" c={e.subject_valid ? undefined : 'warn'} truncate>
            {e.subject}
          </Text>
        ),
      },
      {
        key: 'type',
        header: 'Type',
        width: 'minmax(120px, 0.8fr)',
        render: typeCell,
      },
      { key: 'size', header: 'Size', width: '76px', align: 'right', render: (e) => <Text size="sm">{formatBytes(e.size)}</Text> },
      { key: 'preview', header: 'Payload', width: 'minmax(200px, 2fr)', render: payloadCell },
      {
        key: 'actions',
        header: <span className="pulse-sr">Actions</span>,
        width: '36px',
        align: 'right',
        render: (e) => (
          <Menu position="bottom-end" withinPortal>
            <Menu.Target>
              <ActionIcon
                variant="subtle"
                color="gray"
                size="sm"
                tabIndex={-1}
                className="pulse-row-actions"
                aria-label={`Actions for #${e.seq}`}
                onClick={(ev) => ev.stopPropagation()}
              >
                <IconDots size={14} />
              </ActionIcon>
            </Menu.Target>
            <Menu.Dropdown onClick={(ev) => ev.stopPropagation()}>
              <Menu.Item onClick={() => onSelect(e)}>Open details</Menu.Item>
              <Menu.Item onClick={() => copy(e.subject, 'subject')}>Copy subject</Menu.Item>
              {e.id && <Menu.Item onClick={() => copy(e.id!, 'id')}>Copy id</Menu.Item>}
              <Menu.Item onClick={() => copy(JSON.stringify(e, null, 2), 'event JSON')}>Copy as JSON</Menu.Item>
              <Menu.Item onClick={() => copy(`pulse sub ${shellQuote(e.subject)} --seq ${e.seq}`, 'replay command')}>Copy replay command</Menu.Item>
              <Menu.Divider />
              <Menu.Item onClick={() => onFilter('subject', e.subject)}>Filter by this subject</Menu.Item>
              {!e.untyped && e.type && <Menu.Item onClick={() => onFilter('type', e.type!)}>Filter by this type</Menu.Item>}
            </Menu.Dropdown>
          </Menu>
        ),
      },
    ]
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [onSelect, onFilter])
}

/**
 * The Explorer's event grid: the shared event columns plus a row-actions menu (open, copy, filter by this subject or type),
 * a density (compact or comfortable rows) and an ARIA grid with keyboard navigation from VirtualTable.
 */
export function EventTable({
  rows,
  selected,
  onSelect,
  onFilter,
  density,
  height,
  empty,
  footer,
}: {
  rows: EventDTO[]
  selected?: string
  onSelect: (e: EventDTO) => void
  onFilter: (field: FilterField, value: string) => void
  density: Density
  height: string
  empty: ReactNode
  footer?: ReactNode
}) {
  const columns = useEventColumns(onSelect, onFilter)
  return (
    <VirtualTable
      testId="events-table"
      label="Events"
      rows={rows}
      columns={columns}
      rowKey={eventKey}
      selectedKey={selected}
      onRowClick={onSelect}
      rowHeight={densityRowHeight[density]}
      height={height}
      empty={empty}
      footer={footer}
    />
  )
}
