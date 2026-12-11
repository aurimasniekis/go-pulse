import { Badge, Button, Group, Paper, Select, TagsInput, Text, TextInput, Tooltip } from '@mantine/core'
import { useHotkeys } from '@mantine/hooks'
import { IconExternalLink, IconHistory, IconKeyboard, IconPlayerPause, IconPlayerPlay, IconPlayerStop, IconTrash } from '@tabler/icons-react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { EventDTO } from '@/api/client'
import { useStreams, useSystemInfo } from '@/api/queries'
import { EmptyState } from '@/components/EmptyState'
import { EventPane } from '@/components/EventPane'
import { FilterBar } from '@/components/FilterBar'
import { PageHeader } from '@/components/PageHeader'
import { SavedViewsMenu } from '@/components/SavedViewsMenu'
import { Shortcuts, type KeyList } from '@/components/Shortcuts'
import { ConnectionChip, SamplingMeter } from '@/components/TailStatus'
import { TailTable } from '@/components/TailTable'
import { eventKey, filterByValue, stepIndex, type FilterField } from '@/lib/explorer'
import { formatNumber } from '@/lib/format'
import { addView, loadViews, persistViews, removeView, tailViewsKey, viewQuery, type SavedView } from '@/lib/savedViews'
import { eventRows, jumpSearch, MAX_ROWS, parseTailSearch, tailFilterCount, tailFilterErrors, type TailFilters } from '@/lib/tail'
import { useTail } from '@/lib/useTail'

export const Route = createFileRoute('/tail')({
  validateSearch: (s: Record<string, unknown>): TailFilters => parseTailSearch(s),
  component: Tail,
})

interface Draft {
  stream: string
  subject: string[]
  type: string
  header: string[]
  contains: string
  json_path: string
  json_value: string
}

const toDraft = (q: TailFilters): Draft => ({
  stream: q.stream ?? 'EVENTS',
  subject: q.subject ?? [],
  type: q.type ?? '',
  header: q.header ?? [],
  contains: q.contains ?? '',
  json_path: q.json_path ?? '',
  json_value: q.json_value ?? '',
})
const toSearch = (d: Draft): TailFilters => parseTailSearch({ ...d, stream: d.stream === 'EVENTS' ? undefined : d.stream })

const tailKeys: KeyList = [
  [['p'], 'Pause or resume the list'],
  [['s'], 'Start or stop the tail'],
  [['c'], 'Clear the list'],
  [['f'], 'Focus the subject filter'],
  [['j', 'k'], 'Next / previous event'],
  [[']', '['], 'Next / previous event'],
  [['e'], 'Open the event in the Explorer'],
  [['Esc'], 'Close the detail pane'],
  [['Tab'], 'Focus the event table (↑ ↓ move, Enter opens)'],
]

/** Edits to the filters apply by themselves after this pause, so the tail follows what is typed. */
const LIVE_EDIT_MS = 600
const tableHeight = 'clamp(300px, calc(100vh - 480px), 900px)'

/** Freeze on hover only where a mouse hovers: a tap on a touch screen fires mouseenter and never a leave. */
const canHover = () => typeof window !== 'undefined' && window.matchMedia?.('(hover: hover) and (pointer: fine)').matches === true

function Tail() {
  const applied = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const appliedKey = JSON.stringify(applied)

  const [draft, setDraft] = useState<Draft>(() => toDraft(applied))
  const set = <K extends keyof Draft>(k: K, v: Draft[K]) => setDraft((d) => ({ ...d, [k]: v }))
  // The URL is the applied filters. A draft the user is still typing must not be overwritten by the URL catching up.
  const submitted = useRef(appliedKey)
  useEffect(() => {
    if (appliedKey !== submitted.current) setDraft(toDraft(applied))
    submitted.current = appliedKey
  }, [appliedKey]) // eslint-disable-line react-hooks/exhaustive-deps
  const errors = tailFilterErrors(draft)
  const invalid = !!errors.header || !!errors.json
  const commit = useCallback(
    (d: Draft) => {
      const search = toSearch(d)
      const key = JSON.stringify(search)
      if (key === submitted.current) return
      submitted.current = key
      void navigate({ search, replace: true })
    },
    [navigate],
  )
  useEffect(() => {
    if (invalid) return
    const t = setTimeout(() => commit(draft), LIVE_EDIT_MS)
    return () => clearTimeout(t)
  }, [draft, invalid, commit])

  const streams = useStreams()
  const publicUrl = useSystemInfo().data?.connect.public_url ?? ''
  const [paused, setPaused] = useState(false)
  const [hovering, setHovering] = useState(false)
  const tail = useTail({ hold: paused || hovering })
  const running = tail.status === 'connecting' || tail.status === 'live' || tail.status === 'reconnecting'

  // The filters the list was collected under: another filter set starts a fresh list, and cannot be filled.
  const collected = useRef(appliedKey)
  const start = (fill = false) => {
    const fresh = collected.current !== appliedKey
    collected.current = appliedKey
    tail.start(applied, { fill: fill && !fresh, reset: fresh })
  }
  const first = useRef(true)
  useEffect(() => {
    if (first.current) {
      first.current = false
      return
    }
    if (running) {
      collected.current = appliedKey
      tail.start(applied, { reset: true })
    }
  }, [appliedKey]) // eslint-disable-line react-hooks/exhaustive-deps
  const canFill = !running && tail.seenSeq > 0 && collected.current === appliedKey

  const [views, setViews] = useState<SavedView[]>(() => loadViews(undefined, tailViewsKey))
  const updateViews = (v: SavedView[]) => {
    setViews(v)
    persistViews(v, undefined, tailViewsKey)
  }

  const [selected, setSelected] = useState<EventDTO>()
  const events = useMemo(() => eventRows(tail.rows), [tail.rows])
  const index = selected ? events.findIndex((e) => eventKey(e) === eventKey(selected)) : -1
  const step = (d: 1 | -1) => {
    const to = stepIndex(index, d, events.length)
    if (to >= 0 && to !== index) setSelected(events[to])
  }
  const jump = (e: EventDTO) => void navigate({ to: '/explorer', search: jumpSearch(applied, e) })
  const applyFilter = (field: FilterField, value: string) => {
    const q = filterByValue({ ...applied }, field, value)
    const d = toDraft(parseTailSearch({ ...q }))
    setDraft(d)
    commit(d)
  }

  const subjects = useRef<HTMLInputElement>(null)
  useHotkeys([
    ['p', () => (running || paused) && setPaused((p) => !p)],
    ['s', () => (running ? tail.stop() : !invalid && start())],
    ['c', () => tail.clear()],
    ['f', (e) => { e.preventDefault(); subjects.current?.focus() }],
    ['j', () => step(1)],
    ['k', () => step(-1)],
    [']', () => step(1)],
    ['[', () => step(-1)],
    ['e', () => selected && jump(selected)],
    ['Escape', () => selected && setSelected(undefined)],
  ])

  const applyNow = () => !invalid && commit(draft)
  return (
    <>
      <PageHeader
        title="Live tail"
        description="New events as they arrive, filtered in pulsed. Limited to 200 events/s per session; the excess is sampled out and counted, and stays stored for the Explorer."
      />
      <FilterBar
        testId="filter-bar"
        onApply={applyNow}
        onReset={() => {
          const d = toDraft({ stream: draft.stream === 'EVENTS' ? undefined : draft.stream })
          setDraft(d)
          commit(d)
        }}
        applyDisabled={invalid}
        activeCount={tailFilterCount(applied)}
        extra={
          <SavedViewsMenu
            views={views}
            onApply={(v) => {
              const d = toDraft(parseTailSearch({ ...v.query }))
              setDraft(d)
              commit(d)
            }}
            onSave={(name) => updateViews(addView(views, name, parseTailSearch({ ...viewQuery(applied) })))}
            onDelete={(v) => updateViews(removeView(views, v.id))}
          />
        }
      >
        <Select label="Stream" data={(streams.data ?? []).map((s) => s.name)} value={draft.stream} onChange={(v) => set('stream', v ?? 'EVENTS')} searchable allowDeselect={false} />
        <TagsInput ref={subjects} label="Subjects" placeholder="evt.home.>  + Enter" value={draft.subject} onChange={(v) => set('subject', v)} clearable className="mono" />
        <TextInput label="Type" placeholder="home.door.opened.v1" value={draft.type} onChange={(e) => set('type', e.currentTarget.value)} className="mono" />
        <TagsInput label="Headers" placeholder="key=value  + Enter" value={draft.header} onChange={(v) => set('header', v)} error={errors.header} clearable className="mono" />
        <TextInput label="Payload contains" value={draft.contains} onChange={(e) => set('contains', e.currentTarget.value)} />
        <TextInput label="JSON path" placeholder="door.name" value={draft.json_path} onChange={(e) => set('json_path', e.currentTarget.value)} error={errors.json} className="mono" />
        <TextInput label="JSON value" placeholder="equals" value={draft.json_value} onChange={(e) => set('json_value', e.currentTarget.value)} className="mono" />
      </FilterBar>
      <Paper withBorder p="xs" mb="sm" data-testid="tail-controls">
        <Group justify="space-between" gap="sm">
          <Group gap="xs">
            {running ? (
              <Button color="danger" variant="light" leftSection={<IconPlayerStop size={14} />} onClick={tail.stop}>
                Stop
              </Button>
            ) : (
              <Button leftSection={<IconPlayerPlay size={14} />} onClick={() => start()} disabled={invalid}>
                Start
              </Button>
            )}
            {canFill && (
              <Tooltip label={`Replays stored events from seq ${formatNumber(tail.seenSeq + 1)}, then goes live`}>
                <Button variant="default" leftSection={<IconHistory size={14} />} onClick={() => start(true)} disabled={invalid}>
                  Fill the gap
                </Button>
              </Tooltip>
            )}
            <Button
              variant="default"
              leftSection={paused ? <IconPlayerPlay size={14} /> : <IconPlayerPause size={14} />}
              onClick={() => setPaused((p) => !p)}
              disabled={!running && !paused}
            >
              {paused ? 'Resume' : 'Pause'}
            </Button>
            <Button variant="subtle" color="gray" leftSection={<IconTrash size={14} />} onClick={() => tail.clear()}>
              Clear
            </Button>
          </Group>
          <Group gap="md">
            <SamplingMeter rate={tail.rate} limit={tail.limit} dropped={tail.dropped} />
            <ConnectionChip status={tail.status} />
            <Shortcuts keys={tailKeys}>
              <Button size="xs" variant="subtle" color="gray" leftSection={<IconKeyboard size={14} />}>
                Keys
              </Button>
            </Shortcuts>
          </Group>
        </Group>
        {tail.error && (
          <Text size="xs" c="danger" mt={6} role="alert">
            Tail failed: {tail.error}
          </Text>
        )}
      </Paper>
      {paused && (
        <Paper withBorder p="xs" mb="sm" className="pulse-scan" data-state="partial" data-testid="tail-paused" role="status">
          <Group justify="space-between" gap="sm">
            <Group gap="xs">
              <Badge color="warn" variant="light">
                Paused
              </Badge>
              <Text size="sm" data-testid="tail-new">
                {formatNumber(tail.newCount)} new
              </Text>
              <Text size="xs" c="dimmed">
                Events keep arriving and are held, none are dropped.
              </Text>
            </Group>
            <Button size="xs" onClick={() => setPaused(false)} leftSection={<IconPlayerPlay size={14} />}>
              Resume{tail.newCount > 0 ? ` and show ${formatNumber(tail.newCount)}` : ''}
            </Button>
          </Group>
        </Paper>
      )}
      <div className="pulse-explorer" data-docked={selected ? true : undefined}>
        <div onMouseEnter={() => canHover() && setHovering(true)} onMouseLeave={() => setHovering(false)} data-testid="tail-hover">
          <TailTable
            rows={tail.rows}
            selected={selected ? eventKey(selected) : undefined}
            onSelect={setSelected}
            onFilter={applyFilter}
            height={tableHeight}
            empty={<EmptyState title={tail.status === 'idle' ? 'Press Start to tail new events' : 'Waiting for events…'} py="md" />}
            footer={
              <Group gap="xs">
                <Text size="xs" c="dimmed">
                  {formatNumber(events.length)} shown (max {formatNumber(MAX_ROWS)}) · {tail.rate}/s{paused ? ' · paused' : ''}
                  {hovering && !paused && tail.newCount > 0 ? ` · frozen while you hover: ${formatNumber(tail.newCount)} new` : ''}
                </Text>
                {hovering && !paused && tail.newCount > 0 && (
                  <Badge color="info" variant="light" data-testid="tail-frozen">
                    {formatNumber(tail.newCount)} new
                  </Badge>
                )}
              </Group>
            }
          />
        </div>
        {selected && (
          <EventPane
            event={selected}
            position={index >= 0 ? index + 1 : undefined}
            count={events.length}
            onPrev={index > 0 ? () => step(-1) : undefined}
            onNext={index >= 0 && index < events.length - 1 ? () => step(1) : undefined}
            onClose={() => setSelected(undefined)}
            onFilter={applyFilter}
            publicUrl={publicUrl}
            link=""
            height={tableHeight}
            actions={
              <Tooltip label="Open in the Explorer at this sequence (e)">
                <Button size="compact-xs" variant="light" leftSection={<IconExternalLink size={12} />} onClick={() => jump(selected)} data-testid="tail-open-explorer">
                  Explorer
                </Button>
              </Tooltip>
            }
          />
        )}
      </div>
    </>
  )
}
