import { apiError } from '@/api/client'
import type { EventsQuery } from '@/api/queries'

export type ExportFormat = 'ndjson' | 'csv'

/** The events a dashboard export asks for; the API accepts up to 50,000 and stops there with a marker. */
export const exportEvents = 10_000

/** Why an export stopped before the end of the range (the API's marker, the last line of the file). */
export interface ExportTruncation {
  reason: 'events' | 'scanned' | 'bytes' | 'time' | 'error'
  exported: number
  lastSeq: number
  max: number
}

/** The query string of GET /events/export for the Explorer's applied filters (never the focus or the page size). */
export function exportQueryString(q: EventsQuery, format: ExportFormat, max = exportEvents): string {
  const p = new URLSearchParams()
  const add = (k: string, v: string | number | undefined) => v !== undefined && v !== '' && p.append(k, String(v))
  add('stream', q.stream)
  for (const s of q.subject ?? []) add('subject', s)
  add('dir', q.dir)
  add('start_seq', q.start_seq)
  add('to_seq', q.to_seq)
  add('start_time', q.start_time)
  add('end_time', q.end_time)
  add('type', q.type)
  for (const h of q.header ?? []) add('header', h)
  add('contains', q.contains)
  add('json_path', q.json_path)
  add('json_value', q.json_value)
  p.append('format', format)
  p.append('max', String(max))
  return p.toString()
}

/** Reads the truncation marker from the end of an export, or null when the export is complete. */
export function parseTruncation(text: string, format: ExportFormat): ExportTruncation | null {
  const lines = text.trimEnd().split('\n')
  const last = lines[lines.length - 1] ?? ''
  if (format === 'ndjson') {
    if (!last.startsWith('{"_pulse_export"')) return null
    try {
      const m = (JSON.parse(last) as { _pulse_export?: { reason?: string; exported?: number; last_seq?: number; max?: number } })._pulse_export
      if (!m) return null
      return { reason: (m.reason ?? 'events') as ExportTruncation['reason'], exported: m.exported ?? 0, lastSeq: m.last_seq ?? 0, max: m.max ?? 0 }
    } catch {
      return null
    }
  }
  const m = /^# truncated: reason=(\w+) exported=(\d+) last_seq=(\d+) max=(\d+)$/.exec(last)
  return m ? { reason: m[1] as ExportTruncation['reason'], exported: Number(m[2]), lastSeq: Number(m[3]), max: Number(m[4]) } : null
}

const reasonText: Record<ExportTruncation['reason'], string> = {
  events: 'the event cap',
  scanned: 'the scan limit',
  bytes: 'the size limit',
  time: 'the time limit',
  error: 'a read error',
}

/** The message shown when an export stopped early: what was exported, why, and how to get the rest. */
export function truncationMessage(t: ExportTruncation, dir: EventsQuery['dir']): string {
  const n = t.exported.toLocaleString('en-US')
  const rest = t.lastSeq
    ? dir === 'forward'
      ? `Continue with From seq ${t.lastSeq + 1}.`
      : `Continue with Start at seq ${Math.max(1, t.lastSeq - 1)}.`
    : 'Narrow the range or the filters.'
  return `Export stopped at ${reasonText[t.reason]} after ${n} events; there may be more. ${rest}`
}

/** The number of events in a complete or truncated export file. */
export function countExported(text: string, format: ExportFormat, t: ExportTruncation | null): number {
  if (t) return t.exported
  const lines = text.split('\n').filter((l) => l !== '').length
  return format === 'csv' ? Math.max(0, lines - 1) : lines // a CSV event is one line unless a payload holds line breaks; the file is the source of truth
}

export interface ExportResult {
  filename: string
  exported: number
  truncation: ExportTruncation | null
}

/** Downloads the export through the dashboard session and hands the file to the browser. */
export async function downloadExport(q: EventsQuery, format: ExportFormat, fetchFn: typeof fetch = fetch): Promise<ExportResult> {
  const res = await fetchFn(`/api/admin/v1/events/export?${exportQueryString(q, format)}`, { credentials: 'same-origin', headers: { Accept: 'application/x-ndjson, text/csv' } })
  if (!res.ok) throw apiError(await res.json().catch(() => undefined), res.status)
  const blob = await res.blob()
  const text = await blob.text()
  const truncation = parseTruncation(text, format)
  const exported = countExported(text, format, truncation)
  const filename = /filename="([^"]+)"/.exec(res.headers.get('Content-Disposition') ?? '')?.[1] ?? `pulse-events.${format}`
  const url = URL.createObjectURL(blob)
  const a = Object.assign(document.createElement('a'), { href: url, download: filename })
  document.body.append(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 0)
  return { filename, exported, truncation }
}
