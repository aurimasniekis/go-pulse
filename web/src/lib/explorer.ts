import type { EventDTO, EventsPage } from '@/api/client'
import type { EventsQuery } from '@/api/queries'
import { shellQuote } from './format'

export type Density = 'compact' | 'comfortable'

export const densityRowHeight: Record<Density, number> = { compact: 28, comfortable: 40 }

export interface ScanProgress {
  /** Sequences the scan has covered, from its starting point to scanned_seq. */
  covered: number
  /** Sequences from the starting point to the far end of the stream. */
  total: number
  /** 0..100, or undefined when the scan position is unknown. */
  percent?: number
  scannedSeq: number
}

/**
 * How far the scan got along the stream's sequence span, from the last page's scanned_seq: highest going forward,
 * lowest newest first. Oldest first the span runs from start_seq (or the first sequence) to to_seq (or the last); newest
 * first it runs from the lower of start_seq and to_seq (or the last sequence) down to the first sequence. A time bound moves the scan's real start or end by an unknown number of sequences, so with one the
 * share is unknown (no percent), but the last scanned sequence still is.
 */
export function scanProgress(
  last: Pick<EventsPage, 'first_seq' | 'last_seq' | 'scanned_seq'> | undefined,
  q: Pick<EventsQuery, 'dir' | 'start_seq' | 'to_seq' | 'start_time' | 'end_time'>,
): ScanProgress | undefined {
  if (!last || last.scanned_seq <= 0 || last.last_seq <= 0) return undefined
  const forward = q.dir === 'forward'
  const first = Math.max(1, last.first_seq)
  if (q.start_time || q.end_time) return { covered: 0, total: 0, scannedSeq: last.scanned_seq }
  // to_seq is a ceiling in both directions; newest first the scan starts at the lower of start_seq and to_seq and runs down to the first sequence.
  const clamp = (n: number) => Math.min(Math.max(n, first), last.last_seq)
  const begin = forward ? clamp(q.start_seq ?? first) : clamp(Math.min(q.start_seq ?? last.last_seq, q.to_seq ?? last.last_seq))
  const far = forward ? Math.min(q.to_seq ?? last.last_seq, last.last_seq) : first
  const total = Math.max(1, forward ? far - begin + 1 : begin - far + 1)
  const covered = Math.min(total, Math.max(0, forward ? last.scanned_seq - begin + 1 : begin - last.scanned_seq + 1))
  return { covered, total, percent: Math.round((covered / total) * 100), scannedSeq: last.scanned_seq }
}

/** Loaded rows as NDJSON: one event DTO per line. */
export function eventsNDJSON(rows: EventDTO[]): string {
  return rows.map((r) => JSON.stringify(r)).join('\n') + (rows.length ? '\n' : '')
}

/**
 * A curl command that reads the event back through the public HTTP API. The token is always a placeholder
 * ($PULSE_TOKEN): the dashboard session cookie never leaves the browser.
 */
export function eventCurl(e: Pick<EventDTO, 'subject' | 'seq'>, publicUrl: string): string {
  const base = (publicUrl || 'https://events.example.com').replace(/\/+$/, '') + '/api/v1'
  return `curl -G ${base}/events -H "Authorization: Bearer $PULSE_TOKEN" \\\n  --data-urlencode ${shellQuote(`subject=${e.subject}`)} --data-urlencode ${shellQuote(`seq=${e.seq}`)} --data-urlencode limit=1`
}

export type FilterField = 'subject' | 'type' | 'header' | 'payload'

/** The query after "filter by this value": replaces a single-valued filter, adds a header or subject, drops the focus. */
export function filterByValue(q: EventsQuery, field: FilterField, value: string): EventsQuery {
  const { focus: _focus, ...rest } = q
  switch (field) {
    case 'subject':
      return { ...rest, subject: [value] }
    case 'type':
      return { ...rest, type: value }
    case 'payload':
      return { ...rest, contains: value }
    case 'header':
      return { ...rest, header: rest.header?.includes(value) ? rest.header : [...(rest.header ?? []), value] }
  }
}

/** The index to move to from `from` (-1 = none yet) by `step`, clamped; an empty list has none. */
export function stepIndex(from: number, step: number, count: number): number {
  if (count <= 0) return -1
  if (from < 0) return step > 0 ? 0 : count - 1
  return Math.min(count - 1, Math.max(0, from + step))
}

export const eventKey = (e: Pick<EventDTO, 'stream' | 'seq'>) => `${e.stream}:${e.seq}`

/** Number of active filters, for the filter bar's badge (stream, order and the range count as part of the view, not filters). */
export function activeFilterCount(q: EventsQuery): number {
  return [q.subject?.length, q.type, q.header?.length, q.contains, q.json_path, q.start_seq, q.to_seq, q.start_time, q.end_time].filter(Boolean).length
}
