import { ActionIcon, Alert, Badge, Button, Divider, Group, Menu, Stack, Table, Text, Tooltip } from '@mantine/core'
import { useClipboard } from '@mantine/hooks'
import { IconCheck, IconChevronDown, IconCopy, IconFilter } from '@tabler/icons-react'
import type { EventDTO } from '@/api/client'
import { eventCurl, type FilterField } from '@/lib/explorer'
import { formatTime, shellQuote } from '@/lib/format'
import { notifyOk } from '@/lib/notify'
import { PayloadView } from './PayloadView'

function CopyIcon({ value, label }: { value: string; label: string }) {
  const clip = useClipboard({ timeout: 1500 })
  return (
    <Tooltip label={clip.copied ? 'Copied' : label}>
      <ActionIcon variant="subtle" onClick={() => clip.copy(value)} aria-label={label} color={clip.copied ? 'ok' : 'gray'}>
        {clip.copied ? <IconCheck size={14} /> : <IconCopy size={14} />}
      </ActionIcon>
    </Tooltip>
  )
}

function Row({ k, v, mono = true, copy, filter, onFilter }: { k: string; v?: string | number | null; mono?: boolean; copy?: boolean; filter?: { field: FilterField; value: string }; onFilter?: (field: FilterField, value: string) => void }) {
  const has = v !== undefined && v !== null && v !== ''
  return (
    <Table.Tr>
      <Table.Td w={110} valign="top">
        <Text size="xs" c="dimmed">
          {k}
        </Text>
      </Table.Td>
      <Table.Td>
        <Group gap={2} wrap="nowrap" justify="space-between" align="flex-start">
          <Text size="sm" className={mono ? 'mono' : undefined} style={{ wordBreak: 'break-all' }}>
            {has ? v : '—'}
          </Text>
          {has && (copy || (filter && onFilter)) && (
            <Group gap={0} wrap="nowrap" style={{ flex: 'none' }}>
              {copy && <CopyIcon value={String(v)} label={`Copy ${k}`} />}
              {filter && onFilter && (
                <Tooltip label={`Filter by this ${k}`}>
                  <ActionIcon variant="subtle" color="gray" aria-label={`Filter by ${k}`} onClick={() => onFilter(filter.field, filter.value)}>
                    <IconFilter size={14} />
                  </ActionIcon>
                </Tooltip>
              )}
            </Group>
          )}
        </Group>
      </Table.Td>
    </Table.Tr>
  )
}

/** The copy actions of an event: curl (placeholder token), the event as JSON, the payload, the replay command, a link. */
function CopyMenu({ event, publicUrl, link }: { event: EventDTO; publicUrl: string; link?: string }) {
  const clip = useClipboard()
  const copy = (value: string, what: string) => {
    clip.copy(value)
    notifyOk(`Copied ${what}`)
  }
  const replay = `pulse sub ${shellQuote(event.subject)} --seq ${event.seq}`
  return (
    <Menu position="bottom-end" withinPortal>
      <Menu.Target>
        <Button size="xs" variant="default" leftSection={<IconCopy size={14} />} rightSection={<IconChevronDown size={12} />}>
          Copy
        </Button>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Item onClick={() => copy(eventCurl(event, publicUrl), 'curl command')}>curl command</Menu.Item>
        <Menu.Item onClick={() => copy(JSON.stringify(event, null, 2), 'event JSON')}>Event as JSON</Menu.Item>
        <Menu.Item onClick={() => copy(event.data, 'payload')} disabled={event.encoding !== 'utf8'}>
          Payload
        </Menu.Item>
        <Menu.Item onClick={() => copy(replay, 'replay command')}>Replay command</Menu.Item>
        {link && <Menu.Item onClick={() => copy(link, 'link')}>Link to this event</Menu.Item>}
      </Menu.Dropdown>
    </Menu>
  )
}

const hidden = (k: string) => k.startsWith('ce-') || k === 'Nats-Msg-Id' || k === 'content-type'

/**
 * One event in full: badges, the key fields with copy and filter-by-value actions, the payload (JSON, Text, Hex) and the
 * other headers. Shared by the Explorer's docked pane and the Live tail drawer. `onFilter` (Explorer only) adds the value
 * as a filter.
 */
export function EventDetail({ event, publicUrl, link, onFilter }: { event: EventDTO; publicUrl: string; link?: string; onFilter?: (field: FilterField, value: string) => void }) {
  const extra = Object.entries(event.headers).filter(([k]) => !hidden(k))
  const replay = `pulse sub ${shellQuote(event.subject)} --seq ${event.seq}`
  return (
    <Stack gap="md" data-testid="event-detail">
      <Group justify="space-between" gap={6}>
        <Group gap={6}>
          {event.undecodable ? <Badge color="warn">undecodable</Badge> : event.untyped ? <Badge color="gray">untyped</Badge> : <Badge>{event.type}</Badge>}
          {!event.subject_valid && (
            <Tooltip label="Subject does not follow evt.<domain>.<entity>.<action>[.<key>]">
              <Badge color="warn">non-conforming subject</Badge>
            </Tooltip>
          )}
          {event.blob && <Badge color="info">blob</Badge>}
        </Group>
        <CopyMenu event={event} publicUrl={publicUrl} link={link} />
      </Group>
      <Table withRowBorders={false} verticalSpacing={2}>
        <Table.Tbody>
          <Row k="subject" v={event.subject} copy filter={{ field: 'subject', value: event.subject }} onFilter={onFilter} />
          {!event.untyped && <Row k="type" v={event.type} copy filter={{ field: 'type', value: event.type ?? '' }} onFilter={onFilter} />}
          <Row k="sequence" v={event.seq} />
          <Row k="stored" v={formatTime(event.stream_time)} />
          <Row k="ce-time" v={formatTime(event.event_time)} />
          <Row k="id" v={event.id} copy />
          <Row k="source" v={event.source} />
          <Row k="size" v={`${event.size} bytes`} mono={false} />
          {event.blob && <Row k="blob" v={`${event.blob.bucket}/${event.blob.name} (${event.blob.size} bytes)`} />}
        </Table.Tbody>
      </Table>
      <Group gap={6} wrap="nowrap">
        <Text size="xs" c="dimmed" style={{ flex: 'none' }}>
          Replay from here
        </Text>
        <Text size="xs" className="mono" truncate>
          {replay}
        </Text>
        <CopyIcon value={replay} label="Copy replay command" />
      </Group>
      <Divider label="Payload" labelPosition="left" />
      {event.undecodable ? (
        <Alert color="warn" variant="light" title="This event cannot be read" data-testid="undecodable-note">
          Its stored header block is malformed ({event.reason ?? 'malformed header block'}), so the headers and payload are not available. Only the sequence, subject, stored time and size are known.
        </Alert>
      ) : (
        <PayloadView key={`${event.stream}:${event.seq}`} data={event.data} encoding={event.encoding} contentType={event.content_type} />
      )}
      {extra.length > 0 && (
        <>
          <Divider label="Other headers" labelPosition="left" />
          <Table withRowBorders={false} verticalSpacing={2}>
            <Table.Tbody>
              {extra.map(([k, v]) => {
                const value = (v ?? []).join(', ')
                return <Row key={k} k={k} v={value} filter={{ field: 'header', value: `${k}=${(v ?? [])[0] ?? ''}` }} onFilter={onFilter} />
              })}
            </Table.Tbody>
          </Table>
        </>
      )}
    </Stack>
  )
}
