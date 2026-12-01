import type { Schemas } from '@/api/client'

export type AdminState = Schemas['AdminState']
export type StateBody = Schemas['StateBody']
export type StateWindow = Schemas['Window']

/** Fields of the editor, as strings the inputs hold. */
export interface StateFormValues {
  name: string
  description: string
  filters: string[]
  set: string
  clear: string
  value: string
  initial: string
  ttl_seconds: number | ''
  visibility: 'protected' | 'public'
  public_times: boolean
  change_events: boolean
  backfill: 'last' | 'replay' | 'none'
  backfill_seconds: number | ''
  enabled: boolean
  windows: { name: string; duration_seconds: number | ''; where: string; value: string; key: string }[]
}

/** Server limit: windows per state (design: 0..4). */
export const maxWindowsPerState = 4
/** Server limit: subject filters per state (1..8). */
export const maxFilters = 8
/** State names: 1 to 4 dot-separated tokens of [a-z0-9_-]; the first token is never "pulse". */
export const stateNameRe = /^[a-z0-9_-]+(\.[a-z0-9_-]+){0,3}$/
export const windowNameRe = /^[a-z][a-z0-9_]{0,31}$/

export const emptyStateForm: StateFormValues = {
  name: '',
  description: '',
  filters: [],
  set: '',
  clear: '',
  value: '',
  initial: 'null',
  ttl_seconds: 0,
  visibility: 'protected',
  public_times: false,
  change_events: true,
  backfill: 'last',
  backfill_seconds: 0,
  enabled: true,
  windows: [],
}

export function validStateName(name: string): string | null {
  if (!stateNameRe.test(name)) return 'One to four dot-separated tokens of lowercase letters, digits, _ and -'
  if (name.split('.')[0] === 'pulse') return 'The first token may not be pulse (reserved)'
  return null
}

/** Parses the JSON text of the initial value; null (the text) when it is not JSON. */
export function parseJSON(text: string): { ok: true; value: unknown } | { ok: false } {
  const t = text.trim()
  if (t === '') return { ok: true, value: null }
  try {
    return { ok: true, value: JSON.parse(t) as unknown }
  } catch {
    return { ok: false }
  }
}

export function formFromState(s: AdminState): StateFormValues {
  return {
    name: s.name,
    description: s.description,
    filters: s.filters,
    set: s.set,
    clear: s.clear,
    value: s.value,
    initial: JSON.stringify(s.initial ?? null),
    ttl_seconds: s.ttl_seconds,
    visibility: s.visibility === 'public' ? 'public' : 'protected',
    public_times: s.public_times,
    change_events: s.change_events,
    backfill: s.backfill === 'replay' || s.backfill === 'none' ? s.backfill : 'last',
    backfill_seconds: s.backfill_seconds,
    enabled: s.enabled,
    windows: (s.windows ?? []).map((w) => ({ name: w.name, duration_seconds: w.duration_seconds, where: w.where ?? '', value: w.value ?? '', key: w.key ?? '' })),
  }
}

/** The request body for a form; the caller has validated initial (parseJSON). The whole definition is always sent: PUT replaces it. */
export function bodyFromForm(v: StateFormValues): StateBody {
  const initial = parseJSON(v.initial)
  return {
    name: v.name.trim(),
    description: v.description,
    filters: v.filters,
    set: v.set,
    clear: v.clear,
    value: v.value,
    initial: initial.ok ? initial.value : null,
    ttl_seconds: Number(v.ttl_seconds || 0),
    visibility: v.visibility,
    public_times: v.public_times,
    change_events: v.change_events,
    backfill: v.backfill,
    backfill_seconds: Number(v.backfill_seconds || 0),
    enabled: v.enabled,
    windows: v.windows.map((w) => ({
      name: w.name,
      duration_seconds: Number(w.duration_seconds || 0),
      ...(w.where ? { where: w.where } : {}),
      ...(w.value ? { value: w.value } : {}),
      ...(w.key ? { key: w.key } : {}),
    })),
  }
}

/** Client-side checks that save a round trip; the server stays the authority (it also compiles the expressions). */
export function validateStateForm(v: StateFormValues, isNew: boolean): Record<string, string> {
  const e: Record<string, string> = {}
  if (isNew) {
    const n = validStateName(v.name)
    if (n) e.name = n
  }
  if (v.filters.length === 0) e.filters = 'At least one subject filter'
  else if (v.filters.length > maxFilters) e.filters = `At most ${maxFilters} filters`
  else if (v.filters.some((f) => !f.startsWith('evt.'))) e.filters = 'Filters must be inside evt.'
  else if (v.filters.some((f) => f === 'evt.pulse.state' || f.startsWith('evt.pulse.state.'))) e.filters = 'Filters inside evt.pulse.state. are not allowed'
  if (!parseJSON(v.initial).ok) e.initial = 'Not valid JSON'
  if (v.windows.length > maxWindowsPerState) e.windows = `At most ${maxWindowsPerState} windows`
  const seen = new Set<string>()
  v.windows.forEach((w, i) => {
    if (!windowNameRe.test(w.name)) e[`windows.${i}.name`] = 'a-z, digits and _, starting with a letter'
    else if (seen.has(w.name)) e[`windows.${i}.name`] = 'Duplicate name'
    seen.add(w.name)
    const d = Number(w.duration_seconds)
    if (!(d >= 60 && d <= 7 * 86400 && d % 60 === 0)) e[`windows.${i}.duration_seconds`] = '60 s to 7 d, a multiple of 60'
  })
  const ttl = Number(v.ttl_seconds || 0)
  if (ttl !== 0 && (ttl < 10 || ttl > 30 * 86400)) e.ttl_seconds = '0, or 10 s to 30 d'
  if (v.backfill === 'replay') {
    const b = Number(v.backfill_seconds || 0)
    if (b !== 0 && (b < 60 || b > 7 * 86400)) e.backfill_seconds = '0, or 60 s to 7 d'
  }
  return e
}

/** JSON text of a value for the table: compact and truncated. */
export function valueText(v: unknown, max = 60): string {
  const t = JSON.stringify(v ?? null) ?? 'null'
  return t.length > max ? t.slice(0, max - 1) + '…' : t
}

/** The public read route for a state, as a copyable curl command (a token placeholder for protected states). */
export function readCurl(publicUrl: string, name: string, visibility: string, publicServed: boolean): string {
  const url = `${publicUrl || 'https://events.example.com'}/api/v1/states/${name}`
  return visibility === 'public' && publicServed ? `curl ${url}` : `curl -H "Authorization: Bearer $PULSE_TOKEN" ${url}`
}

/** Warnings the editor shows for a definition (design §6.4, §7). */
export function stateWarnings(v: Pick<StateFormValues, 'visibility' | 'change_events' | 'backfill'>): string[] {
  const out: string[] = []
  if (v.visibility === 'public') {
    out.push('Anyone can read a public state without a token: its value, whether it is set and when it changes (by polling). Publishers of the matching subjects decide the value. Public responses carry no timestamps unless you turn them on.')
  } else if (v.change_events) {
    out.push('Change events are stored in EVENTS: any client or token whose subscribe grants cover evt.pulse.state.changed.<name> can read this value, besides the state grant. Turn change events off to close that path.')
  }
  if (v.backfill === 'replay') out.push('Replay re-applies up to 7 days of events: counters older than that come out low; use reset if a counter drifts.')
  return out
}
