import type { Schemas } from '@/api/client'
import { formatBytes, formatNumber, timeAgo } from '@/lib/format'
import { expiryBadge } from '@/lib/certs'
import type { StatusTone } from '@/theme/tokens'

// Data mapping for the Overview: pure functions from API payloads to what the cards show, so the numbers are
// testable without rendering. Nothing here invents data: a value the API does not report is left out.

export const rangeKeys = ['1h', '24h', '7d', '30d', '1y'] as const
export type RangeKey = (typeof rangeKeys)[number]

export const rangeSeconds: Record<RangeKey, number> = { '1h': 3600, '24h': 86400, '7d': 7 * 86400, '30d': 30 * 86400, '1y': 365 * 86400 }
export const rangeLabel: Record<RangeKey, string> = { '1h': '1 h', '24h': '24 h', '7d': '7 d', '30d': '30 d', '1y': '1 y' }

/** The next longer range, whose series covers this range and the one before it (1y has none: no delta). */
export const longerRange: Record<RangeKey, RangeKey | undefined> = { '1h': '24h', '24h': '7d', '7d': '30d', '30d': '1y', '1y': undefined }

/** URL search value to range; anything unknown is the default. */
export function parseRange(v: unknown): RangeKey {
  return typeof v === 'string' && (rangeKeys as readonly string[]).includes(v) ? (v as RangeKey) : '24h'
}

const streamNameRe = /^[A-Za-z0-9_-]{1,64}$/

/** URL search value to stream name; anything the API would reject is the default. */
export function parseStream(v: unknown): string {
  return typeof v === 'string' && streamNameRe.test(v) ? v : 'EVENTS'
}

export interface HealthItem {
  key: string
  title: string
  tone: StatusTone
  value: string
  meta: string
  /** The page with more detail; a card without one is not a link. */
  to?: string
  /** A plain figure rather than a status: no dot. */
  plain?: boolean
}

/** Seconds as the largest one or two units: "12 d", "3 h 5 m". */
export function uptimeText(startISO: string | undefined, now = Date.now()): string {
  if (!startISO) return '—'
  const t = new Date(startISO).getTime()
  if (Number.isNaN(t) || t < 31536000000) return '—'
  let s = Math.max(0, Math.floor((now - t) / 1000))
  const d = Math.floor(s / 86400)
  s -= d * 86400
  const h = Math.floor(s / 3600)
  s -= h * 3600
  const m = Math.floor(s / 60)
  if (d > 0) return h > 0 && d < 10 ? `${d} d ${h} h` : `${d} d`
  if (h > 0) return `${h} h ${m} m`
  return `${m} m`
}

/** Time until a future instant: "in 9 h", "in 12 m"; "due" once passed. */
export function untilText(iso: string | undefined, now = Date.now()): string {
  if (!iso) return '—'
  const t = new Date(iso).getTime()
  if (Number.isNaN(t) || t < 31536000000) return '—'
  const s = Math.round((t - now) / 1000)
  if (s <= 0) return 'due'
  if (s < 3600) return `in ${Math.max(1, Math.round(s / 60))} m`
  if (s < 86400) return `in ${Math.round(s / 3600)} h`
  return `in ${Math.round(s / 86400)} d`
}

/** A card whose query failed: say so, with the reason, rather than stay on "Loading". */
function unavailable(base: Pick<HealthItem, 'key' | 'title' | 'to'>, error: unknown): HealthItem {
  const msg = error instanceof Error ? error.message : String(error)
  return { ...base, tone: 'danger', value: 'Unavailable', meta: msg.length > 80 ? `${msg.slice(0, 79)}…` : msg }
}

export function natsHealth(sys: Schemas['SystemInfo'] | undefined, now = Date.now(), error?: unknown): HealthItem {
  const base = { key: 'nats', title: 'NATS', to: '/system' }
  if (!sys) return error ? unavailable(base, error) : { ...base, tone: 'gray', value: 'Loading', meta: ' ' }
  if (!sys.nats.connected) return { ...base, tone: 'danger', value: 'Disconnected', meta: 'pulsed cannot reach NATS' }
  const up = sys.server?.start ? ` · up ${uptimeText(sys.server.start, now)}` : ''
  return { ...base, tone: sys.ready ? 'ok' : 'warn', value: `Connected · ${sys.nats.version}`, meta: `RTT ${sys.nats.rtt_ms.toFixed(1)} ms${up}` }
}

/** What the JetStream store really occupies on disk (compressed), not its uncompressed size. */
export function onDiskText(sys: Schemas['SystemInfo'] | undefined): string {
  const b = sys?.disk?.store_bytes
  return b === undefined ? '—' : formatBytes(b)
}

/** "<free> free of <size>": the filesystem holding the JetStream store. */
export function filesystemText(sys: Schemas['SystemInfo'] | undefined): string {
  const d = sys?.disk
  return d && d.fs_size_bytes > 0 ? `${formatBytes(d.fs_avail_bytes)} free of ${formatBytes(d.fs_size_bytes)}` : '—'
}

export function jetstreamHealth(sys: Schemas['SystemInfo'] | undefined, error?: unknown): HealthItem {
  const base = { key: 'jetstream', title: 'JetStream', to: '/system' }
  if (!sys && error) return unavailable(base, error)
  const js = sys?.jetstream
  if (!js) return { ...base, tone: 'gray', value: sys ? 'Not reported' : 'Loading', meta: ' ' }
  const max = js.config.max_storage
  const used = max > 0 ? js.storage / max : 0
  return {
    ...base,
    tone: used > 0.9 ? 'danger' : used > 0.8 ? 'warn' : 'ok',
    value: max > 0 ? `${formatBytes(js.storage)} of ${formatBytes(max)}` : formatBytes(js.storage),
    meta: `${formatNumber(js.streams)} streams · ${formatNumber(js.consumers)} consumers`,
  }
}

export function enginePulse(e: Schemas['StatesEngineHealth'] | undefined, error?: unknown): { tone: StatusTone; value: string; meta: string } {
  if (!e) {
    if (!error) return { tone: 'gray', value: 'Loading', meta: ' ' }
    const { tone, value, meta } = unavailable({ key: '', title: '' }, error)
    return { tone, value, meta }
  }
  const errors = e.eval_errors_total
  const meta = errors > 0 ? `${formatNumber(errors)} eval ${errors === 1 ? 'error' : 'errors'} since start` : `${formatNumber(e.evaluated_total)} events evaluated since start`
  if (!e.running) return { tone: 'danger', value: 'Stopped', meta }
  const lag = `lag ${formatNumber(e.lag_messages)}`
  if (!e.caught_up) return { tone: 'warn', value: `Catching up · ${lag}`, meta }
  return { tone: errors > 0 ? 'warn' : 'ok', value: `Running · ${lag}`, meta }
}

export function statesHealth(e: Schemas['StatesEngineHealth'] | undefined, error?: unknown): HealthItem {
  return { key: 'states', title: 'States engine', to: '/states', ...enginePulse(e, error) }
}

export function backupsHealth(b: Schemas['BackupsOverview'] | undefined, now = Date.now(), error?: unknown): HealthItem {
  const base = { key: 'backups', title: 'Backups', to: '/backups' }
  if (!b) return error ? unavailable(base, error) : { ...base, tone: 'gray', value: 'Loading', meta: ' ' }
  if (!b.enabled) return { ...base, tone: 'gray', value: 'Off', meta: 'no backup schedule' }
  const finished = b.records.filter((r) => r.status !== 'running')
  const last = finished.reduce<Schemas['BackupRecord'] | undefined>((a, r) => (!a || r.started_at > a.started_at ? r : a), undefined)
  const next = b.settings?.next_run ? `next ${untilText(b.settings.next_run, now)}` : ''
  if (!last) return { ...base, tone: 'warn', value: 'No backup yet', meta: next || ' ' }
  const size = formatBytes(last.logical_bytes)
  if (last.status === 'failed') return { ...base, tone: 'danger', value: 'Last backup failed', meta: [timeAgo(last.finished_at ?? last.started_at, now), next].filter(Boolean).join(' · ') }
  return {
    ...base,
    tone: last.verified ? 'ok' : 'warn',
    value: `${last.verified ? 'Verified' : 'Not verified'} ${timeAgo(last.finished_at ?? last.started_at, now)}`,
    meta: [next, size].filter(Boolean).join(' · '),
  }
}

export function certificatesHealth(c: Schemas['Certificates'] | undefined, error?: unknown): HealthItem {
  const base = { key: 'certs', title: 'Certificates', to: '/system' }
  if (!c) return error ? unavailable(base, error) : { ...base, tone: 'gray', value: 'Loading', meta: ' ' }
  const present = c.certificates.filter((x) => x.present)
  if (present.length === 0) return { ...base, tone: 'gray', value: 'None configured', meta: ' ' }
  const next = present.reduce((a, x) => (x.days_left < a.days_left ? x : a))
  const badge = expiryBadge(next)
  const tone: StatusTone = badge.color === 'danger' ? 'danger' : badge.color === 'warn' ? 'warn' : 'ok'
  const valid = present.filter((x) => x.days_left >= 0).length
  return {
    ...base,
    tone,
    value: `${valid} valid`,
    meta: next.days_left < 0 ? `${next.name} expired` : `next expiry in ${next.days_left} d`,
  }
}

export function alertsHealth(a: Schemas['AlertsOverview'] | undefined, now = Date.now(), error?: unknown): HealthItem {
  const base = { key: 'alerts', title: 'Alerts', to: '/alerts' }
  if (!a) return error ? unavailable(base, error) : { ...base, tone: 'gray', value: 'Loading', meta: ' ' }
  if (a.firing === 0) return { ...base, tone: 'ok', value: 'None firing', meta: `${a.rules.filter((r) => r.enabled).length} rules enabled` }
  const first = firingInstances(a).sort((x, y) => (x.at < y.at ? -1 : 1))[0]
  return { ...base, tone: 'danger', value: `${a.firing} firing`, meta: first ? `${first.rule} · ${timeAgo(first.at, now).replace(' ago', '')}` : ' ' }
}

export interface FiringInstance {
  rule: string
  summary: string
  at: string
  /** The instance's key: a rule can have several firing instances. */
  key: string
}

export function firingInstances(a: Schemas['AlertsOverview'] | undefined): FiringInstance[] {
  const out: FiringInstance[] = []
  for (const r of a?.rules ?? []) {
    for (const i of r.instances ?? []) if (i.state === 'firing') out.push({ rule: r.name, summary: i.summary, at: i.fired_at ?? i.since, key: i.key })
  }
  return out
}

/** Change of a total against the previous period; undefined when there is nothing to compare with. */
export function periodDelta(current: number, previous: number): { pct: number; dir: 'up' | 'down' | 'flat' } | undefined {
  if (previous <= 0) return undefined
  const pct = Math.round(((current - previous) / previous) * 100)
  return { pct: Math.abs(pct), dir: pct > 0 ? 'up' : pct < 0 ? 'down' : 'flat' }
}

/**
 * Totals of the last `span` seconds and of the `span` before it, from a series set that covers both (the next longer
 * range). Points are bucket starts; the set's "to" is the end of the newest bucket, which is still filling: the periods
 * end at the last complete bucket, so the current one is compared like for like with the previous one.
 */
export function periodTotals(set: Schemas['SeriesSet'] | undefined, span: number): { current: number; previous: number } | undefined {
  if (!set) return undefined
  let current = 0
  let previous = 0
  const end = set.to - Math.max(0, set.step) // the bucket in progress starts here
  const from = end - 2 * span
  if (set.from > from) return undefined // the data does not reach back far enough
  for (const s of set.series) {
    for (const p of s.points) {
      if (p.t >= end - span && p.t < end) current += p.msgs
      else if (p.t >= from && p.t < end - span) previous += p.msgs
    }
  }
  return { current, previous }
}

/**
 * The "Events" KPI of a range: the last period's total and its change against the one before. The longest range has
 * no longer series to compare with, so it shows its whole series and no delta.
 */
export function eventsKpi(range: RangeKey, set: Schemas['SeriesSet'] | undefined): { value?: number; delta?: ReturnType<typeof periodDelta>; compared: boolean } {
  if (!longerRange[range]) return { value: seriesTotal(set), compared: false }
  const totals = periodTotals(set, rangeSeconds[range])
  return { value: totals?.current, delta: totals ? periodDelta(totals.current, totals.previous) : undefined, compared: !!totals }
}

/** Sum of every point of a series set. */
export function seriesTotal(set: Schemas['SeriesSet'] | undefined, measure: 'msgs' | 'bytes' = 'msgs'): number | undefined {
  return set?.series.reduce((n, s) => n + s.points.reduce((m, p) => m + p[measure], 0), 0)
}

/** The busiest bucket of a per-minute series, as a rate per minute and its start (unix seconds). */
export function peakRate(set: Schemas['SeriesSet'] | undefined): { perMin: number; at: number } | undefined {
  if (!set || set.step <= 0) return undefined
  let best: { perMin: number; at: number } | undefined
  for (const s of set.series) {
    for (const p of s.points) {
      if (p.msgs > 0 && (!best || p.msgs > best.perMin)) best = { perMin: p.msgs, at: p.t }
    }
  }
  return best && { perMin: Math.round((best.perMin * 60) / set.step), at: best.at }
}

/** Share of a stream's size limit in use, 0..100; undefined when the stream has no byte limit. */
export function fillPercent(bytes: number, maxBytes: number): number | undefined {
  if (!(maxBytes > 0)) return undefined
  return Math.min(100, Math.max(0, (bytes / maxBytes) * 100))
}

/** "v0.2.2 (1a2b3c4)": the pulsed build, with its commit unless the version already carries it (git describe). */
export function pulsedVersionText(s: { version: string; commit?: string } | undefined): string {
  if (!s?.version) return '—'
  return s.commit && !s.version.includes(s.commit) ? `${s.version} (${s.commit})` : s.version
}

/** "Standalone", "Cluster nats-1" and so on, from the server stats. */
export function natsMode(s: Schemas['ServerStats'] | undefined): string {
  if (!s) return '—'
  if (s.cluster) return `Cluster${s.cluster.name ? ` ${s.cluster.name}` : ''}`
  if (s.routes > 0) return 'Clustered routes'
  if (s.leafnodes > 0 || s.leaf) return 'Standalone with leaf nodes'
  return 'Standalone (no cluster)'
}

/** What the client listener's TLS setting means: required (with or without client certificates) or optional. */
export function tlsText(s: Schemas['ServerStats'] | undefined): { tone: StatusTone; label: string } {
  if (!s) return { tone: 'gray', label: '—' }
  if (s.tls_required) return { tone: 'ok', label: s.tls_verify ? 'required · client certificates' : 'required' }
  return { tone: 'warn', label: 'not required' }
}

export type AttentionKind = 'firing' | 'state' | 'webhook' | 'ban'

export interface AttentionItem {
  kind: AttentionKind
  /** Mono name (rule, state, webhook, network). */
  subject: string
  text: string
  at: string
  to: string
  /** Unique within the list (a rule can fire for several instances). */
  id: string
}

/** The things that need a look, newest first, from what the other pages already load. */
export function needsAttention(
  src: {
    alerts?: Schemas['AlertsOverview']
    states?: Schemas['AdminState'][]
    hooks?: Schemas['Hook'][]
    bans?: Schemas['Ban'][]
  },
  limit = 6,
): AttentionItem[] {
  const out: AttentionItem[] = []
  for (const f of firingInstances(src.alerts)) out.push({ kind: 'firing', subject: f.rule, text: f.summary, at: f.at, to: '/alerts', id: `firing:${f.rule}:${f.key}` })
  for (const s of src.states ?? []) {
    const n = s.current.errors
    if (n > 0) out.push({ kind: 'state', subject: s.name, text: `${formatNumber(n)} eval ${n === 1 ? 'error' : 'errors'}`, at: s.current.last_error_at ?? s.updated_at, to: '/states', id: `state:${s.name}` })
  }
  for (const h of src.hooks ?? []) {
    if (h.last?.outcome === 'dead') out.push({ kind: 'webhook', subject: h.name, text: 'last delivery failed for good', at: h.last.time, to: '/webhooks', id: `webhook:${h.name}` })
    else if (h.paused && h.pending > 0) out.push({ kind: 'webhook', subject: h.name, text: `paused, ${formatNumber(h.pending)} waiting`, at: h.updated_at, to: '/webhooks', id: `webhook:${h.name}` })
  }
  for (const b of src.bans ?? []) out.push({ kind: 'ban', subject: b.network, text: b.reason, at: b.created_at, to: '/security', id: `ban:${b.network}` })
  return out.sort((a, b) => (a.at < b.at ? 1 : a.at > b.at ? -1 : 0)).slice(0, limit)
}

export const attentionTone: Record<AttentionKind, StatusTone> = { firing: 'danger', state: 'warn', webhook: 'warn', ban: 'gray' }
