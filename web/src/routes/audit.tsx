import { Badge, Button, Code, Group, Select, Text, TextInput, Tooltip } from '@mantine/core'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMemo, useState } from 'react'
import type { AuditEntry } from '@/api/client'
import { useAudit, type AuditQuery } from '@/api/queries'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { FilterBar } from '@/components/FilterBar'
import { RangePicker } from '@/components/RangePicker'
import { PageHeader } from '@/components/PageHeader'
import { VirtualTable, type Column } from '@/components/VirtualTable'
import { statusColor } from '@/lib/status'
import { formatTime } from '@/lib/format'
import { rangeError } from '@/lib/range'

export const Route = createFileRoute('/audit')({
  validateSearch: (s: Record<string, unknown>): AuditQuery => {
    const str = (v: unknown) => (typeof v === 'string' && v.trim() ? v.trim() : undefined)
    const r = str(s.result)
    const iso = (v: unknown) => {
      const t = str(v)
      return t && !Number.isNaN(Date.parse(t)) ? new Date(t).toISOString() : undefined
    }
    return {
      action: str(s.action),
      actor: str(s.actor),
      target: str(s.target),
      result: r === 'ok' || r === 'denied' || r === 'error' ? r : undefined,
      since: iso(s.since),
      until: iso(s.until),
    }
  },
  component: Audit,
})

const columns: Column<AuditEntry>[] = [
  { key: 'time', header: 'Time', width: '190px', render: (e) => <Text size="sm" ff="monospace">{formatTime(e.time)}</Text> },
  { key: 'action', header: 'Action', width: '160px', render: (e) => <Text size="sm" ff="monospace">{e.action}</Text> },
  {
    key: 'result',
    header: 'Result',
    width: '80px',
    render: (e) => (
      <Badge size="sm" color={e.result === 'ok' || e.result === 'denied' ? statusColor(e.result) : 'danger'} variant="light">
        {e.result}
      </Badge>
    ),
  },
  {
    key: 'actor',
    header: 'Actor',
    width: 'minmax(180px, 1fr)',
    render: (e) => (
      <Text size="sm" truncate title={e.actor}>
        {e.actor}
      </Text>
    ),
  },
  { key: 'target', header: 'Target', width: 'minmax(160px, 1fr)', render: (e) => <Text size="sm" ff="monospace" truncate>{e.target}</Text> },
  { key: 'ip', header: 'IP', width: '130px', render: (e) => <Text size="sm" ff="monospace">{e.ip || '—'}</Text> },
  {
    key: 'details',
    header: 'Details',
    width: 'minmax(200px, 2fr)',
    render: (e) => {
      const d = e.details && Object.keys(e.details).length ? JSON.stringify(e.details) : ''
      return (
        <Tooltip label={<Code block>{JSON.stringify(e.details, null, 2)}</Code>} disabled={!d} multiline maw={500}>
          <Text size="sm" ff="monospace" c="dimmed" truncate>
            {d || '—'}
          </Text>
        </Tooltip>
      )
    },
  },
]

function Audit() {
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const [draft, setDraft] = useState<AuditQuery>(search)
  const audit = useAudit(search)
  const rows = useMemo(() => audit.data?.pages.flatMap((p) => p.entries) ?? [], [audit.data])
  return (
    <>
      <PageHeader title="Audit" description="Every admin change and security-relevant action, newest first." />
      <FilterBar
        onApply={() => void navigate({ search: draft })}
        onReset={() => {
          setDraft({})
          void navigate({ search: {} })
        }}
        applyDisabled={!!rangeError({ start: draft.since, end: draft.until })}
      >
        <TextInput label="Action" placeholder="client. (prefix) or client.revoke" value={draft.action ?? ''} onChange={(e) => setDraft({ ...draft, action: e.currentTarget.value || undefined })} className="mono" />
        <TextInput label="Actor" value={draft.actor ?? ''} onChange={(e) => setDraft({ ...draft, actor: e.currentTarget.value || undefined })} />
        <TextInput label="Target" value={draft.target ?? ''} onChange={(e) => setDraft({ ...draft, target: e.currentTarget.value || undefined })} className="mono" />
        <Select
          label="Result"
          clearable
          data={['ok', 'denied', 'error']}
          value={draft.result ?? null}
          onChange={(v) => setDraft({ ...draft, result: (v as AuditQuery['result']) ?? undefined })}
        />
        <RangePicker label="Time" value={{ start: draft.since, end: draft.until }} onChange={(r) => setDraft({ ...draft, since: r.start, until: r.end })} />
      </FilterBar>
      <ErrorAlert error={audit.error} />
      <VirtualTable
        testId="audit-table"
        rows={rows}
        columns={columns}
        rowKey={(e) => e.id}
        height="calc(100vh - 300px)"
        empty={<EmptyState title={audit.isLoading ? 'Loading…' : 'No audit entries match'} py="md" />}
        footer={
          <Group justify="space-between">
            <Text size="xs" c="dimmed">
              {rows.length} entries
            </Text>
            <Button size="xs" variant="default" disabled={!audit.hasNextPage} loading={audit.isFetchingNextPage} onClick={() => void audit.fetchNextPage()}>
              Load older
            </Button>
          </Group>
        }
      />
    </>
  )
}
