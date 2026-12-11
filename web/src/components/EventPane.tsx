import type { ReactNode } from 'react'
import { ActionIcon, Group, Loader, Paper, ScrollArea, Text, Tooltip } from '@mantine/core'
import { IconChevronDown, IconChevronUp, IconX } from '@tabler/icons-react'
import type { EventDTO } from '@/api/client'
import type { FilterField } from '@/lib/explorer'
import { formatNumber } from '@/lib/format'
import { EventDetail } from './EventDetail'

/**
 * The Explorer's docked detail pane: the selected event beside the table, with previous / next (in the loaded rows,
 * newest-first order as shown), close, and the shared EventDetail. Esc closes it, j / k or [ / ] step.
 */
export function EventPane({
  event,
  loading,
  position,
  count,
  onPrev,
  onNext,
  onClose,
  onFilter,
  publicUrl,
  link,
  height,
  actions,
}: {
  event?: EventDTO
  loading?: boolean
  /** 1-based place of the event in the loaded rows, when it is one of them. */
  position?: number
  count: number
  onPrev?: () => void
  onNext?: () => void
  onClose: () => void
  onFilter: (field: FilterField, value: string) => void
  publicUrl: string
  link: string
  height: string
  /** Extra controls in the header, before the step buttons. */
  actions?: ReactNode
}) {
  return (
    <Paper withBorder component="aside" aria-label="Event detail" data-testid="event-pane" className="pulse-pane" style={{ height }}>
      <Group justify="space-between" wrap="nowrap" className="pulse-pane-head">
        <Text fw={600} size="sm" truncate>
          {event ? `${event.stream} #${formatNumber(event.seq)}` : 'Event'}
        </Text>
        <Group gap={2} wrap="nowrap">
          {position !== undefined && (
            <Text size="xs" c="dimmed" mr={4}>
              {position} of {formatNumber(count)}
            </Text>
          )}
          {actions}
          <Tooltip label="Previous event (k or [)">
            <ActionIcon variant="subtle" color="gray" aria-label="Previous event" disabled={!onPrev} onClick={onPrev}>
              <IconChevronUp size={16} />
            </ActionIcon>
          </Tooltip>
          <Tooltip label="Next event (j or ])">
            <ActionIcon variant="subtle" color="gray" aria-label="Next event" disabled={!onNext} onClick={onNext}>
              <IconChevronDown size={16} />
            </ActionIcon>
          </Tooltip>
          <Tooltip label="Close (Esc)">
            <ActionIcon variant="subtle" color="gray" aria-label="Close detail" onClick={onClose}>
              <IconX size={16} />
            </ActionIcon>
          </Tooltip>
        </Group>
      </Group>
      <ScrollArea className="pulse-pane-body" type="auto" offsetScrollbars>
        {event ? (
          <EventDetail event={event} publicUrl={publicUrl} link={link} onFilter={onFilter} />
        ) : loading ? (
          <Group justify="center" py="xl">
            <Loader size="sm" />
          </Group>
        ) : (
          <Text size="sm" c="dimmed" py="md">
            This event is not in the stream any more (it may have aged out) or you may not read it.
          </Text>
        )}
      </ScrollArea>
    </Paper>
  )
}
