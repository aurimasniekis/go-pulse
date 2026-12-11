import type { Schemas } from '@/api/client'
import { formatDuration } from '@/lib/format'

export type StateAction = Schemas['Action']
export type StateActionBody = Schemas['StateActionBody']
export type StateHistoryEntry = Schemas['StateHistoryEntry']

export type Trigger = StateAction['trigger']
export type Target = StateAction['target']

export const triggers: { value: Trigger; label: string; help: string }[] = [
  { value: 'set', label: 'Set', help: 'The state goes from cleared to set.' },
  { value: 'clear', label: 'Clear', help: 'The state goes from set to cleared.' },
  { value: 'change', label: 'Change', help: 'Every change of the value or of set/cleared.' },
  { value: 'held', label: 'Held for', help: 'The state stays set, with the same value, for a while.' },
]

/** Fields of the action editor, as the inputs hold them. */
export interface ActionFormValues {
  name: string
  enabled: boolean
  trigger: Trigger
  held_minutes: number | string
  condition: string
  target: Target
  hook_id: string
  severity: 'info' | 'warning' | 'critical'
  include_value: boolean
  cooldown_seconds: number | string
}

export const emptyActionForm = (): ActionFormValues => ({
  name: '',
  enabled: true,
  trigger: 'set',
  held_minutes: 10,
  condition: '',
  target: 'alert',
  hook_id: '',
  severity: 'warning',
  include_value: true,
  cooldown_seconds: 0,
})

export function formFromAction(a: StateAction): ActionFormValues {
  return {
    name: a.name,
    enabled: a.enabled,
    trigger: a.trigger,
    held_minutes: a.trigger === 'held' ? Math.round((a.held_seconds / 60) * 100) / 100 : 10,
    condition: a.condition,
    target: a.target,
    hook_id: a.hook_id,
    severity: (a.severity || 'warning') as ActionFormValues['severity'],
    include_value: a.include_value,
    cooldown_seconds: a.cooldown_seconds,
  }
}

export function actionBodyFromForm(v: ActionFormValues): StateActionBody {
  const body: StateActionBody = {
    name: v.name.trim(),
    enabled: v.enabled,
    trigger: v.trigger,
    target: v.target,
    include_value: v.include_value,
    cooldown_seconds: Number(v.cooldown_seconds) || 0,
  }
  if (v.trigger === 'held') body.held_seconds = Math.round(Number(v.held_minutes) * 60)
  if (v.condition.trim()) body.condition = v.condition.trim()
  if (v.target === 'webhook') body.hook_id = v.hook_id
  else body.severity = v.severity
  return body
}

/** Field errors of the action editor (the server checks the condition and the rest again). */
export function validateActionForm(v: ActionFormValues): Partial<Record<keyof ActionFormValues, string>> {
  const e: Partial<Record<keyof ActionFormValues, string>> = {}
  if (!/^[a-z0-9][a-z0-9_-]{0,47}$/.test(v.name.trim())) e.name = 'Lowercase letters, digits, - and _, at most 48'
  if (v.trigger === 'held') {
    const s = Number(v.held_minutes) * 60
    if (!Number.isFinite(s) || s < 10 || s > 7 * 86_400) e.held_minutes = 'Between 10 seconds and 7 days'
  }
  const c = Number(v.cooldown_seconds)
  if (!Number.isInteger(c) || c < 0 || c > 86_400) e.cooldown_seconds = 'Between 0 and 86 400 seconds'
  if (v.target === 'webhook' && !v.hook_id) e.hook_id = 'Pick an outbound webhook'
  return e
}

/** "Held for 10m", "Set", … */
export function triggerText(a: Pick<StateAction, 'trigger' | 'held_seconds'>): string {
  if (a.trigger === 'held') return `Held for ${formatDuration(a.held_seconds)}`
  return triggers.find((t) => t.value === a.trigger)?.label ?? a.trigger
}

/** What the action does: "Webhook door-hook" or "Alert (critical)". */
export function targetText(a: Pick<StateAction, 'target' | 'hook_id' | 'severity'>, hookName?: string): string {
  if (a.target === 'webhook') return `Webhook ${hookName ?? a.hook_id}`
  return `Alert (${a.severity || 'warning'})`
}

/** The tone of a history entry: set entries stand out, cleared ones are muted. */
export function historyTone(e: Pick<StateHistoryEntry, 'active' | 'verified'>): 'ok' | 'gray' | 'danger' {
  if (!e.verified) return 'danger'
  return e.active ? 'ok' : 'gray'
}

/** Words for the cause of a change. */
export function causeText(cause: string): string {
  switch (cause) {
    case 'event':
      return 'event'
    case 'tick':
      return 'window decay'
    case 'ttl':
      return 'TTL expired'
    case 'reset':
      return 'reset'
    case 'backfill':
      return 'backfill'
    default:
      return cause || 'unknown'
  }
}
