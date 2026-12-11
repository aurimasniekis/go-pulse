import { describe, expect, it } from 'vitest'
import { replayFilterFromQuery, replayPercent, replayReason } from './replay'

describe('replay filter', () => {
  it('carries the filters and the time range over', () => {
    expect(
      replayFilterFromQuery({ subject: ['evt.a.>'], type: 'a.b.c.v1', header: ['k=v=w', 'bad'], contains: 'x', json_path: 'a.b', json_value: '1', start_time: '2026-12-10T00:00:00Z', end_time: '2026-12-11T00:00:00Z' }),
    ).toEqual({ subjects: ['evt.a.>'], type: 'a.b.c.v1', headers: { k: 'v=w' }, contains: 'x', json_path: 'a.b', json_value: '1', start_time: '2026-12-10T00:00:00Z', end_time: '2026-12-11T00:00:00Z' })
  })

  it('reads the sequence bounds in the replay direction, oldest first', () => {
    expect(replayFilterFromQuery({ dir: 'forward', start_seq: 10, to_seq: 20 })).toEqual({ start_seq: 10, to_seq: 20 })
    expect(replayFilterFromQuery({ dir: 'forward', start_seq: 10, start_time: '2026-12-10T00:00:00Z' })).toEqual({ start_time: '2026-12-10T00:00:00Z' })
    // newest first, "start at seq" is the newest event wanted: it bounds the replay from above
    expect(replayFilterFromQuery({ start_seq: 50, to_seq: 80 })).toEqual({ to_seq: 50 })
    expect(replayFilterFromQuery({})).toEqual({})
  })

  it('reports progress against the cap and explains why a job ended', () => {
    expect(replayPercent({ sent: 30, failed: 20, max_events: 100, state: 'running' })).toBe(50)
    expect(replayPercent({ sent: 300, failed: 0, max_events: 100, state: 'running' })).toBe(100)
    expect(replayReason('max_events')).toContain('event cap')
    expect(replayReason('')).toBe('')
  })
})
