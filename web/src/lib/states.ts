import type { Schemas } from '@/api/client'
import { formatBytes, formatNumber } from '@/lib/format'
import { enginePulse, type HealthItem } from '@/lib/overview'
import type { StatusTone } from '@/theme/tokens'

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

/** Server limits of a state name or `state` grant pattern. */
export const maxStatePatternBytes = 128
export const maxStatePatternTokens = 4
const stateTokenRe = /^[a-z0-9_-]+$/

/**
 * Checks a `state` grant's name or pattern against the server's grammar: up to 4 dot-separated tokens of [a-z0-9_-],
 * '*' for one token and '>' only as the last. Null when valid or empty (the server reports a missing one).
 */
export function statePatternError(s: string): string | null {
  if (s === '') return null
  if (new TextEncoder().encode(s).length > maxStatePatternBytes) return `At most ${maxStatePatternBytes} bytes`
  const toks = s.split('.')
  if (toks.length > maxStatePatternTokens) return `At most ${maxStatePatternTokens} dot-separated tokens`
  for (const [i, t] of toks.entries()) {
    if (t === '>') {
      if (i !== toks.length - 1) return "'>' must be the last token"
    } else if (t !== '*' && !stateTokenRe.test(t)) {
      return t === '' ? 'Empty token (two dots or a dot at an end)' : `Invalid token "${t}": use a-z, 0-9, _ and -, '*' or a final '>'`
    }
  }
  return null
}

/** A filter that matches events of every domain (`evt.>`, `evt.*.…`): the engine reads far more than one area. */
export function broadFilter(f: string): boolean {
  const toks = f.split('.')
  return toks[0] === 'evt' && (toks.length < 2 || toks[1] === '*' || toks[1] === '>')
}

/** Refetch cadence of the states list: each refetch re-reads every loaded page, so once a search has loaded more
 * than the first page it slows from every 10 s to once a minute. */
export function statesRefetchInterval(pages: number): number {
  return pages > 1 ? 60_000 : 10_000
}

/** What a dry run evaluates for these form values: a run is stale once this differs from the run's. */
export function definitionKey(v: StateFormValues): string {
  return JSON.stringify(bodyFromForm({ ...v, name: v.name || 'test' }))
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

/** The status word a state's pill shows (colour comes from statusColor, so the word is what carries the meaning). */
export function stateStatus(s: Pick<AdminState, 'enabled' | 'backfilling'> & { current: Pick<AdminState['current'], 'active'> }): 'disabled' | 'backfilling' | 'active' | 'cleared' {
  if (!s.enabled) return 'disabled'
  if (s.backfilling) return 'backfilling'
  return s.current.active ? 'active' : 'cleared'
}

/** Tone of a visibility pill: public is called out, protected is the quiet default. */
export function visibilityTone(visibility: string): StatusTone {
  return visibility === 'public' ? 'info' : 'gray'
}

/** The four cards of the States engine strip: engine, definitions, memory and errors. */
export function engineStrip(
  engine: Schemas['StatesEngineHealth'] | undefined,
  limits: Schemas['StateLimits'] | undefined,
  states: readonly Pick<AdminState, 'current'>[],
  engineError?: unknown,
): HealthItem[] {
  const pulse = enginePulse(engine, engineError)
  const affected = states.filter((s) => s.current.errors > 0).length
  const aborted = engine ? Object.values(engine.eval_aborted_total).reduce((n, v) => n + v, 0) : 0
  const errors = engine?.eval_errors_total ?? 0
  const lagText = engine ? `${pulse.value.replace(/ · lag \d[\d,]*$/, '')} · lag ${formatNumber(engine.lag_messages)} ${engine.lag_messages === 1 ? 'message' : 'messages'}` : pulse.value
  return [
    {
      key: 'engine',
      title: 'Engine',
      tone: pulse.tone,
      value: lagText,
      meta: engine ? `${formatNumber(engine.evaluated_total)} events evaluated since start` : ' ',
    },
    {
      key: 'definitions',
      title: 'Definitions',
      tone: 'gray',
      plain: true,
      value: limits ? `${formatNumber(limits.states)} of ${formatNumber(limits.max_states)} states` : '—',
      meta: limits ? `${formatNumber(limits.windows)} windows of ${formatNumber(limits.max_windows)} · public reads ${limits.public ? 'on' : 'off'}` : ' ',
    },
    {
      key: 'memory',
      title: 'Memory',
      tone: 'gray',
      plain: true,
      value: engine ? formatBytes(engine.memory_bytes) : '—',
      meta: engine ? `windows ${formatBytes(engine.window_memory_bytes)}` : ' ',
    },
    {
      key: 'errors',
      title: 'Errors',
      tone: errors > 0 ? 'warn' : engine ? 'ok' : 'gray',
      value: engine ? (errors > 0 ? `${formatNumber(errors)} since start` : 'None since start') : '—',
      meta: engine
        ? [affected > 0 ? `${affected} ${affected === 1 ? 'state' : 'states'} affected` : '', aborted > 0 ? `${formatNumber(aborted)} aborted` : ''].filter(Boolean).join(' · ') || 'no state affected'
        : ' ',
    },
  ]
}
