import { describe, expect, it } from 'vitest'
import type { EventDTO } from '@/api/client'
import { clearTail, gapHeadline, gapReason, emptyTail, eventRows, gapText, heldCount, ingest, jumpSearch, MAX_ROWS, parseTailSearch, release, tailFilterErrors, tailParams, type Incoming, type TailRow } from './tail'

const ev = (seq: number, stream = 'EVENTS'): Incoming => ({ type: 'event', event: { stream, seq, subject: 'evt.a', stream_time: '2026-01-01T00:00:00Z' } as EventDTO })
const notice = (dropped: number, reason = 'rate'): Incoming => ({ type: 'notice', at: 1, notice: { dropped, reason, rate: 200 } })
const seqs = (rows: TailRow[]) => eventRows(rows).map((e) => e.seq)

describe('ingest', () => {
  it('shows new events newest first', () => {
    const s = ingest(emptyTail, [ev(1), ev(2), ev(3)], false)
    expect(seqs(s.rows)).toEqual([3, 2, 1])
    expect(s.lastSeq).toBe(3)
  })

  it('pause then resume loses no events', () => {
    let s = ingest(emptyTail, [ev(1), ev(2)], false)
    s = ingest(s, [ev(3), ev(4)], true)
    s = ingest(s, [ev(5)], true)
    expect(seqs(s.rows)).toEqual([2, 1]) // the shown list did not move
    expect(heldCount(s)).toBe(3)
    s = release(s)
    expect(seqs(s.rows)).toEqual([5, 4, 3, 2, 1])
    expect(heldCount(s)).toBe(0)
  })

  it('a batch after the hold ends releases the backlog first, keeping the order', () => {
    let s = ingest(emptyTail, [ev(1)], false)
    s = ingest(s, [ev(2), ev(3)], true)
    s = ingest(s, [ev(4)], false)
    expect(seqs(s.rows)).toEqual([4, 3, 2, 1])
  })

  it('skips an event it already has (a reconnect or a fill that repeats)', () => {
    let s = ingest(emptyTail, [ev(1), ev(2)], false)
    s = ingest(s, [ev(2), ev(3)], false)
    expect(seqs(s.rows)).toEqual([3, 2, 1])
  })

  it('turns a sampling notice into a gap row where it happened', () => {
    const s = ingest(emptyTail, [ev(1), notice(40), ev(9)], false)
    expect(s.rows.map((r) => r.kind)).toEqual(['event', 'gap', 'event'])
    const gap = s.rows[1]
    expect(gap.kind === 'gap' && gapText(gap)).toBe('40 events sampled out (rate limit 200/s)')
    expect(gap.kind === 'gap' && [gapHeadline(gap), gapReason(gap)]).toEqual(['40 events sampled out', 'rate limit'])
  })

  it('names a slow browser and ignores empty and error notices', () => {
    const s = ingest(emptyTail, [notice(3, 'slow_client'), notice(0), notice(5, 'error: boom')], false)
    expect(s.rows).toHaveLength(1)
    const gap = s.rows[0]
    expect(gap.kind === 'gap' && gapText(gap)).toContain('the browser fell behind')
  })

  it('holds gap rows too, without counting them as new events', () => {
    const s = ingest(emptyTail, [ev(1), notice(7)], true)
    expect(heldCount(s)).toBe(1)
    expect(release(s).rows.map((r) => r.kind)).toEqual(['gap', 'event'])
  })

  it('caps the shown rows, and keeps a held backlog to the cap with one honest gap row', () => {
    const many = Array.from({ length: MAX_ROWS + 50 }, (_, i) => ev(i + 1))
    const s = ingest(emptyTail, many, true)
    expect(s.held).toHaveLength(MAX_ROWS)
    expect(s.lost).toBe(50)
    expect(heldCount(s)).toBe(MAX_ROWS + 50)
    const r = release(s)
    expect(r.rows).toHaveLength(MAX_ROWS)
    expect(ingest(emptyTail, many, false).rows).toHaveLength(MAX_ROWS)
    const small = release({ ...ingest(emptyTail, [ev(1), ev(2)], true), lost: 4 })
    const gap = small.rows[2]
    expect(gap.kind === 'gap' && gapText(gap)).toContain('4 more events')
  })

  it('keeps the count of a sampling gap row trimmed from the hold', () => {
    const items = [notice(30), ...Array.from({ length: MAX_ROWS }, (_, i) => ev(i + 1))]
    const s = ingest(emptyTail, items, true)
    expect(s.held).toHaveLength(MAX_ROWS)
    expect(s.lost).toBe(30)
  })

  it('clear keeps the last sequence', () => {
    const s = clearTail(ingest(emptyTail, [ev(1), ev(2)], false))
    expect(s.rows).toEqual([])
    expect(seqs(ingest(s, [ev(2), ev(3)], false).rows)).toEqual([3])
  })
})

describe('filters', () => {
  it('builds the tail query, with from_seq only for a fill', () => {
    expect(tailParams({}).toString()).toBe('stream=EVENTS')
    const qs = tailParams({ stream: 'S', subject: ['a.>', 'b'], type: 't', header: ['x=1'], contains: 'red', json_path: 'n', json_value: '2' }, 11)
    expect(qs.getAll('subject')).toEqual(['a.>', 'b'])
    expect(qs.get('stream')).toBe('S')
    expect(qs.get('header')).toBe('x=1')
    expect(qs.get('json_value')).toBe('2')
    expect(qs.get('from_seq')).toBe('11')
    expect(tailParams({}, 0).has('from_seq')).toBe(false)
  })

  it('keeps only the tail filters from a URL', () => {
    expect(parseTailSearch({ subject: 'a', type: 't', focus: '3', start_seq: '9', dir: 'forward', header: ['k=v'] })).toEqual({ subject: ['a'], type: 't', header: ['k=v'] })
  })

  it('finds what the server would refuse', () => {
    expect(tailFilterErrors({ header: ['novalue'] }).header).toBeTruthy()
    expect(tailFilterErrors({ header: ['k=v'] })).toEqual({})
    expect(tailFilterErrors({ json_path: 'a' }).json).toBeTruthy()
    expect(tailFilterErrors({ json_value: '1' }).json).toBeTruthy()
    expect(tailFilterErrors({ json_path: 'a', json_value: '1' })).toEqual({})
  })
})

describe('jumpSearch', () => {
  it('opens the event in place with the filters and a ceiling just above it', () => {
    expect(jumpSearch({ subject: ['evt.a.>'], type: 't' }, { stream: 'EVENTS', seq: 500 })).toEqual({ subject: ['evt.a.>'], type: 't', to_seq: 520, focus: 500 })
    expect(jumpSearch({ stream: 'S' }, { stream: 'S', seq: 5 })).toEqual({ stream: 'S', to_seq: 25, focus: 5 })
  })
})
