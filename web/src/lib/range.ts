/** Time ranges shared by the Explorer, Audit and Alerts history: a start and an end (both optional) as ISO instants. */

export interface TimeRange {
  start?: string
  end?: string
}

export interface RangePreset {
  value: string
  label: string
  /** Length of a relative preset: the range runs from now - ms to now (open end). */
  ms?: number
}

export const rangePresets: RangePreset[] = [
  { value: 'any', label: 'Any time' },
  { value: '15m', label: 'Last 15 minutes', ms: 15 * 60_000 },
  { value: '1h', label: 'Last hour', ms: 3_600_000 },
  { value: '24h', label: 'Last 24 hours', ms: 86_400_000 },
  { value: '7d', label: 'Last 7 days', ms: 7 * 86_400_000 },
  { value: '30d', label: 'Last 30 days', ms: 30 * 86_400_000 },
  { value: 'custom', label: 'Custom range' },
]

/** The absolute range of a preset at `now`: relative presets start ms ago and have no end. */
export function presetRange(preset: string, now: number = Date.now()): TimeRange {
  const p = rangePresets.find((x) => x.value === preset)
  return p?.ms ? { start: new Date(now - p.ms).toISOString() } : {}
}

/** A valid ISO instant or undefined; the normal form is UTC with milliseconds. */
export function normalizeInstant(v: unknown): string | undefined {
  if (typeof v !== 'string' || v.trim() === '') return undefined
  const t = Date.parse(v.trim())
  return Number.isNaN(t) ? undefined : new Date(t).toISOString()
}

const pad = (n: number) => String(n).padStart(2, '0')

/** ISO instant → a datetime-local input value in the browser's time zone (seconds kept). */
export function toLocalInput(iso?: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

/** datetime-local value (local time) → ISO instant, or undefined when empty or invalid. */
export function fromLocalInput(v: string): string | undefined {
  if (!v) return undefined
  const t = new Date(v)
  return Number.isNaN(t.getTime()) ? undefined : t.toISOString()
}

/** Why a range cannot be applied, or null. */
export function rangeError(r: TimeRange): string | null {
  if (r.start && r.end && Date.parse(r.start) > Date.parse(r.end)) return 'The end is before the start.'
  return null
}

/** The preset whose length matches the range (an open-ended range ending now), else "custom" or "any". */
export function presetFor(r: TimeRange, now: number = Date.now()): string {
  if (!r.start && !r.end) return 'any'
  if (r.start && !r.end) {
    const age = now - Date.parse(r.start)
    // A relative preset is stored as an absolute start; it still counts as that preset within a 2 % + 1 min tolerance.
    for (const p of rangePresets) if (p.ms && age >= 0 && age <= p.ms * 1.02 + 60_000 && age >= p.ms * 0.98 - 60_000) return p.value
  }
  return 'custom'
}

/** Short summary of a range for a chip or a view name: "from X to Y". */
export function describeRange(r: TimeRange): string {
  const f = (iso: string) => new Date(iso).toLocaleString()
  if (r.start && r.end) return `${f(r.start)} → ${f(r.end)}`
  if (r.start) return `since ${f(r.start)}`
  if (r.end) return `until ${f(r.end)}`
  return 'any time'
}

/** Whether an instant is inside the range (both ends inclusive; a missing end is open). */
export function inRange(iso: string, r: TimeRange): boolean {
  const t = Date.parse(iso)
  if (Number.isNaN(t)) return false
  if (r.start && t < Date.parse(r.start)) return false
  if (r.end && t > Date.parse(r.end)) return false
  return true
}
