import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { EventDTO } from '@/api/client'
import { eventRows } from './tail'
import { useTail, type EventSourceLike } from './useTail'

class Fake implements EventSourceLike {
  static all: Fake[] = []
  readyState = 0
  onopen: ((e: Event) => void) | null = null
  onerror: ((e: Event) => void) | null = null
  listeners: Record<string, (m: MessageEvent<string>) => void> = {}
  constructor(public url: string) {
    Fake.all.push(this)
  }
  addEventListener(t: string, fn: (m: MessageEvent<string>) => void) {
    this.listeners[t] = fn
  }
  close() {
    this.readyState = 2
  }
  open() {
    this.readyState = 1
    this.onopen?.(new Event('open'))
  }
  send(seq: number) {
    this.listeners.event({ data: JSON.stringify({ stream: 'EVENTS', seq, subject: 's', stream_time: '2026-01-01T00:00:00Z' } satisfies Partial<EventDTO>) } as MessageEvent<string>)
  }
  notice(n: object) {
    this.listeners.notice({ data: JSON.stringify(n) } as MessageEvent<string>)
  }
}
const create = (url: string) => new Fake(url)
const tick = (ms = 300) => act(() => void vi.advanceTimersByTime(ms))
const seqs = (r: ReturnType<typeof useTail>) => eventRows(r.rows).map((e) => e.seq)

beforeEach(() => {
  Fake.all = []
  vi.useFakeTimers()
})
afterEach(() => vi.useRealTimers())

describe('useTail', () => {
  it('keeps every event that arrives while held, and shows them on release', () => {
    const { result, rerender } = renderHook(({ hold }) => useTail({ hold, create }), { initialProps: { hold: false } })
    act(() => result.current.start({}))
    const es = Fake.all[0]
    act(() => es.open())
    expect(result.current.status).toBe('live')
    act(() => [1, 2].forEach((n) => es.send(n)))
    tick()
    expect(seqs(result.current)).toEqual([2, 1])

    rerender({ hold: true })
    act(() => [3, 4, 5].forEach((n) => es.send(n)))
    tick()
    expect(seqs(result.current)).toEqual([2, 1])
    expect(result.current.newCount).toBe(3)
    act(() => es.send(6))
    tick()
    expect(result.current.newCount).toBe(4)

    rerender({ hold: false })
    expect(seqs(result.current)).toEqual([6, 5, 4, 3, 2, 1])
    expect(result.current.newCount).toBe(0)
  })

  it('reports sampling as a gap row, the meter total and the server limit', () => {
    const { result } = renderHook(() => useTail({ hold: false, create }))
    act(() => result.current.start({}))
    act(() => {
      Fake.all[0].send(1)
      Fake.all[0].notice({ dropped: 30, reason: 'rate', rate: 100 })
    })
    tick()
    expect(result.current.rows.map((r) => r.kind)).toEqual(['gap', 'event'])
    expect(result.current.dropped).toBe(30)
    expect(result.current.limit).toBe(100)
  })

  it('shows a reconnect, and a failed connection', () => {
    const { result } = renderHook(() => useTail({ hold: false, create }))
    act(() => result.current.start({}))
    const es = Fake.all[0]
    act(() => es.open())
    act(() => es.onerror?.(new Event('error'))) // readyState stays open-ish: the browser retries
    expect(result.current.status).toBe('reconnecting')
    es.readyState = 2
    act(() => es.onerror?.(new Event('error')))
    expect(result.current.status).toBe('error')
    act(() => result.current.start({}))
    act(() => Fake.all[1].notice({ dropped: 0, reason: 'error: no such stream', rate: 0 }))
    expect(result.current.status).toBe('error')
    expect(result.current.error).toContain('no such stream')
  })

  it('fills the gap from the last sequence seen after a stop', () => {
    const { result } = renderHook(() => useTail({ hold: false, create }))
    act(() => result.current.start({ stream: 'S', subject: ['a.>'] }))
    act(() => [7, 8, 9].forEach((n) => Fake.all[0].send(n)))
    act(() => result.current.stop()) // events not yet flushed are kept
    expect(result.current.status).toBe('idle')
    expect(seqs(result.current)).toEqual([9, 8, 7])
    expect(result.current.seenSeq).toBe(9)
    act(() => result.current.start({ stream: 'S', subject: ['a.>'] }, { fill: true }))
    const url = new URL(Fake.all[1].url, 'http://x')
    expect(url.searchParams.get('from_seq')).toBe('10')
    expect(url.searchParams.get('stream')).toBe('S')
    act(() => [9, 10, 11].forEach((n) => Fake.all[1].send(n))) // 9 repeats and is skipped
    tick()
    expect(seqs(result.current)).toEqual([11, 10, 9, 8, 7])
    // a plain start is live only; a reset forgets the list
    act(() => result.current.start({}))
    expect(new URL(Fake.all[2].url, 'http://x').searchParams.has('from_seq')).toBe(false)
    act(() => result.current.start({}, { reset: true }))
    expect(result.current.rows).toEqual([])
    expect(result.current.seenSeq).toBe(0)
  })
})
