import type { EventsQuery, ReplayInput, ReplayJob } from '@/api/queries'

export const replayDefaultMax = 1_000
export const replayMaxEvents = 10_000
export const replayDefaultRate = 10
export const replayMaxRate = 50

/**
 * The replay filter for the Explorer's applied filters. A replay always goes oldest first, so a newest-first view's
 * "Start at seq" (the newest sequence to read) becomes the replay's upper bound.
 */
export function replayFilterFromQuery(q: EventsQuery): NonNullable<ReplayInput['filter']> {
  const f: NonNullable<ReplayInput['filter']> = {}
  if (q.subject?.length) f.subjects = q.subject
  if (q.type) f.type = q.type
  if (q.header?.length) {
    f.headers = Object.fromEntries(q.header.filter((h) => h.includes('=')).map((h) => [h.slice(0, h.indexOf('=')), h.slice(h.indexOf('=') + 1)]))
  }
  if (q.contains) f.contains = q.contains
  if (q.json_path && q.json_value) {
    f.json_path = q.json_path
    f.json_value = q.json_value
  }
  if (q.start_time) f.start_time = q.start_time
  if (q.end_time) f.end_time = q.end_time
  if (q.dir === 'forward') {
    if (q.start_seq && !q.start_time) f.start_seq = q.start_seq
    if (q.to_seq) f.to_seq = q.to_seq
  } else {
    const top = [q.start_seq, q.to_seq].filter((n): n is number => !!n)
    if (top.length) f.to_seq = Math.min(...top)
  }
  return f
}

/** Share of the event cap used (sent or failed), 0..100. */
export function replayPercent(j: Pick<ReplayJob, 'sent' | 'failed' | 'max_events' | 'state'>): number {
  if (j.state === 'completed' && !j.max_events) return 100
  return j.max_events ? Math.min(100, Math.round(((j.sent + j.failed) / j.max_events) * 100)) : 0
}

const reasons: Record<string, string> = {
  max_events: 'stopped at the event cap; more events match',
  scanned: 'stopped at the scan limit',
  time: 'stopped at the time limit',
  canceled: 'canceled',
  hook_paused: 'stopped because the hook was paused',
  hook_deleted: 'stopped because the hook was deleted',
}

export function replayReason(reason: string | undefined): string {
  return reason ? (reasons[reason] ?? reason) : ''
}
