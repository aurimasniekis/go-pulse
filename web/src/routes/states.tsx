import { ActionIcon, Alert, Badge, Button, Card, CopyButton, Divider, Drawer, Group, Modal, NumberInput, Select, Stack, Switch, Table, Tabs, TagsInput, Text, Textarea, TextInput, Tooltip } from '@mantine/core'
import { useForm } from '@mantine/form'
import { IconAlertTriangle, IconCheck, IconCopy, IconEdit, IconFlask, IconPlus, IconRefresh, IconRestore, IconSearch, IconTrash } from '@tabler/icons-react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { useCan } from '@/api/auth'
import { admin, check, unwrap, type Schemas } from '@/api/client'
import { StateActions } from '@/features/states/StateActions'
import { StateHistory } from '@/features/states/StateHistory'
import { useStateDetail, useStates, useStatesEngine, useSystemInfo } from '@/api/queries'
import { HealthStrip } from '@/components/HealthStrip'
import { statusColor } from '@/lib/status'
import { EmptyState } from '@/components/EmptyState'
import { Can } from '@/components/Can'
import { ConfirmModal } from '@/components/ConfirmModal'
import { ErrorAlert } from '@/components/ErrorAlert'
import { PageHeader } from '@/components/PageHeader'
import { formatDuration, formatNumber, formatTime, timeAgo } from '@/lib/format'
import { notifyErr, notifyOk } from '@/lib/notify'
import {
  bodyFromForm, broadFilter, definitionKey, emptyStateForm, engineStrip, formFromState, stateStatus, visibilityTone, maxFilters, maxWindowsPerState, readCurl, stateWarnings, validateStateForm, valueText,
  type AdminState, type StateFormValues,
} from '@/lib/states'

export const Route = createFileRoute('/states')({ component: States })

type Limits = Schemas['StateLimits']

const invalidate = (qc: ReturnType<typeof useQueryClient>) => qc.invalidateQueries({ queryKey: ['states'] })

function Warnings({ values }: { values: Pick<StateFormValues, 'visibility' | 'change_events' | 'backfill'> }) {
  const w = stateWarnings(values)
  if (w.length === 0) return null
  return (
    <Stack gap={6} data-testid="state-warnings">
      {w.map((t) => (
        <Alert key={t} color="warn" variant="light" icon={<IconAlertTriangle size={16} />} p="xs">
          <Text size="xs">{t}</Text>
        </Alert>
      ))}
    </Stack>
  )
}

function TestPanel({ values }: { values: StateFormValues }) {
  const key = definitionKey(values)
  // The run's variable is the definition it evaluated, so an edit after it marks the result stale.
  const run = useMutation({
    mutationFn: async (_ranFor: string) => unwrap(await admin.POST('/states/test', { body: { definition: bodyFromForm({ ...values, name: values.name || 'test' }), limit: 20 } })),
    onError: notifyErr,
  })
  const r = run.data
  const stale = !!r && run.variables !== key
  return (
    <Stack gap={6} data-testid="state-test-panel">
      <Group justify="space-between">
        <Text size="sm" fw={500}>
          Test against the latest matching events
        </Text>
        <Button size="xs" variant="light" leftSection={<IconFlask size={14} />} loading={run.isPending} onClick={() => run.mutate(key)}>
          {stale ? 'Test again' : 'Test'}
        </Button>
      </Group>
      {stale && (
        <Text size="xs" c="warn" data-testid="state-test-stale">
          The definition changed since this test ran: the results below are for the earlier version.
        </Text>
      )}
      {r && (
        <Stack gap={6} style={stale ? { opacity: 0.55 } : undefined}>
          {r.steps.length === 0 && (
            <Text size="sm" c="dimmed" data-testid="state-test-empty">
              No matching events yet.
            </Text>
          )}
          {r.truncated && <Text size="xs" c="dimmed">Only the newest events were evaluated.</Text>}
          {r.read_partial && <Text size="xs" c="warn">Reading events hit a budget: the list may be incomplete.</Text>}
          {r.steps.length > 0 && (
            <Table data-testid="state-test-steps" fz="xs">
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Time</Table.Th>
                  <Table.Th>Subject</Table.Th>
                  <Table.Th>Outcome</Table.Th>
                  <Table.Th>Value</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {r.steps.map((s, i) => (
                  <Table.Tr key={i}>
                    <Table.Td ff="monospace">{formatTime(s.time)}</Table.Td>
                    <Table.Td ff="monospace">{s.subject}</Table.Td>
                    <Table.Td>
                      <Badge size="xs" variant="light" color={s.error ? 'danger' : s.changed ? 'ok' : 'gray'}>
                        {s.error ? 'error' : s.outcome}
                      </Badge>
                      {s.error && (
                        <Text size="xs" c="danger" ff="monospace">
                          {s.error}
                        </Text>
                      )}
                    </Table.Td>
                    <Table.Td ff="monospace">{s.active ? valueText(s.value, 80) : 'cleared'}</Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          )}
          {r.ticks.length > 0 && (
            <Text size="xs" c="dimmed">
              Simulated window ticks: {r.ticks.map((t) => `${t.window} → ${t.error ? 'error' : valueText(t.value, 40)}`).join(', ')}
            </Text>
          )}
        </Stack>
      )}
    </Stack>
  )
}

function StateForm({ state, opened, limits, onClose }: { state: AdminState | null; opened: boolean; limits?: Limits; onClose: () => void }) {
  const qc = useQueryClient()
  const form = useForm<StateFormValues>({ initialValues: emptyStateForm, validate: (v) => validateStateForm(v, state === null) })
  useEffect(() => {
    if (!opened) return
    form.setValues(state ? formFromState(state) : emptyStateForm)
    form.resetDirty()
    form.clearErrors()
  }, [opened, state]) // eslint-disable-line react-hooks/exhaustive-deps
  const save = useMutation({
    mutationFn: async (v: StateFormValues) => {
      const body = bodyFromForm(v)
      return state
        ? unwrap(await admin.PUT('/states/{id}', { params: { path: { id: state.id } }, body: { ...body, version: state.version } }))
        : unwrap(await admin.POST('/states', { body }))
    },
    onSuccess: () => {
      void invalidate(qc)
      onClose()
      notifyOk('State saved')
    },
    onError: notifyErr,
  })
  const v = form.values
  const setWindow = (i: number, patch: Partial<StateFormValues['windows'][number]>) => form.setFieldValue('windows', v.windows.map((w, j) => (j === i ? { ...w, ...patch } : w)))
  const publicOff = limits ? !limits.public : false
  return (
    <Modal opened={opened} onClose={onClose} title={state ? `Edit ${state.name}` : 'Create state'} size="xl">
      <form onSubmit={form.onSubmit((x) => save.mutate(x))}>
        <Stack gap="sm">
          <Group grow align="flex-start">
            <TextInput label="Name" required disabled={state !== null} placeholder="car.driving" description="Dot-separated, up to 4 tokens" {...form.getInputProps('name')} />
            <TextInput label="Description" {...form.getInputProps('description')} />
          </Group>
          <TagsInput
            label="Subject filters"
            required
            description={`Up to ${maxFilters} filters inside evt.; press Enter after each`}
            placeholder="evt.car.ignition.>"
            {...form.getInputProps('filters')}
          />
          <Group grow align="flex-start">
            <Textarea label="Set when" description="Expression (bool); empty means true" autosize minRows={2} className="mono" placeholder={"type == 'car.ignition.on.v1'"} {...form.getInputProps('set')} />
            <Textarea label="Clear when" description="Expression (bool); clear wins over set" autosize minRows={2} className="mono" {...form.getInputProps('clear')} />
          </Group>
          <Textarea
            label="Value"
            description="Expression evaluated when set; empty means null. Variables include payload, subject, tokens, type, source, headers, time and window"
            autosize
            minRows={2}
            className="mono"
            placeholder="{driving: true}"
            {...form.getInputProps('value')}
          />
          <Group grow align="flex-start">
            <TextInput label="Initial value (JSON)" description="Reported while cleared" className="mono" {...form.getInputProps('initial')} />
            <NumberInput label="TTL (seconds)" description="0 = never; else 10 s to 30 d" min={0} {...form.getInputProps('ttl_seconds')} />
            <Select
              label="Backfill"
              description="Seeds the value from history"
              allowDeselect={false}
              data={[
                { value: 'last', label: 'Last matching event' },
                { value: 'replay', label: 'Replay a range' },
                { value: 'none', label: 'None' },
              ]}
              {...form.getInputProps('backfill')}
            />
            {v.backfill === 'replay' && <NumberInput label="Replay (seconds)" description="0 = longest window or 24 h" min={0} {...form.getInputProps('backfill_seconds')} />}
          </Group>
          <Stack gap={6}>
            <Group justify="space-between">
              <Text size="sm" fw={500}>
                Windows
              </Text>
              <Button
                size="xs"
                variant="subtle"
                leftSection={<IconPlus size={14} />}
                disabled={v.windows.length >= maxWindowsPerState}
                onClick={() => form.setFieldValue('windows', [...v.windows, { name: '', duration_seconds: 600, where: '', value: '', key: '' }])}
              >
                Add window
              </Button>
            </Group>
            {v.windows.length === 0 && (
              <Text size="xs" c="dimmed">
                Optional sliding aggregates (count, sum, distinct …) the expressions read by name, up to {maxWindowsPerState}.
              </Text>
            )}
            {v.windows.map((w, i) => (
              <Group key={i} gap={6} align="flex-start" wrap="nowrap">
                <TextInput w={120} aria-label={`Window ${i + 1} name`} placeholder="name" value={w.name} onChange={(e) => setWindow(i, { name: e.currentTarget.value })} error={form.errors[`windows.${i}.name`]} />
                <NumberInput w={120} aria-label={`Window ${i + 1} seconds`} placeholder="seconds" min={60} step={60} value={w.duration_seconds} onChange={(n) => setWindow(i, { duration_seconds: n === '' ? '' : Number(n) })} error={form.errors[`windows.${i}.duration_seconds`]} />
                <TextInput style={{ flex: 1 }} aria-label={`Window ${i + 1} where`} placeholder="where (bool)" className="mono" value={w.where} onChange={(e) => setWindow(i, { where: e.currentTarget.value })} />
                <TextInput style={{ flex: 1 }} aria-label={`Window ${i + 1} value`} placeholder="value (number)" className="mono" value={w.value} onChange={(e) => setWindow(i, { value: e.currentTarget.value })} />
                <TextInput style={{ flex: 1 }} aria-label={`Window ${i + 1} key`} placeholder="key (distinct)" className="mono" value={w.key} onChange={(e) => setWindow(i, { key: e.currentTarget.value })} />
                <ActionIcon mt={4} color="danger" aria-label={`Remove window ${i + 1}`} onClick={() => form.setFieldValue('windows', v.windows.filter((_, j) => j !== i))}>
                  <IconTrash size={14} />
                </ActionIcon>
              </Group>
            ))}
            {form.errors.windows && <Text size="xs" c="danger">{form.errors.windows}</Text>}
          </Stack>
          <Divider />
          <Group align="flex-start" grow>
            <Select
              label="Visibility"
              allowDeselect={false}
              description={publicOff ? 'Public needs PULSE_STATES_PUBLIC=true on the server' : 'Public states are readable without a token'}
              data={[
                { value: 'protected', label: 'Protected (token with a state grant)' },
                { value: 'public', label: 'Public', disabled: publicOff && state?.visibility !== 'public' },
              ]}
              {...form.getInputProps('visibility')}
            />
            <Stack gap={6} pt={4}>
              <Switch label="Public responses include timestamps" disabled={v.visibility !== 'public'} {...form.getInputProps('public_times', { type: 'checkbox' })} />
              <Switch label="Publish change events to EVENTS" description="evt.pulse.state.changed.<name>" {...form.getInputProps('change_events', { type: 'checkbox' })} />
              <Switch label="Enabled" {...form.getInputProps('enabled', { type: 'checkbox' })} />
            </Stack>
          </Group>
          <Warnings values={v} />
          <Divider />
          <TestPanel values={v} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={save.isPending}>
              {state ? 'Save' : 'Create'}
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  )
}

function Copy({ value, label }: { value: string; label: string }) {
  return (
    <CopyButton value={value}>
      {({ copied, copy }) => (
        <ActionIcon onClick={copy} aria-label={label} color={copied ? 'ok' : 'gray'}>
          {copied ? <IconCheck size={14} /> : <IconCopy size={14} />}
        </ActionIcon>
      )}
    </CopyButton>
  )
}

function Detail({ id, limits, onClose, onEdit }: { id: string | null; limits?: Limits; onClose: () => void; onEdit: (s: AdminState) => void }) {
  const detail = useStateDetail(id)
  const sys = useSystemInfo()
  const canEvents = useCan('events.read')
  const qc = useQueryClient()
  const s = detail.data
  const [resetting, setResetting] = useState(false)
  const [deleting, setDeleting] = useState(false)
  const reset = useMutation({
    mutationFn: async (sid: string) => unwrap(await admin.POST('/states/{id}/reset', { params: { path: { id: sid } } })),
    onSuccess: () => {
      setResetting(false)
      notifyOk('State reset')
      void invalidate(qc)
    },
    onError: notifyErr,
  })
  const backfill = useMutation({
    mutationFn: async (sid: string) => unwrap(await admin.POST('/states/{id}/backfill', { params: { path: { id: sid } } })),
    onSuccess: () => {
      notifyOk('Backfill started')
      void invalidate(qc)
    },
    onError: notifyErr,
  })
  const del = useMutation({
    mutationFn: async (st: AdminState) => check(await admin.DELETE('/states/{id}', { params: { path: { id: st.id }, query: { confirm: st.name } } })),
    onSuccess: () => {
      setDeleting(false)
      onClose()
      void invalidate(qc)
    },
    onError: notifyErr,
  })
  const cur = s?.current
  const curl = s ? readCurl(sys.data?.connect.public_url ?? '', s.name, s.visibility, limits?.public ?? false) : ''
  return (
    <Drawer opened={id !== null} onClose={onClose} position="right" size="xl" title={s ? `State · ${s.name}` : 'State'}>
      <ErrorAlert error={detail.error} />
      {s && cur && (
        <Tabs key={s.id} defaultValue="overview" keepMounted={false}>
          <Tabs.List mb="sm">
            <Tabs.Tab value="overview">Overview</Tabs.Tab>
            {canEvents && <Tabs.Tab value="history">History</Tabs.Tab>}
            <Tabs.Tab value="actions">Actions</Tabs.Tab>
          </Tabs.List>
          <Tabs.Panel value="history">
            <StateHistory id={s.id} changeEvents={s.change_events} />
          </Tabs.Panel>
          <Tabs.Panel value="actions">
            <StateActions stateId={s.id} stateName={s.name} />
          </Tabs.Panel>
          <Tabs.Panel value="overview">
            <Stack gap="sm" data-testid="state-detail">
              {s.description && <Text size="sm">{s.description}</Text>}
              <Group gap={6}>
                <Badge variant="light" color={statusColor(stateStatus(s))} data-testid="state-status">
                  {stateStatus(s)}
                </Badge>
                <Badge variant="light" color={visibilityTone(s.visibility)}>
                  {s.visibility}
                </Badge>
              </Group>
              <div>
                <Text size="xs" c="dimmed">
                  Current value
                </Text>
                <Text component="pre" ff="monospace" size="sm" m={0} p="xs" style={{ background: 'var(--mantine-color-default-hover)', borderRadius: 4, whiteSpace: 'pre-wrap' }} data-testid="state-value">
                  {JSON.stringify(cur.value ?? null, null, 2)}
                </Text>
              </div>
              <Table withRowBorders={false} fz="sm">
                <Table.Tbody>
                  <Table.Tr>
                    <Table.Td c="dimmed">Since</Table.Td>
                    <Table.Td>{cur.since ? `${formatTime(cur.since)} (${timeAgo(cur.since)})` : '—'}</Table.Td>
                  </Table.Tr>
                  <Table.Tr>
                    <Table.Td c="dimmed">Changed</Table.Td>
                    <Table.Td>{cur.changed_at ? formatTime(cur.changed_at) : '—'}</Table.Td>
                  </Table.Tr>
                  {cur.expires_at && (
                    <Table.Tr>
                      <Table.Td c="dimmed">Expires</Table.Td>
                      <Table.Td>{formatTime(cur.expires_at)}</Table.Td>
                    </Table.Tr>
                  )}
                  <Table.Tr>
                    <Table.Td c="dimmed">Events</Table.Td>
                    <Table.Td>
                      {formatNumber(cur.matched)} evaluated, {formatNumber(cur.errors)} errors
                    </Table.Td>
                  </Table.Tr>
                  <Table.Tr>
                    <Table.Td c="dimmed">Source event</Table.Td>
                    <Table.Td>
                      {cur.source_seq ? (
                        <Link to="/explorer" search={{ start_seq: cur.source_seq, dir: 'forward', limit: 1 }} data-testid="state-source">
                          #{cur.source_seq} {cur.source_subject}
                        </Link>
                      ) : (
                        '—'
                      )}
                    </Table.Td>
                  </Table.Tr>
                  {cur.backfill_note && (
                    <Table.Tr>
                      <Table.Td c="dimmed">Backfill</Table.Td>
                      <Table.Td>{cur.backfill_note}</Table.Td>
                    </Table.Tr>
                  )}
                </Table.Tbody>
              </Table>
              {cur.last_error && (
                <Alert color="danger" variant="light" title="Last error" data-testid="state-last-error">
                  <Text size="xs" ff="monospace">
                    {cur.last_error}
                  </Text>
                  {cur.last_error_at && <Text size="xs" c="dimmed">{timeAgo(cur.last_error_at)}</Text>}
                </Alert>
              )}
              {(s.window_status ?? []).length > 0 && (
                <div>
                  <Text size="sm" fw={500} mb={4}>
                    Windows
                  </Text>
                  <Table fz="xs" data-testid="state-windows">
                    <Table.Thead>
                      <Table.Tr>
                        <Table.Th>Name</Table.Th>
                        <Table.Th>Duration</Table.Th>
                        <Table.Th ta="right">Count</Table.Th>
                        <Table.Th ta="right">Sum</Table.Th>
                        <Table.Th ta="right">Min</Table.Th>
                        <Table.Th ta="right">Max</Table.Th>
                        <Table.Th ta="right">Avg</Table.Th>
                        <Table.Th ta="right">Distinct</Table.Th>
                        <Table.Th />
                      </Table.Tr>
                    </Table.Thead>
                    <Table.Tbody>
                      {(s.window_status ?? []).map((w) => (
                        <Table.Tr key={w.name}>
                          <Table.Td ff="monospace">{w.name}</Table.Td>
                          <Table.Td>{formatDuration(w.duration_seconds)}</Table.Td>
                          <Table.Td ta="right">{formatNumber(w.count)}</Table.Td>
                          <Table.Td ta="right">{w.sum}</Table.Td>
                          <Table.Td ta="right">{w.min ?? '—'}</Table.Td>
                          <Table.Td ta="right">{w.max ?? '—'}</Table.Td>
                          <Table.Td ta="right">{w.avg === null ? '—' : Number(w.avg.toFixed(3))}</Table.Td>
                          <Table.Td ta="right">{w.distinct}</Table.Td>
                          <Table.Td>
                            <Group gap={4} wrap="nowrap">
                              {w.partial && (
                                <Tooltip label={w.complete_from ? `Complete from ${formatTime(w.complete_from)}` : 'Not complete yet'}>
                                  <Badge size="xs" color="warn" variant="light">
                                    partial
                                  </Badge>
                                </Tooltip>
                              )}
                              {w.overflow > 0 && (
                                <Tooltip label={`${w.overflow} distinct keys evicted (cap reached)`}>
                                  <Badge size="xs" color="warn" variant="light">
                                    overflow
                                  </Badge>
                                </Tooltip>
                              )}
                              {!w.live && (
                                <Badge size="xs" color="info" variant="light">
                                  backfilling
                                </Badge>
                              )}
                            </Group>
                          </Table.Td>
                        </Table.Tr>
                      ))}
                    </Table.Tbody>
                  </Table>
                </div>
              )}
              <div>
                <Text size="xs" c="dimmed">
                  Read it with
                </Text>
                <Group gap={4} wrap="nowrap">
                  <Text size="xs" ff="monospace" style={{ wordBreak: 'break-all' }} data-testid="state-curl">
                    {curl}
                  </Text>
                  <Copy value={curl} label="Copy curl command" />
                </Group>
              </div>
              <Can perm="states.write">
                <Group>
                  <Button size="xs" variant="default" leftSection={<IconEdit size={14} />} onClick={() => onEdit(s)}>
                    Edit
                  </Button>
                  <Button size="xs" variant="default" leftSection={<IconRestore size={14} />} onClick={() => setResetting(true)}>
                    Reset
                  </Button>
                  <Button size="xs" variant="default" leftSection={<IconRefresh size={14} />} loading={backfill.isPending} onClick={() => backfill.mutate(s.id)}>
                    Backfill
                  </Button>
                  <Button size="xs" color="danger" variant="light" leftSection={<IconTrash size={14} />} onClick={() => setDeleting(true)}>
                    Delete
                  </Button>
                </Group>
              </Can>
              <ConfirmModal opened={resetting} onClose={() => setResetting(false)} title={`Reset ${s.name}`} confirmText={s.name} action="Reset" loading={reset.isPending} onConfirm={() => reset.mutate(s.id)}>
                <Text size="sm">Clears the state to its initial value now. The next matching event sets it again.</Text>
              </ConfirmModal>
              <ConfirmModal opened={deleting} onClose={() => setDeleting(false)} title={`Delete ${s.name}`} confirmText={s.name} loading={del.isPending} onConfirm={() => del.mutate(s)}>
                <Text size="sm">Readers of this state get 404. Change events already published stay in EVENTS.</Text>
              </ConfirmModal>
            </Stack>
          </Tabs.Panel>
        </Tabs>
      )}
    </Drawer>
  )
}

function States() {
  const states = useStates()
  const engine = useStatesEngine()
  const [search, setSearch] = useState('')
  const [detailId, setDetailId] = useState<string | null>(null)
  const [editing, setEditing] = useState<AdminState | null | 'new'>(null)
  const pages = states.data?.pages ?? []
  const limits = pages[0]?.limits
  const all = pages.flatMap((p) => p.states)
  // Search runs over the loaded pages: fetch the rest while a search is active.
  useEffect(() => {
    if (search && states.hasNextPage && !states.isFetchingNextPage) void states.fetchNextPage()
  }, [search, states.hasNextPage, states.isFetchingNextPage, states.data]) // eslint-disable-line react-hooks/exhaustive-deps
  const shown = all.filter((s) => s.name.includes(search.trim().toLowerCase()))
  return (
    <>
      <PageHeader
        title="States"
        description="Current values derived from events: set and cleared by rules, readable over HTTP."
        actions={
          <Group gap="sm" wrap="nowrap">
            <TextInput leftSection={<IconSearch size={14} />} placeholder="Search states" aria-label="Search states" value={search} onChange={(e) => setSearch(e.currentTarget.value)} w={220} />
            <Can perm="states.write">
              <Button leftSection={<IconPlus size={14} />} onClick={() => setEditing('new')} disabled={!!limits && limits.states >= limits.max_states}>
                New state
              </Button>
            </Can>
          </Group>
        }
      />
      <ErrorAlert error={states.error} />
      <ErrorAlert error={engine.error} title="States engine unavailable" />
      <HealthStrip label="States engine" items={engineStrip(engine.data, limits, all, engine.error)} />
      <Card p="xs">
        <Table.ScrollContainer minWidth={900}>
          <Table highlightOnHover data-testid="states-table">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>State</Table.Th>
                <Table.Th>Status</Table.Th>
                <Table.Th>Value</Table.Th>
                <Table.Th ta="right">Matched</Table.Th>
                <Table.Th>Changed</Table.Th>
                <Table.Th>Visibility</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {states.data && shown.length === 0 && (
                <Table.Tr>
                  <Table.Td colSpan={7}>
                    <EmptyState title={all.length === 0 ? 'No states yet.' : 'No state matches the search.'} py="md" />
                  </Table.Td>
                </Table.Tr>
              )}
              {shown.map((s) => {
                const status = stateStatus(s)
                return (
                  <Table.Tr key={s.id} style={{ cursor: 'pointer' }} onClick={() => setDetailId(s.id)}>
                    <Table.Td>
                      <Text component="a" role="button" tabIndex={0} size="sm" fw={500} className="mono" onKeyDown={(e) => e.key === 'Enter' && setDetailId(s.id)} aria-label={`Open ${s.name}`}>
                        {s.name}
                      </Text>
                      {s.filters.some(broadFilter) && (
                        <Tooltip label={s.filters.includes('evt.>') ? 'Matches every event' : 'Matches events of every domain'}>
                          <Badge size="xs" color="warn" ml={6} variant="light">
                            wide
                          </Badge>
                        </Tooltip>
                      )}
                    </Table.Td>
                    <Table.Td>
                      <Badge variant="light" color={statusColor(status)} data-testid="state-status">
                        {status}
                      </Badge>
                    </Table.Td>
                    <Table.Td className="mono" c={s.current.active ? undefined : 'dimmed'}>
                      {s.current.active || s.current.value !== null ? valueText(s.current.value) : '—'}
                    </Table.Td>
                    <Table.Td ta="right">{formatNumber(s.current.matched)}</Table.Td>
                    <Table.Td>{s.current.changed_at ? timeAgo(s.current.changed_at) : 'never'}</Table.Td>
                    <Table.Td>
                      <Badge variant="light" color={visibilityTone(s.visibility)}>
                        {s.visibility}
                      </Badge>
                    </Table.Td>
                    <Table.Td>
                      {s.current.errors > 0 && (
                        <Badge variant="light" color="warn" data-testid="state-errors">
                          {formatNumber(s.current.errors)} {s.current.errors === 1 ? 'error' : 'errors'}
                        </Badge>
                      )}
                    </Table.Td>
                  </Table.Tr>
                )
              })}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      </Card>
      {states.hasNextPage && !search && (
        <Group justify="center" mt="sm">
          <Button variant="default" size="xs" loading={states.isFetchingNextPage} onClick={() => void states.fetchNextPage()}>
            Load more
          </Button>
        </Group>
      )}
      <Detail id={detailId} limits={limits} onClose={() => setDetailId(null)} onEdit={(s) => setEditing(s)} />
      <StateForm state={editing === 'new' ? null : editing} opened={editing !== null} limits={limits} onClose={() => setEditing(null)} />
    </>
  )
}
