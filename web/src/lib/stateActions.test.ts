import { describe, expect, it } from 'vitest'
import { actionBodyFromForm, causeText, emptyActionForm, formFromAction, historyTone, targetText, triggerText, validateActionForm, type StateAction } from './stateActions'

const action: StateAction = {
  id: 'a1', state_id: 's1', name: 'door-open', enabled: true, trigger: 'held', held_seconds: 600, condition: "state.value == 'open'",
  target: 'webhook', hook_id: 'h1', severity: '', include_value: false, cooldown_seconds: 60, armed_at: '2026-12-11T08:00:00Z',
  fired: 1, suppressed: 0, skipped: 0, dropped: 0, hook_missing: false, errors: 0, alert_firing: false, pending: 0, created_at: '2026-12-11T08:00:00Z', updated_at: '2026-12-11T08:00:00Z',
}

describe('state actions', () => {
  it('round-trips the editor', () => {
    const f = formFromAction(action)
    expect(f.held_minutes).toBe(10)
    expect(actionBodyFromForm(f)).toEqual({
      name: 'door-open', enabled: true, trigger: 'held', held_seconds: 600, condition: "state.value == 'open'", target: 'webhook', hook_id: 'h1',
      include_value: false, cooldown_seconds: 60,
    })
  })

  it('sends a severity for alerts and no held_seconds for other triggers', () => {
    const b = actionBodyFromForm({ ...emptyActionForm(), name: 'x', target: 'alert', severity: 'critical' })
    expect(b).toEqual({ name: 'x', enabled: true, trigger: 'set', target: 'alert', severity: 'critical', include_value: true, cooldown_seconds: 0 })
  })

  it('validates the editor', () => {
    expect(validateActionForm({ ...emptyActionForm(), name: 'ok' })).toEqual({})
    const e = validateActionForm({ ...emptyActionForm(), name: 'Bad Name', trigger: 'held', held_minutes: 0.1, target: 'webhook', cooldown_seconds: -1 })
    expect(Object.keys(e).sort()).toEqual(['cooldown_seconds', 'held_minutes', 'hook_id', 'name'])
  })

  it('describes triggers, targets, causes and history tones', () => {
    expect(triggerText(action)).toBe('Held for 10m')
    expect(triggerText({ trigger: 'clear', held_seconds: 0 })).toBe('Clear')
    expect(targetText(action, 'door-hook')).toBe('Webhook door-hook')
    expect(targetText({ target: 'alert', hook_id: '', severity: 'critical' })).toBe('Alert (critical)')
    expect(causeText('ttl')).toBe('TTL expired')
    expect(historyTone({ active: true, verified: true })).toBe('ok')
    expect(historyTone({ active: false, verified: true })).toBe('gray')
    expect(historyTone({ active: true, verified: false })).toBe('danger')
  })
})
