import { describe, expect, it } from 'vitest'
import { describeRange, fromLocalInput, inRange, normalizeInstant, presetFor, presetRange, rangeError, toLocalInput } from './range'

const now = Date.parse('2026-03-01T12:00:00Z')

describe('range', () => {
  it('builds relative presets as an open-ended range', () => {
    expect(presetRange('1h', now)).toEqual({ start: '2026-03-01T11:00:00.000Z' })
    expect(presetRange('any', now)).toEqual({})
    expect(presetRange('custom', now)).toEqual({})
  })

  it('normalizes instants', () => {
    expect(normalizeInstant('2026-03-01T12:00:00+02:00')).toBe('2026-03-01T10:00:00.000Z')
    expect(normalizeInstant('nope')).toBeUndefined()
    expect(normalizeInstant('')).toBeUndefined()
    expect(normalizeInstant(5)).toBeUndefined()
  })

  it('round-trips a local datetime input', () => {
    const iso = '2026-03-01T12:34:56.000Z'
    expect(fromLocalInput(toLocalInput(iso))).toBe(iso)
    expect(toLocalInput(undefined)).toBe('')
    expect(fromLocalInput('')).toBeUndefined()
  })

  it('rejects an end before the start, in both directions of reading', () => {
    expect(rangeError({ start: '2026-03-02T00:00:00Z', end: '2026-03-01T00:00:00Z' })).toMatch(/before the start/)
    expect(rangeError({ start: '2026-03-01T00:00:00Z', end: '2026-03-02T00:00:00Z' })).toBeNull()
    expect(rangeError({ end: '2026-03-02T00:00:00Z' })).toBeNull()
  })

  it('recognises a preset again from its start', () => {
    expect(presetFor({}, now)).toBe('any')
    expect(presetFor(presetRange('24h', now), now)).toBe('24h')
    expect(presetFor({ start: '2026-03-01T11:00:00.000Z', end: '2026-03-01T11:30:00.000Z' }, now)).toBe('custom')
    expect(presetFor({ end: '2026-03-01T11:30:00.000Z' }, now)).toBe('custom')
  })

  it('filters by an inclusive range with open ends', () => {
    const r = { start: '2026-03-01T10:00:00Z', end: '2026-03-01T11:00:00Z' }
    expect(inRange('2026-03-01T10:00:00Z', r)).toBe(true)
    expect(inRange('2026-03-01T11:00:00Z', r)).toBe(true)
    expect(inRange('2026-03-01T11:00:01Z', r)).toBe(false)
    expect(inRange('2026-03-01T09:59:59Z', r)).toBe(false)
    expect(inRange('2020-01-01T00:00:00Z', { end: r.end })).toBe(true)
    expect(inRange('bad', r)).toBe(false)
  })

  it('describes a range', () => {
    expect(describeRange({})).toBe('any time')
    expect(describeRange({ start: '2026-03-01T10:00:00Z' })).toMatch(/^since /)
    expect(describeRange({ end: '2026-03-01T10:00:00Z' })).toMatch(/^until /)
    expect(describeRange({ start: '2026-03-01T10:00:00Z', end: '2026-03-01T11:00:00Z' })).toContain('→')
  })
})
