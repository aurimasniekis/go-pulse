import type { StatusTone } from '@/theme/tokens'

// One place that decides which of the four status tones (plus neutral gray) a status word gets, so a state reads the
// same on every page. Unknown words are neutral rather than guessed.
const tones: Record<string, StatusTone> = {
  // ok
  ok: 'ok', active: 'ok', live: 'ok', connected: 'ok', healthy: 'ok', ready: 'ok', enabled: 'ok',
  success: 'ok', succeeded: 'ok', delivered: 'ok', verified: 'ok', resolved: 'ok', set: 'ok', passed: 'ok',
  // warn
  warn: 'warn', warning: 'warn', degraded: 'warn', pending: 'warn', connecting: 'warn', backfilling: 'warn',
  paused: 'warn', retrying: 'warn', expiring: 'warn', denied: 'warn', stale: 'warn', partial: 'warn',
  // danger
  danger: 'danger', error: 'danger', failed: 'danger', failure: 'danger', critical: 'danger', down: 'danger',
  firing: 'danger', revoked: 'danger', expired: 'danger', banned: 'danger', dead: 'danger', rejected: 'danger',
  // info
  info: 'info', informational: 'info', notice: 'info', running: 'info',
  // neutral
  idle: 'gray', cleared: 'gray', disabled: 'gray', inactive: 'gray', unknown: 'gray', none: 'gray',
}

/** The tone (a Mantine colour name) for a status word; accepts any case. Unknown words are 'gray'. */
export function statusColor(status: string | null | undefined): StatusTone {
  if (!status) return 'gray'
  return tones[status.trim().toLowerCase()] ?? 'gray'
}

/** The tone for a boolean health flag: true is ok, false is danger (or gray when the false state is not an error). */
export function flagColor(on: boolean | null | undefined, off: StatusTone = 'danger'): StatusTone {
  return on ? 'ok' : off
}
