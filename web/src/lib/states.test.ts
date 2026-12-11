import type { Schemas } from '@/api/client'
import {
  bodyFromForm, broadFilter, definitionKey, emptyStateForm, engineStrip, formFromState, parseJSON, readCurl, statePatternError, statesRefetchInterval, stateStatus, stateWarnings,
  validateStateForm, valueText, validStateName, visibilityTone, type AdminState,
} from './states'
import { statusColor } from './status'

const ok = { ...emptyStateForm, name: 'car.driving', filters: ['evt.car.>'] }

test('names follow the server grammar', () => {
  expect(validStateName('car.driving')).toBeNull()
  expect(validStateName('office-occupied')).toBeNull()
  expect(validStateName('a.b.c.d')).toBeNull()
  expect(validStateName('a.b.c.d.e')).not.toBeNull()
  expect(validStateName('Car')).not.toBeNull()
  expect(validStateName('pulse.x')).toMatch(/pulse/)
  expect(validStateName('')).not.toBeNull()
})

test('a valid definition has no errors', () => {
  expect(validateStateForm(ok, true)).toEqual({})
})

test('filters, initial, ttl and windows are checked', () => {
  expect(validateStateForm({ ...ok, filters: [] }, true).filters).toBeDefined()
  expect(validateStateForm({ ...ok, filters: ['foo.>'] }, true).filters).toMatch(/evt\./)
  expect(validateStateForm({ ...ok, filters: ['evt.pulse.state.>'] }, true).filters).toBeDefined()
  expect(validateStateForm({ ...ok, filters: Array(9).fill('evt.a.>') }, true).filters).toBeDefined()
  expect(validateStateForm({ ...ok, initial: '{' }, true).initial).toBeDefined()
  expect(validateStateForm({ ...ok, ttl_seconds: 5 }, true).ttl_seconds).toBeDefined()
  expect(validateStateForm({ ...ok, ttl_seconds: 60 }, true).ttl_seconds).toBeUndefined()
  const w = (name: string, d: number) => ({ name, duration_seconds: d, where: '', value: '', key: '' })
  const e = validateStateForm({ ...ok, windows: [w('n', 600), w('n', 90), w('Bad', 600)] }, true)
  expect(e['windows.1.name']).toBe('Duplicate name')
  expect(e['windows.1.duration_seconds']).toBeDefined()
  expect(e['windows.2.name']).toBeDefined()
  expect(validateStateForm({ ...ok, windows: Array(5).fill(0).map((_, i) => w('w' + i, 60)) }, true).windows).toBeDefined()
})

test('the name is not validated when editing', () => {
  expect(validateStateForm({ ...ok, name: 'pulse.x' }, false).name).toBeUndefined()
})

test('body round trips through the form', () => {
  const s = {
    id: '01', name: 'car.driving', description: 'd', filters: ['evt.car.>'], set: 'true', clear: 'false', value: '{driving: true}', initial: { driving: false },
    ttl_seconds: 60, visibility: 'public', public_times: true, change_events: false, backfill: 'replay', backfill_seconds: 3600, enabled: false,
    windows: [{ name: 'n', duration_seconds: 600, key: 'subject' }], version: 3,
  } as unknown as AdminState
  const body = bodyFromForm(formFromState(s))
  expect(body).toMatchObject({ name: 'car.driving', initial: { driving: false }, visibility: 'public', change_events: false, backfill: 'replay', backfill_seconds: 3600, enabled: false })
  expect(body.windows).toEqual([{ name: 'n', duration_seconds: 600, key: 'subject' }])
})

test('parseJSON and valueText', () => {
  expect(parseJSON('')).toEqual({ ok: true, value: null })
  expect(parseJSON('{"a":1}')).toEqual({ ok: true, value: { a: 1 } })
  expect(parseJSON('nope').ok).toBe(false)
  expect(valueText({ a: 'x'.repeat(100) }, 20)).toHaveLength(20)
  expect(valueText(undefined)).toBe('null')
})

test('read curl uses a token placeholder unless the state is publicly served', () => {
  expect(readCurl('https://events.example.com', 'car.driving', 'protected', true)).toContain('Authorization')
  expect(readCurl('https://events.example.com', 'car.driving', 'public', false)).toContain('Authorization')
  expect(readCurl('https://events.example.com', 'car.driving', 'public', true)).toBe('curl https://events.example.com/api/v1/states/car.driving')
})

test('warnings: public, protected with change events, replay', () => {
  expect(stateWarnings({ visibility: 'public', change_events: true, backfill: 'last' })).toHaveLength(1)
  expect(stateWarnings({ visibility: 'protected', change_events: true, backfill: 'last' })[0]).toMatch(/EVENTS/)
  expect(stateWarnings({ visibility: 'protected', change_events: false, backfill: 'last' })).toEqual([])
  expect(stateWarnings({ visibility: 'protected', change_events: false, backfill: 'replay' })).toHaveLength(1)
})

test('a state shows one status word with a tone', () => {
  const s = (enabled: boolean, backfilling: boolean, active: boolean) => ({ enabled, backfilling, current: { active } })
  expect(stateStatus(s(true, false, true))).toBe('active')
  expect(stateStatus(s(true, false, false))).toBe('cleared')
  expect(stateStatus(s(true, true, false))).toBe('backfilling')
  expect(stateStatus(s(false, true, true))).toBe('disabled')
  expect(['active', 'cleared', 'backfilling', 'disabled'].map((w) => statusColor(w))).toEqual(['ok', 'gray', 'warn', 'gray'])
  expect(visibilityTone('public')).toBe('info')
  expect(visibilityTone('protected')).toBe('gray')
})

describe('engineStrip', () => {
  const engine = {
    running: true, caught_up: true, lag_messages: 0, evaluated_total: 1204, eval_errors_total: 3, memory_bytes: 1.8 * 1024 ** 2,
    window_memory_bytes: 640 * 1024, eval_aborted_total: { budget: 2 },
  } as unknown as Schemas['StatesEngineHealth']
  const limits = { states: 14, max_states: 256, windows: 9, max_windows: 64, public: false } as Schemas['StateLimits']
  it('reports engine, definitions, memory and errors from the API', () => {
    const [e, d, m, err] = engineStrip(engine, limits, [{ current: { errors: 3 } }, { current: { errors: 0 } }] as Schemas['AdminState'][])
    expect(e).toMatchObject({ title: 'Engine', tone: 'warn', value: 'Running · lag 0 messages', meta: '1,204 events evaluated since start' })
    expect(d).toMatchObject({ value: '14 of 256 states', meta: '9 windows of 64 · public reads off', plain: true })
    expect(m).toMatchObject({ value: '1.8 MiB', meta: 'windows 640.0 KiB' })
    expect(err).toMatchObject({ tone: 'warn', value: '3 since start', meta: '1 state affected · 2 aborted' })
  })
  it('shows a quiet strip without errors and placeholders while loading', () => {
    const quiet = engineStrip({ ...engine, eval_errors_total: 0, eval_aborted_total: {} }, limits, [])
    expect(quiet[3]).toMatchObject({ tone: 'ok', value: 'None since start', meta: 'no state affected' })
    expect(quiet[0].tone).toBe('ok')
    const loading = engineStrip(undefined, undefined, [])
    expect(loading.map((i) => i.tone)).toEqual(['gray', 'gray', 'gray', 'gray'])
    expect(loading[1].value).toBe('—')
  })
})

test('statePatternError follows the server grammar for state grants', () => {
  for (const ok of ['car.driving', 'car.*', 'home.>', '>', '*', 'a-b.c_d.e.f', '']) expect(statePatternError(ok), ok).toBeNull()
  expect(statePatternError('a.>.b')).toMatch("'>' must be the last")
  expect(statePatternError('a.b.c.d.e')).toMatch('At most 4')
  expect(statePatternError('Car.driving')).toMatch('Invalid token "Car"')
  expect(statePatternError('car..x')).toMatch('Empty token')
  expect(statePatternError('car.')).toMatch('Empty token')
  expect(statePatternError('$sys')).toMatch('Invalid token')
  expect(statePatternError('a'.repeat(129))).toMatch('128 bytes')
})

test('broadFilter flags filters that match every domain', () => {
  for (const f of ['evt.>', 'evt.*.door', 'evt.*.>', 'evt.*']) expect(broadFilter(f), f).toBe(true)
  for (const f of ['evt.home.>', 'evt.home.*.open', 'evt.car.ignition.on']) expect(broadFilter(f), f).toBe(false)
})

test('statesRefetchInterval slows down once more than the first page is loaded', () => {
  expect(statesRefetchInterval(0)).toBe(10_000)
  expect(statesRefetchInterval(1)).toBe(10_000)
  expect(statesRefetchInterval(3)).toBe(60_000)
})

test('definitionKey changes with anything the dry run evaluates', () => {
  const a = { ...emptyStateForm, filters: ['evt.car.>'], set: 'true' }
  expect(definitionKey(a)).toBe(definitionKey({ ...a }))
  expect(definitionKey({ ...a, set: 'false' })).not.toBe(definitionKey(a))
  expect(definitionKey({ ...a, windows: [{ name: 'w', duration_seconds: 600, where: '', value: '', key: '' }] })).not.toBe(definitionKey(a))
  expect(definitionKey({ ...a, name: '' })).toBe(definitionKey({ ...a, name: 'test' }))
})
