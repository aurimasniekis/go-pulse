import type { EventDTO } from '@/api/client'
import type { EventsQuery } from '@/api/queries'
import { parseEventsSearch } from './search'

/** Rows kept on screen, and the most that is held while the list is paused or frozen. */
export const MAX_ROWS = 2000
/** The server's per-session limit (events per second) until a notice reports the real one. */
export const DEFAULT_LIMIT = 200
/** Newer sequences the Explorer still shows above an event opened from the tail. */
export const JUMP_ABOVE = 20

/** The tail's filters: the Explorer's content filters with the stream and subjects (the server applies them). */
export type TailFilters = Pick<EventsQuery, 'stream' | 'subject' | 'type' | 'header' | 'contains' | 'json_path' | 'json_value'>

const filterKeys = ['stream', 'subject', 'type', 'header', 'contains', 'json_path', 'json_value'] as const

/** Parses the tail's URL search params: only the tail filters survive. */
export function parseTailSearch(s: Record<string, unknown>): TailFilters {
  const q = parseEventsSearch(s)
  const out: TailFilters = {}
  for (const k of filterKeys) if (q[k] !== undefined) (out as Record<string, unknown>)[k] = q[k]
  return out
}

/** Number of filters beyond the stream, for the filter bar's badge. */
export function tailFilterCount(f: TailFilters): number {
  return [f.subject?.length, f.type, f.header?.length, f.contains, f.json_path].filter(Boolean).length
}

/** The query string of GET /tail. `fromSeq` replays stored events from that sequence before going live. */
export function tailParams(f: TailFilters, fromSeq?: number): URLSearchParams {
  const qs = new URLSearchParams({ stream: f.stream ?? 'EVENTS' })
  for (const s of f.subject ?? []) qs.append('subject', s)
  if (f.type) qs.set('type', f.type)
  for (const h of f.header ?? []) qs.append('header', h)
  if (f.contains) qs.set('contains', f.contains)
  if (f.json_path) qs.set('json_path', f.json_path)
  if (f.json_value) qs.set('json_value', f.json_value)
  if (fromSeq && fromSeq > 0) qs.set('from_seq', String(fromSeq))
  return qs
}

/** What the server would answer 422 to, so the filter bar can say it before the connection fails. */
export function tailFilterErrors(f: { header?: string[]; json_path?: string; json_value?: string }): { header?: string; json?: string } {
  const out: { header?: string; json?: string } = {}
  if (f.header?.some((h) => !h.includes('=') || h.startsWith('='))) out.header = 'Use key=value.'
  if (f.json_path && !f.json_value) out.json = 'A JSON path needs a value to compare.'
  else if (f.json_value && !f.json_path) out.json = 'A JSON value needs a JSON path.'
  return out
}

/**
 * The Explorer search that shows an event from the tail in place: same stream and filters, newest first, with nothing
 * read that is more than a few sequences newer than the event (`to_seq` is a ceiling in both directions), and the event
 * focused so its detail pane opens.
 */
export function jumpSearch(f: TailFilters, e: Pick<EventDTO, 'stream' | 'seq'>): EventsQuery {
  return parseEventsSearch({
    ...f,
    stream: e.stream === 'EVENTS' ? undefined : e.stream,
    to_seq: e.seq + JUMP_ABOVE,
    focus: e.seq,
  })
}

export interface Notice {
  dropped: number
  reason: string
  rate: number
}

export type TailRow =
  | { kind: 'event'; key: string; event: EventDTO }
  | { kind: 'gap'; key: string; dropped: number; reason: string; rate: number; at: number; lost?: boolean }

/** Something the connection delivered, oldest first. */
export type Incoming = { type: 'event'; event: EventDTO } | { type: 'notice'; notice: Notice; at: number }

export interface TailState {
  /** Shown rows, newest first. */
  rows: TailRow[]
  /** Rows received while the list is held (paused or frozen), oldest first. Nothing is dropped until MAX_ROWS. */
  held: TailRow[]
  /** Rows that did not fit in `held`. They are stored; they show as one gap row on release. */
  lost: number
  /** The highest sequence seen: an event at or below it is a repeat (a reconnect or a replay) and is skipped. */
  lastSeq: number
  /** Gap rows made so far, for unique keys. */
  gaps: number
}

export const emptyTail: TailState = { rows: [], held: [], lost: 0, lastSeq: 0, gaps: 0 }

/** Events held back (gap rows are not counted): the "N new" figure. */
export const heldCount = (s: TailState) => s.held.reduce((n, r) => n + (r.kind === 'event' ? 1 : 0), 0) + s.lost

/** Shows what was held: the held rows (newest on top) and, below them, a gap row if some did not fit. */
export function release(s: TailState): TailState {
  if (s.held.length === 0 && s.lost === 0) return s
  const gaps = s.gaps + (s.lost > 0 ? 1 : 0)
  const lost: TailRow[] = s.lost > 0 ? [{ kind: 'gap', key: `gap:${gaps}`, dropped: s.lost, reason: 'held', rate: 0, at: Date.now(), lost: true }] : []
  return { ...s, rows: [...s.held.toReversed(), ...lost, ...s.rows].slice(0, MAX_ROWS), held: [], lost: 0, gaps }
}

/**
 * Adds what arrived (oldest first). With `hold` it goes to `held` and the shown rows do not move; without, a held
 * backlog is released first so the order stays right. Sampling notices become gap rows at their place in the flow.
 */
export function ingest(state: TailState, items: Incoming[], hold: boolean): TailState {
  let s = hold ? state : release(state)
  const fresh: TailRow[] = []
  let { lastSeq, gaps } = s
  for (const it of items) {
    if (it.type === 'event') {
      if (it.event.seq <= lastSeq) continue
      lastSeq = it.event.seq
      fresh.push({ kind: 'event', key: `${it.event.stream}:${it.event.seq}`, event: it.event })
    } else if (it.notice.dropped > 0 && !it.notice.reason.startsWith('error')) {
      gaps++
      fresh.push({ kind: 'gap', key: `gap:${gaps}`, dropped: it.notice.dropped, reason: it.notice.reason, rate: it.notice.rate, at: it.at })
    }
  }
  if (fresh.length === 0) return lastSeq === s.lastSeq ? s : { ...s, lastSeq }
  if (!hold) return { ...s, rows: [...fresh.toReversed(), ...s.rows].slice(0, MAX_ROWS), lastSeq, gaps }
  const all = [...s.held, ...fresh]
  const over = Math.max(0, all.length - MAX_ROWS)
  // A trimmed sampling gap row still stands for the events it counted as dropped.
  const lostEvents = all.slice(0, over).reduce((n, r) => n + (r.kind === 'event' ? 1 : r.dropped), 0)
  return { ...s, held: all.slice(over), lost: s.lost + lostEvents, lastSeq, gaps }
}

/** Empties the list but remembers the last sequence (a repeat of an old event stays out, a fill still starts after it). */
export const clearTail = (s: TailState): TailState => ({ ...emptyTail, lastSeq: s.lastSeq, gaps: s.gaps })

/** The events in the shown rows, newest first: what the detail pane steps through. */
export const eventRows = (rows: TailRow[]): EventDTO[] => rows.flatMap((r) => (r.kind === 'event' ? [r.event] : []))

type Gap = Extract<TailRow, { kind: 'gap' }>

/** A gap row's headline and the short reason beside it. */
export const gapHeadline = (r: Gap): string => (r.reason === 'held' ? `${r.dropped.toLocaleString('en-US')} events not kept` : `${r.dropped.toLocaleString('en-US')} events sampled out`)
export const gapReason = (r: Gap): string => (r.reason === 'held' ? 'not kept' : r.reason === 'slow_client' ? 'slow browser' : 'rate limit')

/** The whole sentence, for the tooltip and assistive technology. */
export const gapText = (r: Gap): string =>
  r.reason === 'held'
    ? `${r.dropped.toLocaleString('en-US')} more events arrived while the list was held (not kept here)`
    : `${r.dropped.toLocaleString('en-US')} events sampled out (${r.reason === 'slow_client' ? 'the browser fell behind' : `rate limit ${r.rate}/s`})`
