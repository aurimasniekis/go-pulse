import { describe, expect, it } from 'vitest'
import type { EventDTO } from '@/api/client'
import { activeFilterCount, eventCurl, eventsNDJSON, filterByValue, scanProgress, stepIndex } from './explorer'

describe('scanProgress', () => {
  const page = { first_seq: 1, last_seq: 1000, scanned_seq: 750 }
  it('measures a newest-first scan from the stream end down to scanned_seq', () => {
    expect(scanProgress({ ...page, scanned_seq: 750 }, {})).toEqual({ covered: 251, total: 1000, percent: 25, scannedSeq: 750 })
  })
  it('starts at start_seq when set', () => {
    expect(scanProgress({ ...page, scanned_seq: 250 }, { start_seq: 500 })).toMatchObject({ covered: 251, total: 500, percent: 50 })
  })
  it('measures an oldest-first scan upwards', () => {
    expect(scanProgress({ ...page, scanned_seq: 400 }, { dir: 'forward' })).toMatchObject({ covered: 400, total: 1000, percent: 40 })
    expect(scanProgress({ ...page, scanned_seq: 600 }, { dir: 'forward', start_seq: 501 })).toMatchObject({ covered: 100, total: 500, percent: 20 })
  })
  it('knows nothing when nothing was scanned or the stream is empty', () => {
    expect(scanProgress({ ...page, scanned_seq: 0 }, {})).toBeUndefined()
    expect(scanProgress({ first_seq: 0, last_seq: 0, scanned_seq: 0 }, {})).toBeUndefined()
    expect(scanProgress(undefined, {})).toBeUndefined()
  })
  it('treats to_seq as a ceiling newest first', () => {
    expect(scanProgress({ ...page, scanned_seq: 421 }, { to_seq: 520 })).toMatchObject({ covered: 100, total: 520, percent: 19 })
    expect(scanProgress({ ...page, scanned_seq: 250 }, { start_seq: 800, to_seq: 500 })).toMatchObject({ covered: 251, total: 500, percent: 50 })
    expect(scanProgress({ ...page, scanned_seq: 250 }, { start_seq: 500, to_seq: 800 })).toMatchObject({ covered: 251, total: 500, percent: 50 })
  })
  it('ends at to_seq oldest first', () => {
    expect(scanProgress({ ...page, scanned_seq: 600 }, { dir: 'forward', to_seq: 600 })).toMatchObject({ total: 600, percent: 100 })
  })
  it('has no share under a time bound, only the last scanned sequence', () => {
    expect(scanProgress({ ...page, scanned_seq: 750 }, { start_time: '2026-03-01T00:00:00Z' })).toEqual({ covered: 0, total: 0, scannedSeq: 750 })
    expect(scanProgress({ ...page, scanned_seq: 750 }, { dir: 'forward', end_time: '2026-03-01T00:00:00Z' })?.percent).toBeUndefined()
  })
  it('never exceeds 100 %', () => {
    expect(scanProgress({ ...page, scanned_seq: 1 }, { start_seq: 5000 })?.percent).toBe(100)
  })
})

describe('exports', () => {
  const e = { stream: 'EVENTS', seq: 3, subject: "evt.a.b.c", stream_time: '2026-03-01T10:00:00Z', headers: {}, data: '{}', encoding: 'utf8', size: 2, subject_valid: true, untyped: true } satisfies EventDTO
  it('writes one JSON object per line', () => {
    const out = eventsNDJSON([e, { ...e, seq: 4 }])
    expect(out.endsWith('\n')).toBe(true)
    expect(out.trim().split('\n').map((l) => (JSON.parse(l) as EventDTO).seq)).toEqual([3, 4])
    expect(eventsNDJSON([])).toBe('')
  })
  it('builds a curl with a placeholder token and the public URL', () => {
    const c = eventCurl(e, 'https://pulse.example.com/')
    expect(c).toContain('https://pulse.example.com/api/v1/events')
    expect(c).toContain('Bearer $PULSE_TOKEN')
    expect(c).toContain('subject=evt.a.b.c')
    expect(c).toContain('seq=3')
    expect(c).toContain('limit=1')
    expect(c).not.toMatch(/cookie|session/i)
    expect(eventCurl(e, '')).toContain('https://events.example.com/api/v1/events')
  })
})

describe('filterByValue', () => {
  it('replaces single filters, appends headers once and drops the focus', () => {
    expect(filterByValue({ subject: ['evt.x.>'], focus: 5 }, 'subject', 'evt.a.b.c')).toEqual({ subject: ['evt.a.b.c'] })
    expect(filterByValue({ type: 'old' }, 'type', 'new.t.a.v1')).toEqual({ type: 'new.t.a.v1' })
    expect(filterByValue({ header: ['a=1'] }, 'header', 'b=2')).toEqual({ header: ['a=1', 'b=2'] })
    expect(filterByValue({ header: ['a=1'] }, 'header', 'a=1')).toEqual({ header: ['a=1'] })
    expect(filterByValue({}, 'payload', 'badge-')).toEqual({ contains: 'badge-' })
  })
})

describe('stepIndex and counts', () => {
  it('clamps', () => {
    expect(stepIndex(-1, 1, 3)).toBe(0)
    expect(stepIndex(-1, -1, 3)).toBe(2)
    expect(stepIndex(2, 1, 3)).toBe(2)
    expect(stepIndex(0, -1, 3)).toBe(0)
    expect(stepIndex(1, 1, 0)).toBe(-1)
  })
  it('counts filters, not the stream or the order', () => {
    expect(activeFilterCount({ stream: 'S', dir: 'forward' })).toBe(0)
    expect(activeFilterCount({ subject: ['a'], type: 't', header: ['a=1'], start_time: '2026-03-01T00:00:00Z' })).toBe(4)
  })
})
