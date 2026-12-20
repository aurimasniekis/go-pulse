import { Alert, Badge, Card, Group, SegmentedControl, Select, SimpleGrid, Stack, Table, Text } from '@mantine/core'
import { IconAlertTriangle, IconCircleCheck } from '@tabler/icons-react'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { useMemo, useState } from 'react'
import { useCan } from '@/api/auth'
import {
  useAlerts, useBackups, useCertificates, useOutboundHooks, useOverview, useSecurity, useStates, useStatesEngine, useStreams, useSystemInfo, useThroughput,
} from '@/api/queries'
import { CardHeader } from '@/components/CardHeader'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { HealthStrip } from '@/components/HealthStrip'
import { Delta, Kpi } from '@/components/Kpi'
import { KeyValueList } from '@/components/KeyValueList'
import { PageHeader } from '@/components/PageHeader'
import { RankList } from '@/components/RankList'
import { ThroughputChart } from '@/components/ThroughputChart'
import { formatBytes, formatNumber, formatTime, timeAgo } from '@/lib/format'
import {
  alertsHealth, attentionTone, backupsHealth, certificatesHealth, eventsKpi, fillPercent, jetstreamHealth, longerRange, natsHealth, natsMode, needsAttention, pulsedVersionText, onDiskText, filesystemText, parseRange,
  parseStream, peakRate, rangeLabel, rangeKeys, statesHealth, tlsText, type HealthItem, type RangeKey,
} from '@/lib/overview'

interface OverviewSearch {
  stream: string
  range: RangeKey
}

export const Route = createFileRoute('/')({
  // The stream and the range live in the URL, so a view can be shared and survives a reload.
  validateSearch: (s: Record<string, unknown>): OverviewSearch => ({ stream: parseStream(s.stream), range: parseRange(s.range) }),
  component: Overview,
})

/** Horizon text: needs at least a day of rollups to mean anything; very long horizons are capped. */
function horizonText(days: number | undefined, sampleDays: number | undefined): string {
  if (!days || !sampleDays || sampleDays < 1) return '—'
  if (days > 3650) return '> 10 years'
  if (days >= 548) return `${(days / 365).toFixed(1)} years`
  if (days >= 90) return `${(days / 30.4).toFixed(1)} months`
  return `${formatNumber(Math.round(days))} days`
}

type RankDim = 'domains' | 'types' | 'subjects'

function Overview() {
  const { stream, range } = Route.useSearch()
  const navigate = useNavigate({ from: '/' })
  const setSearch = (patch: Partial<OverviewSearch>) => void navigate({ search: (prev) => ({ ...prev, ...patch }), replace: true })
  const canStates = useCan('states.read')
  const canBackups = useCan('backups.read')
  const canSystem = useCan('system.read')
  const canAlerts = useCan('alerts.read')
  const canSecurity = useCan('security.read')
  const canHooks = useCan('webhooks.read')

  const { data: o, error } = useOverview(stream)
  const streams = useStreams()
  const sys = useSystemInfo()
  const engine = useStatesEngine(canStates)
  const backups = useBackups(canBackups)
  const certs = useCertificates(canSystem)
  const alerts = useAlerts(canAlerts)
  const security = useSecurity(canSecurity)
  const hooks = useOutboundHooks(canHooks)
  const states = useStates(canStates)
  // The longer range's series holds this range and the one before it: the events KPI and its delta come from it.
  const longer = longerRange[range]
  const periods = useThroughput(stream, longer ?? range, 'total', true)
  const lastHour = useThroughput(stream, '1h', 'total')
  const [rank, setRank] = useState<RankDim>('domains')

  const f = o?.forecast
  const settled = !!f && f.sample_days >= 1
  const used = f ? fillPercent(f.current_bytes, f.max_bytes) : undefined
  const events = useMemo(() => eventsKpi(range, periods.data), [periods.data, range])
  const peak = useMemo(() => peakRate(lastHour.data), [lastHour.data])
  const server = sys.data?.server

  const health = useMemo(() => {
    const items: HealthItem[] = [natsHealth(sys.data, Date.now(), sys.error), jetstreamHealth(sys.data, sys.error)]
    if (canStates) items.push(statesHealth(engine.data, engine.error))
    if (canBackups) items.push(backupsHealth(backups.data, Date.now(), backups.error))
    if (canSystem) items.push(certificatesHealth(certs.data, certs.error))
    if (canAlerts) items.push(alertsHealth(alerts.data, Date.now(), alerts.error))
    return items
  }, [sys.data, sys.error, engine.data, engine.error, backups.data, backups.error, certs.data, certs.error, alerts.data, alerts.error, canStates, canBackups, canSystem, canAlerts])

  const attention = useMemo(
    () =>
      needsAttention({
        alerts: alerts.data,
        states: states.data?.pages.flatMap((p) => p.states),
        hooks: hooks.data,
        bans: security.data?.active,
      }),
    [alerts.data, states.data, hooks.data, security.data],
  )
  const attentionLoaded = (!canAlerts || !!alerts.data) && (!canStates || !!states.data) && (!canHooks || !!hooks.data) && (!canSecurity || !!security.data)

  const streamOptions = useMemo(() => {
    const names = (streams.data ?? []).filter((s) => s.kind === 'stream').map((s) => s.name)
    if (!names.includes(stream)) names.unshift(stream)
    return names
  }, [streams.data, stream])

  const ranks: Record<RankDim, { title: string; items: NonNullable<typeof o>['top_prefixes_24h']; pick: (k: string) => void }> = {
    domains: { title: 'Top domains · 24 h', items: o?.top_prefixes_24h ?? [], pick: (k) => void navigate({ to: '/explorer', search: { stream, subject: [`${k}.>`] } }) },
    types: { title: 'Top types · 24 h', items: o?.top_types_24h ?? [], pick: (k) => void navigate({ to: '/explorer', search: { stream, type: k } }) },
    subjects: { title: 'Top subjects · 7 d', items: o?.top_subjects_7d ?? [], pick: (k) => void navigate({ to: '/explorer', search: { stream, subject: [k, `${k}.>`] } }) },
  }
  const shown = ranks[rank]

  return (
    <>
      <PageHeader
        title="Overview"
        description={`Health of this Pulse server and traffic in the selected stream.${sys.data ? ` · pulsed ${pulsedVersionText(sys.data)}` : ''}`}
        actions={
          <Group gap="sm" wrap="wrap" justify="flex-end">
            <Select
              aria-label="Stream"
              data-testid="stream-select"
              leftSection={<Text size="xs" c="dimmed" fw={600}>Stream</Text>}
              leftSectionWidth={62}
              w={190}
              allowDeselect={false}
              data={streamOptions}
              value={stream}
              onChange={(v) => v && setSearch({ stream: v })}
            />
            <SegmentedControl aria-label="Range" data-testid="range-select" value={range} onChange={(v) => setSearch({ range: v as RangeKey })} data={[...rangeKeys]} />
            <Group gap={6} wrap="nowrap" data-testid="live-indicator">
              <span className="pulse-dot" data-tone="ok" aria-hidden />
              <Text size="xs" c="dimmed">
                Live · every 15 s
              </Text>
            </Group>
          </Group>
        }
      />
      <ErrorAlert error={error} />
      <HealthStrip items={health} />
      {f?.discarding_old && (
        <Alert color="warn" icon={<IconAlertTriangle size={16} />} mb="sm" title="The stream is full">
          {stream} reached its size limit and is dropping its oldest events to make room. Raise its size limit or free disk to keep more history.
        </Alert>
      )}
      <Stack gap="md">
        <SimpleGrid cols={{ base: 2, md: 3, xl: 6 }} spacing="md">
          <Kpi label="Stored events" value={formatNumber(o?.msgs)} sub={o?.msgs ? `oldest ${timeAgo(o.first_time)}` : o ? 'empty' : undefined} testId="kpi-events" />
          <Kpi
            label={`Events · ${rangeLabel[range]}`}
            value={formatNumber(events.value)}
            sub={
              periods.error && !periods.data ? (
                <Text span size="xs" c="danger">
                  Unavailable: {periods.error.message}
                </Text>
              ) : events.compared || !longer ? (
                <Delta delta={events.delta} label={`vs previous ${rangeLabel[range]}`} />
              ) : o ? (
                formatBytes(o.last_24h.bytes)
              ) : undefined
            }
            testId="kpi-24h"
          />
          <Kpi
            label="Rate · last hour"
            value={o ? `${formatNumber(Math.round(o.last_1h.msgs / 60))}/min` : '—'}
            sub={lastHour.error && !lastHour.data ? 'peak unavailable' : peak ? `peak ${formatNumber(peak.perMin)}/min at ${formatTime(new Date(peak.at * 1000).toISOString()).slice(11, 16)}` : o ? `${formatNumber(o.last_1h.msgs)} events` : undefined}
          />
          <Kpi
            label="Stream size"
            value={formatBytes(o?.bytes)}
            sub={f && f.max_bytes > 0 ? `${(used ?? 0).toFixed(0)}% of ${formatBytes(f.max_bytes)}` : o ? 'no size limit' : undefined}
            bar={used === undefined ? undefined : { percent: used, tip: `${used.toFixed(1)}% used` }}
          />
          <Kpi
            label="Retention horizon"
            value={horizonText(f?.horizon_days, f?.sample_days)}
            sub={
              f?.discarding_old
                ? 'discarding oldest events'
                : !settled
                  ? 'needs a day of traffic'
                  : f?.full_at
                    ? `full around ${new Date(f.full_at).toLocaleDateString(undefined, { day: 'numeric', month: 'short', year: 'numeric' })}`
                    : 'no traffic'
            }
            testId="kpi-horizon"
          />
          <Kpi
            label="Connections"
            value={server ? formatNumber(server.connections) : '—'}
            sub={
              server ? (
                <>
                  {formatNumber(server.subscriptions)} subscriptions ·{' '}
                  {server.slow_consumers > 0 ? (
                    <Link to="/system" hash="slow-consumers" className="pulse-link">
                      {formatNumber(server.slow_consumers)} slow
                    </Link>
                  ) : (
                    '0 slow'
                  )}
                </>
              ) : undefined
            }
            testId="kpi-connections"
          />
        </SimpleGrid>

        <Card>
          <CardHeader title={`Throughput · ${stream} · ${rangeLabel[range]}`} />
          <ThroughputChart stream={stream} range={range} onRangeChange={(r) => setSearch({ range: r })} />
        </Card>

        <div className="pulse-row2">
          <Card>
            <CardHeader title="Streams" />
            <Table.ScrollContainer minWidth={520}>
              <Table data-testid="overview-streams" verticalSpacing={6}>
                <Table.Thead>
                  <Table.Tr>
                    <Table.Th>Stream</Table.Th>
                    <Table.Th ta="right">Messages</Table.Th>
                    <Table.Th ta="right">Size</Table.Th>
                    <Table.Th w={110}>Fill</Table.Th>
                    <Table.Th>Oldest</Table.Th>
                    <Table.Th ta="right">Consumers</Table.Th>
                  </Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {(streams.data ?? []).map((s) => {
                    const pct = fillPercent(s.state.bytes, s.max_bytes)
                    return (
                      <Table.Tr key={s.name}>
                        <Table.Td>
                          <Link to="/streams/$name" params={{ name: s.name }} className="mono pulse-link">
                            {s.name}
                          </Link>
                          {s.managed && (
                            <Badge size="xs" variant="light" color="indigo" ml={6}>
                              managed
                            </Badge>
                          )}
                        </Table.Td>
                        <Table.Td ta="right" className="pulse-nowrap">{formatNumber(s.state.msgs)}</Table.Td>
                        <Table.Td ta="right" className="pulse-nowrap">{formatBytes(s.state.bytes)}</Table.Td>
                        <Table.Td>
                          {pct === undefined ? (
                            <Text size="xs" c="dimmed">
                              no limit
                            </Text>
                          ) : (
                            <FillBar value={pct} />
                          )}
                        </Table.Td>
                        <Table.Td className="pulse-nowrap">{s.state.msgs > 0 ? timeAgo(s.state.first_time) : '—'}</Table.Td>
                        <Table.Td ta="right">{formatNumber(s.state.consumers)}</Table.Td>
                      </Table.Tr>
                    )
                  })}
                </Table.Tbody>
              </Table>
            </Table.ScrollContainer>
          </Card>
          <Card>
            <CardHeader title="Server" />
            <KeyValueList
              testId="nats-card"
              rows={[
                { label: 'pulsed', value: sys.data ? pulsedVersionText(sys.data) : '—', mono: true },
                { label: 'NATS', value: sys.data ? `${sys.data.nats.server_name} · ${sys.data.nats.version}` : '—', mono: true },
                { label: 'Mode', value: natsMode(server) + (server?.jetstream_domain ? ` · domain ${server.jetstream_domain}` : '') },
                { label: 'Leaf nodes / routes', value: server ? `${server.leafnodes} / ${server.routes}` : '—' },
                { label: 'Client TLS', value: server ? <Badge variant="light" color={tlsText(server).tone}>{tlsText(server).label}</Badge> : '—' },
                { label: 'Connections', value: server ? `${formatNumber(server.connections)}${server.max_connections > 0 ? ` of ${formatNumber(server.max_connections)} max` : ''}` : '—' },
                { label: 'Max payload', value: server ? formatBytes(server.max_payload, 0) : '—' },
                { label: 'Memory / CPU', value: server ? `${formatBytes(server.mem_bytes, 0)} · ${server.cpu_percent.toFixed(1)}%` : '—' },
                {
                  label: 'Slow consumers',
                  value: server ? (
                    server.slow_consumers > 0 ? (
                      <Link to="/system" hash="slow-consumers" data-testid="slow-link">
                        <Badge variant="light" color="warn" style={{ cursor: 'pointer' }}>{formatNumber(server.slow_consumers)} since start · who?</Badge>
                      </Link>
                    ) : (
                      <Badge variant="light" color="gray">none</Badge>
                    )
                  ) : '—',
                },
                { label: 'JetStream API errors', value: sys.data?.jetstream ? `${formatNumber(sys.data.jetstream.api.errors)} of ${formatNumber(sys.data.jetstream.api.total)}` : '—' },
              ]}
            />
          </Card>
        </div>

        <SimpleGrid cols={{ base: 1, lg: 3 }} spacing="md">
          <Card>
            <CardHeader title="Storage & retention" />
            <KeyValueList
              testId="storage-card"
              rows={[
                { label: 'Average per day', value: f ? formatBytes(f.avg_daily_bytes) : '—' },
                { label: 'EVENTS limit', hint: 'Forecast rows (average per day, holds about, reaches limit) count uncompressed bytes, like the limit; the store on disk is smaller.', value: f ? (f.max_bytes > 0 ? formatBytes(f.max_bytes) : 'none') : '—' },
                { label: 'Holds about', value: horizonText(f?.horizon_days, f?.sample_days) },
                { label: 'Reaches limit', value: settled && f?.full_at ? new Date(f.full_at).toLocaleDateString(undefined, { day: 'numeric', month: 'short', year: 'numeric' }) : '—' },
                { label: 'Subject index', value: o ? `${formatNumber(o.index.indexed)} of ${formatNumber(o.index.cap)}${o.index.dropped ? ` · ${formatNumber(o.index.dropped)} over cap` : ''}` : '—' },
                {
                  label: 'JetStream data (uncompressed)',
                  value: sys.data?.jetstream
                    ? `${formatBytes(sys.data.jetstream.storage)}${sys.data.jetstream.config.max_storage > 0 ? ` of ${formatBytes(sys.data.jetstream.config.max_storage)} limit` : ''}`
                    : '—',
                },
                { label: 'On disk (compressed)', value: onDiskText(sys.data) },
                { label: 'Filesystem', value: filesystemText(sys.data) },
              ]}
            />
          </Card>
          <Card>
            <CardHeader
              title={shown.title}
              actions={
                <SegmentedControl
                  size="xs"
                  aria-label="Rank by"
                  value={rank}
                  onChange={(v) => setRank(v as RankDim)}
                  data={[
                    { label: 'Domains', value: 'domains' },
                    { label: 'Types', value: 'types' },
                    { label: 'Subjects', value: 'subjects' },
                  ]}
                />
              }
            />
            <RankList items={shown.items} onPick={shown.pick} testId="top-domains" />
          </Card>
          <Card>
            <CardHeader title="Needs attention" />
            {attention.length === 0 ? (
              attentionLoaded ? (
                <EmptyState icon={IconCircleCheck} title="Nothing needs attention" py="md" data-testid="attention-empty" />
              ) : (
                <Text size="sm" c="dimmed">
                  Loading
                </Text>
              )
            ) : (
              <div data-testid="attention-list">
                {attention.map((a) => (
                  <Link key={a.id} to={a.to} className="pulse-attn">
                    <Badge variant="light" color={attentionTone[a.kind]} w={72}>
                      {a.kind === 'firing' ? 'firing' : a.kind}
                    </Badge>
                    <Text size="sm" style={{ flex: 1, minWidth: 0 }} truncate>
                      <Text span ff="monospace" size="sm">
                        {a.subject}
                      </Text>{' '}
                      {a.text}
                    </Text>
                    <Text size="xs" c="dimmed">
                      {timeAgo(a.at).replace(' ago', '')}
                    </Text>
                  </Link>
                ))}
              </div>
            )}
          </Card>
        </SimpleGrid>
      </Stack>
    </>
  )
}

/** A thin fill bar that turns warn near the limit. */
function FillBar({ value }: { value: number }) {
  return (
    <div role="progressbar" aria-valuenow={Math.round(value)} aria-valuemin={0} aria-valuemax={100} aria-label={`${value.toFixed(0)}% full`} style={{ height: 6, borderRadius: 3, background: 'var(--pulse-bg-hover)' }}>
      <div style={{ width: `${Math.max(1, value)}%`, height: '100%', borderRadius: 3, background: value > 85 ? 'var(--mantine-color-warn-text)' : 'var(--pulse-accent)' }} />
    </div>
  )
}
