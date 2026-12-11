import { Alert, Badge, Button, Group, Modal, NumberInput, Progress, Select, Stack, Table, TagsInput, Text, TextInput } from '@mantine/core'
import { IconInfoCircle } from '@tabler/icons-react'
import { useEffect, useState } from 'react'
import { useOutboundHooks, useReplayMutations, useReplays, type EventsQuery, type ReplayJob } from '@/api/queries'
import { RangePicker } from '@/components/RangePicker'
import { formatTime } from '@/lib/format'
import { notifyErr, notifyOk } from '@/lib/notify'
import { replayDefaultMax, replayDefaultRate, replayFilterFromQuery, replayMaxEvents, replayMaxRate, replayPercent, replayReason } from '@/lib/replay'
import type { TimeRange } from '@/lib/range'

const stateColor: Record<ReplayJob['state'], string> = { running: 'indigo', completed: 'ok', canceled: 'gray', failed: 'danger' }

interface Draft {
  subject: string[]
  type: string
  header: string[]
  contains: string
  json_path: string
  json_value: string
  range: TimeRange
  max: number | ''
  rate: number | ''
}

function toDraft(q: EventsQuery | undefined): Draft {
  return {
    subject: q?.subject ?? [],
    type: q?.type ?? '',
    header: q?.header ?? [],
    contains: q?.contains ?? '',
    json_path: q?.json_path ?? '',
    json_value: q?.json_value ?? '',
    range: { start: q?.start_time, end: q?.end_time },
    max: replayDefaultMax,
    rate: replayDefaultRate,
  }
}

function JobRow({ job, onCancel, canceling }: { job: ReplayJob; onCancel: () => void; canceling: boolean }) {
  const running = job.state === 'running'
  return (
    <Table.Tr data-testid="replay-job" data-state={job.state}>
      <Table.Td>
        <Badge variant="light" color={stateColor[job.state]}>
          {job.state}
        </Badge>
      </Table.Td>
      <Table.Td ff="monospace">{formatTime(job.created_at)}</Table.Td>
      <Table.Td miw={220}>
        <Progress value={replayPercent(job)} size="sm" animated={running} color={job.state === 'failed' ? 'danger' : undefined} aria-label={`Replay progress ${replayPercent(job)}%`} />
        <Text size="xs" c="dimmed" mt={4}>
          sent {job.sent.toLocaleString('en-US')} · failed {job.failed.toLocaleString('en-US')} · skipped {job.skipped.toLocaleString('en-US')} · cap {job.max_events.toLocaleString('en-US')} · {job.rate}/s
          {job.reason ? ` · ${replayReason(job.reason)}` : ''}
        </Text>
        {job.error && (
          <Text size="xs" c="danger">
            {job.error}
          </Text>
        )}
      </Table.Td>
      <Table.Td>
        {running && (
          <Button size="compact-xs" variant="default" color="danger" loading={canceling} onClick={onCancel} aria-label={`Cancel replay ${job.id}`}>
            Cancel
          </Button>
        )}
      </Table.Td>
    </Table.Tr>
  )
}

/**
 * Replays stored events matching a filter and time range to an outbound hook (administrators). Progress is polled while a
 * job runs; Cancel stops it. Shown from the Explorer (with its applied filters) and from the Webhooks page.
 */
export function ReplayModal({ opened, onClose, hookId, query }: { opened: boolean; onClose: () => void; hookId?: string; query?: EventsQuery }) {
  const hooks = useOutboundHooks(opened && !hookId)
  const [hook, setHook] = useState<string | null>(hookId ?? null)
  const [d, setD] = useState<Draft>(() => toDraft(query))
  useEffect(() => {
    if (!opened) return
    setHook(hookId ?? null)
    setD(toDraft(query))
  }, [opened]) // eslint-disable-line react-hooks/exhaustive-deps
  const set = <K extends keyof Draft>(k: K, v: Draft[K]) => setD((x) => ({ ...x, [k]: v }))
  const selected = hooks.data?.find((h) => h.id === hook)
  const replays = useReplays(opened ? hook : null)
  const m = useReplayMutations(hook)
  const running = (replays.data ?? []).some((j) => j.state === 'running')
  const rangeBad = !!d.range.start && !!d.range.end && Date.parse(d.range.start) > Date.parse(d.range.end)
  const start = () => {
    const filter = replayFilterFromQuery({
      subject: d.subject,
      type: d.type || undefined,
      header: d.header,
      contains: d.contains || undefined,
      json_path: d.json_path || undefined,
      json_value: d.json_value || undefined,
      start_time: d.range.start,
      end_time: d.range.end,
      dir: query?.dir,
      start_seq: query?.start_seq,
      to_seq: query?.to_seq,
    })
    m.start.mutate(
      { filter, max_events: d.max === '' ? undefined : d.max, rate: d.rate === '' ? undefined : d.rate },
      { onSuccess: () => notifyOk('Replay started'), onError: notifyErr },
    )
  }
  return (
    <Modal opened={opened} onClose={onClose} title="Replay events to a webhook" size="xl">
      <Stack gap="sm">
        <Alert variant="light" color="gray" icon={<IconInfoCircle size={16} />}>
          Re-sends stored events, oldest first, as signed POSTs with <code>Pulse-Replay: true</code> headers, marked as replays in the delivery log. Only EVENTS
          within the hook's own subject filter are sent, at most {replayMaxEvents.toLocaleString('en-US')} per job, up to {replayMaxRate} a second.
        </Alert>
        {hookId ? (
          <Text size="sm">
            Hook: <b>{hooks.data?.find((h) => h.id === hookId)?.name ?? hookId}</b>
          </Text>
        ) : (
          <Select
            label="Webhook"
            placeholder="Choose an outbound hook"
            data={(hooks.data ?? []).map((h) => ({ value: h.id, label: h.paused ? `${h.name} (paused)` : h.name, disabled: h.paused }))}
            value={hook}
            onChange={setHook}
            searchable
            allowDeselect={false}
          />
        )}
        {selected && (
          <Text size="xs" c="dimmed">
            Hook filter <code>{selected.filter}</code>: with no subjects below, that is what is replayed.
          </Text>
        )}
        <Group grow align="flex-start">
          <TagsInput label="Subjects" placeholder="evt.home.>  + Enter" value={d.subject} onChange={(v) => set('subject', v)} className="mono" />
          <TextInput label="Type" value={d.type} onChange={(e) => set('type', e.currentTarget.value)} className="mono" />
        </Group>
        <Group grow align="flex-start">
          <TagsInput label="Headers" placeholder="key=value  + Enter" value={d.header} onChange={(v) => set('header', v)} className="mono" />
          <TextInput label="Payload contains" value={d.contains} onChange={(e) => set('contains', e.currentTarget.value)} />
        </Group>
        <Group grow align="flex-start">
          <TextInput label="JSON path" value={d.json_path} onChange={(e) => set('json_path', e.currentTarget.value)} className="mono" />
          <TextInput label="JSON value" value={d.json_value} onChange={(e) => set('json_value', e.currentTarget.value)} className="mono" />
        </Group>
        <Group grow align="flex-start">
          <RangePicker value={d.range} onChange={(r) => set('range', r)} label="Stored time" />
        </Group>
        <Group grow align="flex-start">
          <NumberInput label="Event cap" description={`At most ${replayMaxEvents.toLocaleString('en-US')}`} min={1} max={replayMaxEvents} allowDecimal={false} value={d.max} onChange={(v) => set('max', typeof v === 'number' ? v : '')} />
          <NumberInput label="Events per second" description={`At most ${replayMaxRate}`} min={1} max={replayMaxRate} allowDecimal={false} value={d.rate} onChange={(v) => set('rate', typeof v === 'number' ? v : '')} />
        </Group>
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>
            Close
          </Button>
          <Button onClick={start} loading={m.start.isPending} disabled={!hook || running || rangeBad || d.max === '' || d.rate === ''}>
            {running ? 'A replay is running' : 'Start replay'}
          </Button>
        </Group>
        {hook && (
          <>
            <Text fw={600} size="sm">
              Recent replays
            </Text>
            <Table data-testid="replay-jobs">
              <Table.Tbody>
                {(replays.data ?? []).length === 0 && (
                  <Table.Tr>
                    <Table.Td c="dimmed">No replays yet.</Table.Td>
                  </Table.Tr>
                )}
                {(replays.data ?? []).map((j) => (
                  <JobRow key={j.id} job={j} canceling={m.cancel.isPending && m.cancel.variables === j.id} onCancel={() => m.cancel.mutate(j.id, { onSuccess: () => notifyOk('Replay canceled'), onError: notifyErr })} />
                ))}
              </Table.Tbody>
            </Table>
          </>
        )}
      </Stack>
    </Modal>
  )
}
