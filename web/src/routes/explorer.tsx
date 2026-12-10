import { Badge, Button, Group, NumberInput, SegmentedControl, Select, TagsInput, Text, TextInput } from '@mantine/core'
import { useHotkeys, useLocalStorage } from '@mantine/hooks'
import { IconDownload, IconKeyboard, IconRefresh, IconSend } from '@tabler/icons-react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { EventDTO } from '@/api/client'
import { useEvent, useEvents, useStreams, useSystemInfo, type EventsQuery } from '@/api/queries'
import { Can } from '@/components/Can'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { EventPane } from '@/components/EventPane'
import { EventTable } from '@/components/EventTable'
import { Field } from '@/components/Field'
import { FilterBar } from '@/components/FilterBar'
import { PageHeader } from '@/components/PageHeader'
import { PublishModal } from '@/components/PublishModal'
import { RangePicker } from '@/components/RangePicker'
import { SavedViewsMenu } from '@/components/SavedViewsMenu'
import { ScanStrip, reasonLabel, stripState } from '@/components/ScanStrip'
import { Shortcuts } from '@/components/Shortcuts'
import { activeFilterCount, eventKey, eventsNDJSON, filterByValue, scanProgress, stepIndex, type Density, type FilterField } from '@/lib/explorer'
import { presetFor, presetRange, type TimeRange } from '@/lib/range'
import { addView, loadViews, persistViews, removeView, viewQuery, type SavedView } from '@/lib/savedViews'
import { parseEventsSearch } from '@/lib/search'
import { useStopwatch } from '@/lib/useStopwatch'

export const Route = createFileRoute('/explorer')({
  validateSearch: (s: Record<string, unknown>): EventsQuery => parseEventsSearch(s),
  component: Explorer,
})

interface Draft {
  stream: string
  subject: string[]
  dir: 'forward' | 'backward'
  start_seq: number | ''
  to_seq: number | ''
  range: TimeRange
  type: string
  header: string[]
  contains: string
  json_path: string
  json_value: string
}

function toDraft(q: EventsQuery): Draft {
  return {
    stream: q.stream ?? 'EVENTS',
    subject: q.subject ?? [],
    dir: q.dir ?? 'backward',
    start_seq: q.start_seq ?? '',
    to_seq: q.to_seq ?? '',
    range: { start: q.start_time, end: q.end_time },
    type: q.type ?? '',
    header: q.header ?? [],
    contains: q.contains ?? '',
    json_path: q.json_path ?? '',
    json_value: q.json_value ?? '',
  }
}

function toSearch(d: Draft, focus?: number): EventsQuery {
  const { range, ...rest } = d
  return parseEventsSearch({
    ...rest,
    stream: d.stream === 'EVENTS' ? undefined : d.stream,
    dir: d.dir === 'backward' ? undefined : d.dir,
    start_seq: d.start_seq === '' ? undefined : d.start_seq,
    to_seq: d.to_seq === '' ? undefined : d.to_seq,
    start_time: range.start,
    end_time: range.end,
    focus,
  })
}

/** The server refuses an oldest-first read that starts at both a sequence and a time. */
function draftClash(d: Draft): string | null {
  if (d.dir === 'forward' && d.start_seq !== '' && d.range.start) return 'Oldest first starts at From seq or at the range start, not both.'
  return null
}

/** The sequence bounds point the wrong way for the order (the server answers 422). */
function seqClash(d: Draft): string | null {
  if (d.start_seq === '' || d.to_seq === '') return null
  if (d.dir === 'forward' && d.start_seq > d.to_seq) return 'From seq is above Up to seq.'
  if (d.dir === 'backward' && d.start_seq < d.to_seq) return 'Up to seq is below Down to seq.'
  return null
}

const tableHeight = 'clamp(340px, calc(100vh - 520px), 1000px)'

function Explorer() {
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { focus, ...applied } = search
  // The focused event lives in the URL but is not part of the search: moving it must not reset the filter draft.
  const appliedKey = JSON.stringify(applied)
  const [draft, setDraft] = useState<Draft>(() => toDraft(applied))
  useEffect(() => setDraft(toDraft(applied)), [appliedKey]) // eslint-disable-line react-hooks/exhaustive-deps
  const set = <K extends keyof Draft>(k: K, v: Draft[K]) => setDraft((d) => ({ ...d, [k]: v }))
  const stream = applied.stream ?? 'EVENTS'

  const streams = useStreams()
  const publicUrl = useSystemInfo().data?.connect.public_url ?? ''
  const query = useMemo(() => ({ ...applied, limit: 100 }), [appliedKey]) // eslint-disable-line react-hooks/exhaustive-deps
  const events = useEvents(query)
  const rows = useMemo(() => events.data?.pages.flatMap((p) => p.events) ?? [], [events.data])
  const pages = events.data?.pages ?? []
  const last = pages.at(-1)
  const scanned = pages.reduce((n, p) => n + p.scanned, 0)
  const seconds = useStopwatch(events.isFetching, appliedKey)

  const [scanAll, setScanAll] = useState(false)
  useEffect(() => setScanAll(false), [appliedKey])
  useEffect(() => {
    if (!scanAll || events.isFetching) return
    if (events.hasNextPage && !events.isFetchNextPageError) void events.fetchNextPage()
    else setScanAll(false)
  }, [scanAll, events.isFetching, events.hasNextPage, events.isFetchNextPageError]) // eslint-disable-line react-hooks/exhaustive-deps

  const [publishing, setPublishing] = useState(false)
  const [density, setDensity] = useLocalStorage<Density>({ key: 'pulse.explorer.density', defaultValue: 'compact' })
  const [views, setViews] = useState<SavedView[]>(() => loadViews())
  const updateViews = (v: SavedView[]) => {
    setViews(v)
    persistViews(v)
  }

  // The detail pane: the focused event, from the loaded rows or fetched by sequence.
  const index = focus === undefined ? -1 : rows.findIndex((r) => r.seq === focus)
  const fetched = useEvent(stream, focus, focus !== undefined && index < 0 && !events.isLoading)
  const event: EventDTO | undefined = index >= 0 ? rows[index] : fetched.data
  const select = useCallback(
    (e: EventDTO) => void navigate({ search: (p) => ({ ...p, focus: e.seq }), replace: true }),
    [navigate],
  )
  const close = useCallback(() => void navigate({ search: (p) => ({ ...p, focus: undefined }), replace: true }), [navigate])
  const step = useCallback(
    (d: 1 | -1) => {
      const to = stepIndex(index, d, rows.length)
      if (to >= 0 && to !== index) select(rows[to])
    },
    [index, rows, select],
  )
  const applyFilter = useCallback((field: FilterField, value: string) => void navigate({ search: filterByValue(applied, field, value) }), [navigate, appliedKey]) // eslint-disable-line react-hooks/exhaustive-deps

  const subjects = useRef<HTMLInputElement>(null)
  useHotkeys([
    ['f', (e) => { e.preventDefault(); subjects.current?.focus() }],
    ['j', () => step(1)],
    ['k', () => step(-1)],
    [']', () => step(1)],
    ['[', () => step(-1)],
    ['Escape', () => focus !== undefined && close()],
  ])

  const exportRows = () => {
    const url = URL.createObjectURL(new Blob([eventsNDJSON(rows)], { type: 'application/x-ndjson' }))
    const a = Object.assign(document.createElement('a'), { href: url, download: `pulse-${stream}-${rows.length}-events.ndjson` })
    document.body.append(a)
    a.click()
    a.remove()
    setTimeout(() => URL.revokeObjectURL(url), 0)
  }

  // The focused sequence belongs to one stream: another stream drops it.
  const apply = () => void navigate({ search: toSearch(draft, draft.stream === stream ? focus : undefined) })
  const state = stripState({ fetching: events.isFetching, partial: !!last?.partial, hasNext: !!events.hasNextPage })
  const progress = scanProgress(last, applied)
  const clash = draftClash(draft)
  const seqError = seqClash(draft)
  const docked = focus !== undefined

  return (
    <>
      <PageHeader
        title="Explorer"
        description="Browse stored events. Filters on type, headers and payload run in pulsed within a scan budget."
        actions={
          <>
            <Can perm="events.publish">
              <Button variant="default" leftSection={<IconSend size={14} />} onClick={() => setPublishing(true)}>
                Publish event
              </Button>
            </Can>
            <Button leftSection={<IconRefresh size={14} />} variant="default" onClick={() => events.refetch()} loading={events.isFetching && !events.isFetchingNextPage}>
              Refresh
            </Button>
          </>
        }
      />
      <FilterBar
        testId="filter-bar"
        onApply={apply}
        onReset={() => void navigate({ search: applied.stream ? { stream: applied.stream } : {} })}
        applyDisabled={!!clash || !!seqError || (!!draft.range.start && !!draft.range.end && Date.parse(draft.range.start) > Date.parse(draft.range.end))}
        activeCount={activeFilterCount(applied)}
        extra={
          <SavedViewsMenu
            views={views}
            onApply={(v) => {
              const q = { ...v.query } as Record<string, unknown>
              if (v.preset) {
                q.start_time = presetRange(v.preset).start
                delete q.end_time
              }
              void navigate({ search: parseEventsSearch(q) })
            }}
            onSave={(name) => updateViews(addView(views, name, viewQuery(applied), presetFor({ start: applied.start_time, end: applied.end_time })))}
            onDelete={(v) => updateViews(removeView(views, v.id))}
          />
        }
      >
        <Select label="Stream" data={(streams.data ?? []).map((s) => s.name)} value={draft.stream} onChange={(v) => set('stream', v ?? 'EVENTS')} searchable allowDeselect={false} />
        <TagsInput ref={subjects} label="Subjects" placeholder="evt.home.>  + Enter" value={draft.subject} onChange={(v) => set('subject', v)} clearable className="mono" />
        <TextInput label="Type" placeholder="home.door.opened.v1" value={draft.type} onChange={(e) => set('type', e.currentTarget.value)} className="mono" />
        <TagsInput label="Headers" placeholder="key=value  + Enter" value={draft.header} onChange={(v) => set('header', v)} clearable className="mono" />
        <TextInput label="Payload contains" value={draft.contains} onChange={(e) => set('contains', e.currentTarget.value)} />
        <TextInput label="JSON path" placeholder="door.name" value={draft.json_path} onChange={(e) => set('json_path', e.currentTarget.value)} className="mono" />
        <TextInput label="JSON value" placeholder="equals" value={draft.json_value} onChange={(e) => set('json_value', e.currentTarget.value)} className="mono" />
        <Field label="Order">
          <SegmentedControl
            fullWidth
            aria-label="Order"
            value={draft.dir}
            onChange={(v) => set('dir', v as Draft['dir'])}
            data={[
              { label: 'Newest first', value: 'backward' },
              { label: 'Oldest first', value: 'forward' },
            ]}
          />
        </Field>
        <NumberInput label={draft.dir === 'forward' ? 'From seq' : 'Up to seq'} error={seqError} min={1} value={draft.start_seq} onChange={(v) => set('start_seq', typeof v === 'number' ? v : '')} allowDecimal={false} />
        <NumberInput label={draft.dir === 'forward' ? 'Up to seq' : 'Down to seq'} min={1} value={draft.to_seq} onChange={(v) => set('to_seq', typeof v === 'number' ? v : '')} allowDecimal={false} />
        <RangePicker value={draft.range} onChange={(r) => set('range', r)} label="Stored time" error={clash} />
      </FilterBar>
      <ErrorAlert error={events.error} />
      <ScanStrip
        state={state}
        matches={rows.length}
        scanned={scanned}
        progress={progress}
        reason={last?.reason}
        seconds={seconds}
        scanningAll={scanAll}
        onContinue={() => void events.fetchNextPage()}
        onScanAll={() => setScanAll(true)}
        onStop={() => setScanAll(false)}
      />
      <Group justify="space-between" mb={6}>
        <Group gap="xs">
          <Text size="xs" c="dimmed">
            {last && last.last_seq > 0 ? `Stream ${stream}: seq ${last.first_seq.toLocaleString('en-US')}–${last.last_seq.toLocaleString('en-US')}` : `Stream ${stream}`}
          </Text>
          {applied.dir === 'forward' && <Badge variant="light" color="gray">oldest first</Badge>}
        </Group>
        <Group gap="xs">
          <SegmentedControl size="xs" aria-label="Row density" value={density} onChange={(v) => setDensity(v as Density)} data={[{ label: 'Compact', value: 'compact' }, { label: 'Comfortable', value: 'comfortable' }]} />
          <Button size="xs" variant="default" leftSection={<IconDownload size={14} />} disabled={rows.length === 0} onClick={exportRows}>
            Export NDJSON ({rows.length.toLocaleString('en-US')})
          </Button>
          <Shortcuts>
            <Button size="xs" variant="subtle" color="gray" leftSection={<IconKeyboard size={14} />}>
              Keys
            </Button>
          </Shortcuts>
        </Group>
      </Group>
      <div className="pulse-explorer" data-docked={docked || undefined}>
        <EventTable
          rows={rows}
          selected={focus !== undefined && index >= 0 ? eventKey(rows[index]) : undefined}
          onSelect={select}
          onFilter={applyFilter}
          density={density}
          height={tableHeight}
          empty={
            events.isLoading ? (
              <EmptyState title="Loading…" py="md" />
            ) : last?.partial || events.hasNextPage ? (
              <EmptyState
                title="No match yet"
                description={`The scan stopped at the ${reasonLabel(last?.reason)} budget after ${scanned.toLocaleString('en-US')} messages, before reaching the end. Continue to scan further; this is not a final result.`}
                action={
                  <Button size="xs" variant="default" loading={events.isFetching} onClick={() => void events.fetchNextPage()}>
                    Continue scan
                  </Button>
                }
                py="md"
              />
            ) : events.isError ? (
              <EmptyState title="Events could not be loaded" description="See the error above, then Refresh to try again." py="md" />
            ) : (
              <EmptyState title="No events match these filters" description="The whole range was scanned." py="md" />
            )
          }
        />
        {docked && (
          <EventPane
            event={event}
            loading={events.isLoading || fetched.isLoading}
            position={index >= 0 ? index + 1 : undefined}
            count={rows.length}
            onPrev={index > 0 ? () => step(-1) : undefined}
            onNext={index >= 0 && index < rows.length - 1 ? () => step(1) : undefined}
            onClose={close}
            onFilter={applyFilter}
            publicUrl={publicUrl}
            link={typeof window === 'undefined' ? '' : window.location.href}
            height={tableHeight}
          />
        )}
      </div>
      <PublishModal opened={publishing} onClose={() => setPublishing(false)} />
    </>
  )
}
