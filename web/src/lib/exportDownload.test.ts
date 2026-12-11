import { describe, expect, it } from 'vitest'
import { countExported, exportQueryString, parseTruncation, truncationMessage } from './exportDownload'

describe('export', () => {
  it('builds the query from the applied filters only', () => {
    const qs = exportQueryString({ stream: 'EVENTS', subject: ['evt.a.>', 'evt.b.>'], dir: 'forward', header: ['k=v'], focus: 9, limit: 100, contains: 'x y' }, 'csv', 500)
    const p = new URLSearchParams(qs)
    expect(p.getAll('subject')).toEqual(['evt.a.>', 'evt.b.>'])
    expect(p.get('dir')).toBe('forward')
    expect(p.get('format')).toBe('csv')
    expect(p.get('max')).toBe('500')
    expect(p.get('contains')).toBe('x y')
    expect(p.has('focus')).toBe(false)
    expect(p.has('limit')).toBe(false)
  })

  it('reads the truncation marker of both formats', () => {
    const nd = '{"seq":1}\n{"_pulse_export":{"truncated":true,"reason":"events","exported":10000,"last_seq":42,"max":10000}}\n'
    expect(parseTruncation(nd, 'ndjson')).toEqual({ reason: 'events', exported: 10000, lastSeq: 42, max: 10000 })
    expect(parseTruncation('{"seq":1}\n', 'ndjson')).toBeNull()
    const csv = 'seq,subject\n1,evt.a\n# truncated: reason=bytes exported=3 last_seq=7 max=10000\n'
    expect(parseTruncation(csv, 'csv')).toEqual({ reason: 'bytes', exported: 3, lastSeq: 7, max: 10000 })
    expect(parseTruncation('seq,subject\n1,evt.a\n', 'csv')).toBeNull()
  })

  it('counts events and words the cap message with how to continue', () => {
    expect(countExported('{"seq":1}\n{"seq":2}\n', 'ndjson', null)).toBe(2)
    expect(countExported('seq\n1\n2\n', 'csv', null)).toBe(2)
    expect(countExported('whatever', 'csv', { reason: 'events', exported: 5, lastSeq: 9, max: 5 })).toBe(5)
    const t = { reason: 'events' as const, exported: 10000, lastSeq: 42, max: 10000 }
    expect(truncationMessage(t, 'forward')).toBe('Export stopped at the event cap after 10,000 events; there may be more. Continue with From seq 43.')
    expect(truncationMessage(t, 'backward')).toContain('Start at seq 41')
  })
})
