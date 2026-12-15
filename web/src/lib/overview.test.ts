import { describe, expect, it } from 'vitest'
import type { Schemas } from '@/api/client'
import {
  pulsedVersionText, alertsHealth, backupsHealth, certificatesHealth, fillPercent, jetstreamHealth, natsHealth, filesystemText, onDiskText, natsMode, needsAttention, parseRange, parseStream, peakRate,
  eventsKpi, periodDelta, periodTotals, statesHealth, tlsText, untilText, uptimeText,
} from './overview'

const NOW = Date.parse('2026-12-10T12:00:00Z')
const iso = (minAgo: number) => new Date(NOW - minAgo * 60_000).toISOString()

describe('URL search values', () => {
  it('falls back to the defaults for anything unknown', () => {
    expect(parseRange('7d')).toBe('7d')
    expect(parseRange('2d')).toBe('24h')
    expect(parseRange(undefined)).toBe('24h')
    expect(parseStream('KV_presence')).toBe('KV_presence')
    expect(parseStream('a b')).toBe('EVENTS')
    expect(parseStream(5)).toBe('EVENTS')
  })
})

describe('time text', () => {
  it('formats uptime and the time until an instant', () => {
    expect(uptimeText(iso(12 * 1440 + 180), NOW)).toBe('12 d')
    expect(uptimeText(iso(3 * 1440 + 180), NOW)).toBe('3 d 3 h')
    expect(uptimeText(iso(125), NOW)).toBe('2 h 5 m')
    expect(uptimeText(undefined, NOW)).toBe('—')
    expect(untilText(iso(-540), NOW)).toBe('in 9 h')
    expect(untilText(iso(-12), NOW)).toBe('in 12 m')
    expect(untilText(iso(5), NOW)).toBe('due')
  })
})

describe('periods', () => {
  const set = (points: [number, number][]): Schemas['SeriesSet'] => ({
    dim: 'total', from: 0, to: 7200, range: '7d', step: 3600,
    series: [{ key: '', points: points.map(([t, msgs]) => ({ t, msgs, bytes: msgs * 10 })) }],
  })
  // Buckets of 3600 s ending at 3 * 3600; the one starting at 2 * 3600 is still in progress.
  const wide = (points: [number, number][]): Schemas['SeriesSet'] => ({ ...set(points), from: 0, to: 4 * 3600 })
  it('splits a series into the last span and the one before, leaving out the bucket in progress', () => {
    expect(periodTotals(wide([[0, 5], [3600, 7], [7200, 9], [10800, 1]]), 3600)).toEqual({ current: 9, previous: 7 })
  })
  it('has no totals when the series does not reach back two spans', () => {
    expect(periodTotals({ ...set([[3600, 7]]), from: 3600, to: 3 * 3600 }, 3600)).toBeUndefined()
    expect(periodTotals(undefined, 3600)).toBeUndefined()
  })
  it('events KPI: the last period and its change; the longest range has no comparison', () => {
    const day = (n: number) => n * 86400
    const days: Schemas['SeriesSet'] = { dim: 'total', from: 0, to: day(61), range: '1y', step: 86400, series: [{ key: '', points: Array.from({ length: 61 }, (_, i) => ({ t: day(i), msgs: i < 30 ? 1 : 2, bytes: 0 })) }] }
    // current = days 30..59 (2 each), previous = days 0..29 (1 each); day 60 is in progress
    expect(eventsKpi('30d', days)).toMatchObject({ value: 60, compared: true, delta: { pct: 100, dir: 'up' } })
    // 1y: the whole series, never the 24 h figure, and nothing to compare with
    const year = eventsKpi('1y', days)
    expect(year).toMatchObject({ value: 30 + 31 * 2, compared: false })
    expect(year.delta).toBeUndefined()
    expect(eventsKpi('1y', undefined).value).toBeUndefined()
  })
  it('computes the change against the previous period', () => {
    expect(periodDelta(106, 100)).toEqual({ pct: 6, dir: 'up' })
    expect(periodDelta(50, 100)).toEqual({ pct: 50, dir: 'down' })
    expect(periodDelta(100, 100)).toEqual({ pct: 0, dir: 'flat' })
    expect(periodDelta(10, 0)).toBeUndefined()
  })
  it('finds the peak per-minute rate', () => {
    expect(peakRate(set([[0, 5], [60, 120], [120, 7]]))).toEqual({ perMin: 120 * 60 / 3600, at: 60 })
    expect(peakRate({ ...set([]), step: 60 })).toBeUndefined()
    expect(peakRate({ ...set([[60, 164]]), step: 60 })).toEqual({ perMin: 164, at: 60 })
  })
  it('computes how full a stream is', () => {
    expect(fillPercent(512, 1024)).toBe(50)
    expect(fillPercent(2048, 1024)).toBe(100)
    expect(fillPercent(5, 0)).toBeUndefined()
    expect(fillPercent(5, -1)).toBeUndefined()
  })
})

const sys = (over: Partial<Schemas['SystemInfo']> = {}): Schemas['SystemInfo'] =>
  ({
    ready: true,
    nats: { connected: true, rtt_ms: 0.4, server_name: 'nats-1', version: '2.15.3' },
    jetstream: { storage: 5 * 1024 ** 3, streams: 6, consumers: 14, config: { max_storage: 50 * 1024 ** 3 } },
    server: { start: iso(12 * 1440) },
    ...over,
  }) as Schemas['SystemInfo']

describe('health cards', () => {
  it('NATS: connected, not ready and down', () => {
    expect(natsHealth(sys(), NOW)).toMatchObject({ tone: 'ok', value: 'Connected · 2.15.3', meta: 'RTT 0.4 ms · up 12 d' })
    expect(natsHealth(sys({ ready: false }), NOW).tone).toBe('warn')
    expect(natsHealth(sys({ nats: { connected: false, rtt_ms: 0, server_name: '', version: '' } }), NOW).tone).toBe('danger')
    expect(natsHealth(undefined).tone).toBe('gray')
  })
  it('JetStream: usage against the storage limit', () => {
    expect(jetstreamHealth(sys())).toMatchObject({ tone: 'ok', value: '5.0 GiB of 50.0 GiB', meta: '6 streams · 14 consumers' })
    const full = sys({ jetstream: { storage: 46 * 1024 ** 3, streams: 1, consumers: 0, config: { max_storage: 50 * 1024 ** 3 } } as Schemas['Jsz'] })
    expect(jetstreamHealth(full).tone).toBe('danger')
    const none = sys({ jetstream: undefined })
    expect(jetstreamHealth(none).value).toBe('Not reported')
  })
  it('On disk: compressed store bytes against the filesystem', () => {
    const disk = { store_bytes: 3 * 1024 ** 3, fs_size_bytes: 100 * 1024 ** 3, fs_avail_bytes: 60 * 1024 ** 3 }
    expect(onDiskText(sys({ disk }))).toBe('3.0 GiB')
    expect(filesystemText(sys({ disk }))).toBe('60.0 GiB free of 100.0 GiB')
    expect(filesystemText(sys({ disk: { ...disk, fs_size_bytes: 0, fs_avail_bytes: 0 } }))).toBe('—')
    expect(onDiskText(sys())).toBe('—')
    // The walk failed: the size is absent, the filesystem figures stay.
    const { store_bytes: _omit, ...noStore } = disk
    expect(onDiskText(sys({ disk: noStore }))).toBe('—')
    expect(filesystemText(sys({ disk: noStore }))).toBe('60.0 GiB free of 100.0 GiB')
    expect(filesystemText(sys())).toBe('—')
  })
  const engine = (over: Partial<Schemas['StatesEngineHealth']> = {}): Schemas['StatesEngineHealth'] =>
    ({ running: true, caught_up: true, lag_messages: 0, eval_errors_total: 0, evaluated_total: 1204, ...over }) as Schemas['StatesEngineHealth']
  it('States engine: running, errors, behind and stopped', () => {
    expect(statesHealth(engine())).toMatchObject({ tone: 'ok', value: 'Running · lag 0', meta: '1,204 events evaluated since start' })
    expect(statesHealth(engine({ eval_errors_total: 3 }))).toMatchObject({ tone: 'warn', meta: '3 eval errors since start' })
    expect(statesHealth(engine({ caught_up: false, lag_messages: 40 })).tone).toBe('warn')
    expect(statesHealth(engine({ running: false })).tone).toBe('danger')
    expect(statesHealth(undefined).tone).toBe('gray')
    expect(statesHealth(undefined, new Error('the states service is not running'))).toMatchObject({ tone: 'danger', value: 'Unavailable', meta: 'the states service is not running' })
  })
  const record = (over: Partial<Schemas['BackupRecord']>): Schemas['BackupRecord'] =>
    ({ id: 'a', status: 'ok', verified: true, started_at: iso(300), finished_at: iso(299), logical_bytes: 812 * 1024 ** 2, ...over }) as Schemas['BackupRecord']
  it('Backups: verified, unverified, failed, none and off', () => {
    const b = (records: Schemas['BackupRecord'][], enabled = true) =>
      ({ enabled, records, settings: { next_run: iso(-540) } }) as Schemas['BackupsOverview']
    expect(backupsHealth(b([record({})]), NOW)).toMatchObject({ tone: 'ok', value: 'Verified 4h ago', meta: 'next in 9 h · 812.0 MiB' })
    expect(backupsHealth(b([record({ verified: false })]), NOW).tone).toBe('warn')
    expect(backupsHealth(b([record({}), record({ id: 'b', status: 'failed', started_at: iso(10), finished_at: iso(9) })]), NOW).tone).toBe('danger')
    expect(backupsHealth(b([]), NOW).value).toBe('No backup yet')
    expect(backupsHealth(b([], false), NOW)).toMatchObject({ tone: 'gray', value: 'Off' })
  })
  it('Certificates: the nearest expiry sets the tone', () => {
    const c = (...days: number[]) => ({ certificates: days.map((d, i) => ({ name: 'c' + i, present: true, days_left: d })) }) as Schemas['Certificates']
    expect(certificatesHealth(c(41, 200))).toMatchObject({ tone: 'ok', value: '2 valid', meta: 'next expiry in 41 d' })
    expect(certificatesHealth(c(20, 200)).tone).toBe('warn')
    expect(certificatesHealth(c(5, 200)).tone).toBe('danger')
    expect(certificatesHealth(c(-1))).toMatchObject({ tone: 'danger', value: '0 valid', meta: 'c0 expired' })
    expect(certificatesHealth({ certificates: [] }).value).toBe('None configured')
  })
  it('Alerts: none firing and the oldest firing rule', () => {
    const rule = (name: string, instances: Schemas['AlertInstance'][]) => ({ name, enabled: true, instances }) as Schemas['AlertRule']
    expect(alertsHealth({ firing: 0, rules: [rule('a', [])], notifiers: [] }, NOW)).toMatchObject({ tone: 'ok', value: 'None firing' })
    const inst = { state: 'firing', since: iso(6), fired_at: iso(6), summary: 'x', key: 'k', value: 1 } as Schemas['AlertInstance']
    expect(alertsHealth({ firing: 1, rules: [rule('slow_consumers', [inst])], notifiers: [] }, NOW)).toMatchObject({ tone: 'danger', value: '1 firing', meta: 'slow_consumers · 6m' })
  })
})

describe('failed queries show an error, not Loading', () => {
  const err = new Error('boom')
  it('maps every card', () => {
    for (const item of [natsHealth(undefined, NOW, err), jetstreamHealth(undefined, err), backupsHealth(undefined, NOW, err), certificatesHealth(undefined, err), alertsHealth(undefined, NOW, err)]) {
      expect(item).toMatchObject({ tone: 'danger', value: 'Unavailable', meta: 'boom' })
    }
    expect(natsHealth(undefined, NOW).value).toBe('Loading')
  })
  it('keeps showing data when a refetch fails after a success', () => {
    expect(natsHealth(sys(), NOW, err).value).toContain('Connected')
  })
})

describe('pulsedVersionText', () => {
  it('shows the version with its commit, once', () => {
    expect(pulsedVersionText({ version: 'v0.2.2', commit: '1a2b3c4' })).toBe('v0.2.2 (1a2b3c4)')
    expect(pulsedVersionText({ version: 'v0.2.2-3-g1a2b3c4', commit: '1a2b3c4' })).toBe('v0.2.2-3-g1a2b3c4')
    expect(pulsedVersionText({ version: 'dev' })).toBe('dev')
    expect(pulsedVersionText(undefined)).toBe('—')
  })
})

describe('NATS server card', () => {
  it('names the mode and the TLS setting', () => {
    const s = (o: Partial<Schemas['ServerStats']>) => ({ routes: 0, leafnodes: 0, tls_required: true, tls_verify: false, ...o }) as Schemas['ServerStats']
    expect(natsMode(s({}))).toBe('Standalone (no cluster)')
    expect(natsMode(s({ cluster: { name: 'home', port: 6222, tls_required: true, tls_verify: true } }))).toBe('Cluster home')
    expect(natsMode(s({ leafnodes: 2 }))).toBe('Standalone with leaf nodes')
    expect(tlsText(s({}))).toEqual({ tone: 'ok', label: 'required' })
    expect(tlsText(s({ tls_verify: true })).label).toBe('required · client certificates')
    expect(tlsText(s({ tls_required: false })).tone).toBe('warn')
  })
})

describe('needsAttention', () => {
  it('merges alerts, states, webhooks and bans, newest first, within the limit', () => {
    const items = needsAttention({
      alerts: {
        firing: 1, notifiers: [],
        rules: [{ name: 'slow_consumers', enabled: true, instances: [{ state: 'firing', since: iso(6), fired_at: iso(6), summary: 'media-indexer pending 3.2 MiB', key: 'k', value: 1 }] }] as Schemas['AlertRule'][],
      },
      states: [
        { name: 'car.driving', updated_at: iso(500), current: { errors: 3, last_error_at: iso(22) } },
        { name: 'ok.state', updated_at: iso(1), current: { errors: 0 } },
      ] as Schemas['AdminState'][],
      hooks: [
        { name: 'notify-phone', paused: false, pending: 0, updated_at: iso(900), last: { outcome: 'dead', time: iso(60) } },
        { name: 'paused-hook', paused: true, pending: 4, updated_at: iso(700) },
        { name: 'fine', paused: false, pending: 0, updated_at: iso(1), last: { outcome: 'delivered', time: iso(1) } },
      ] as Schemas['Hook'][],
      bans: [{ network: '198.51.100.23/32', reason: 'bad HTTP token ×5', created_at: iso(180) }] as Schemas['Ban'][],
    })
    expect(items.map((i) => [i.kind, i.subject])).toEqual([
      ['firing', 'slow_consumers'], ['state', 'car.driving'], ['webhook', 'notify-phone'], ['ban', '198.51.100.23/32'], ['webhook', 'paused-hook'],
    ])
    expect(items[1].text).toBe('3 eval errors')
    expect(new Set(items.map((i) => i.id)).size).toBe(items.length)
    expect(needsAttention({}, 6)).toEqual([])
    const inst = (key: string) => ({ state: 'firing', since: iso(6), fired_at: iso(6), summary: 'x', key, value: 1 })
    const two = needsAttention({ alerts: { firing: 2, notifiers: [], rules: [{ name: 'r', enabled: true, instances: [inst('a'), inst('b')] }] as Schemas['AlertRule'][] } })
    expect(new Set(two.map((i) => i.id)).size).toBe(2)
    expect(needsAttention({ bans: Array.from({ length: 9 }, (_, i) => ({ network: 'n' + i, reason: 'r', created_at: iso(i) })) as Schemas['Ban'][] }, 3)).toHaveLength(3)
  })
})
