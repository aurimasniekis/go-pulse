import { useCallback, useEffect, useReducer, useRef, useState } from 'react'
import type { EventDTO } from '@/api/client'
import { clearTail, DEFAULT_LIMIT, emptyTail, heldCount, ingest, release, tailParams, type Incoming, type Notice, type TailFilters, type TailState } from './tail'

export type TailStatus = 'idle' | 'connecting' | 'live' | 'reconnecting' | 'error'

type Action = { type: 'ingest'; items: Incoming[]; hold: boolean } | { type: 'release' } | { type: 'clear' } | { type: 'reset' }

function reduce(s: TailState, a: Action): TailState {
  switch (a.type) {
    case 'ingest':
      return ingest(s, a.items, a.hold)
    case 'release':
      return release(s)
    case 'clear':
      return clearTail(s)
    case 'reset':
      return emptyTail
  }
}

export interface EventSourceLike {
  readyState: number
  onopen: ((e: Event) => void) | null
  onerror: ((e: Event) => void) | null
  addEventListener(type: string, fn: (m: MessageEvent<string>) => void): void
  close(): void
}

export const tailUrl = (filters: TailFilters, fromSeq?: number) => `/api/admin/v1/tail?${tailParams(filters, fromSeq)}`

const CLOSED = 2

/**
 * One live tail connection and its list. Events are buffered and shown at most 4 times a second; while `hold` is
 * set (paused, or frozen under the pointer) they pile up unseen instead of being dropped, and appear when it clears.
 * EventSource reconnects by itself and resumes through Last-Event-ID; after a stop or a failure `start({ fill: true })`
 * replays from the last sequence seen (from_seq).
 */
export function useTail({ hold, create = (url) => new EventSource(url) }: { hold: boolean; create?: (url: string) => EventSourceLike }) {
  const [state, dispatch] = useReducer(reduce, emptyTail)
  const [status, setStatus] = useState<TailStatus>('idle')
  const [rate, setRate] = useState(0)
  const [dropped, setDropped] = useState(0)
  const [limit, setLimit] = useState(DEFAULT_LIMIT)
  const [error, setError] = useState<string>()
  const [seen, setSeen] = useState(0)
  const src = useRef<EventSourceLike | null>(null)
  const pending = useRef<Incoming[]>([])
  const holdRef = useRef(hold)
  const counter = useRef(0)
  const seenSeq = useRef(0)
  holdRef.current = hold

  const flush = useCallback(() => {
    if (pending.current.length === 0) return
    const items = pending.current
    pending.current = []
    dispatch({ type: 'ingest', items, hold: holdRef.current })
  }, [])

  useEffect(() => {
    if (!hold) dispatch({ type: 'release' })
  }, [hold])

  useEffect(() => {
    const f = setInterval(flush, 250)
    const m = setInterval(() => {
      setRate(counter.current)
      counter.current = 0
    }, 1000)
    return () => {
      clearInterval(f)
      clearInterval(m)
      src.current?.close()
    }
  }, [flush])

  const stop = useCallback(() => {
    src.current?.close()
    src.current = null
    flush()
    setStatus('idle')
  }, [flush])

  /** Connects. `fill` replays from the last sequence seen; `reset` forgets the list and that sequence first. */
  const start = useCallback(
    (filters: TailFilters, opts: { fill?: boolean; reset?: boolean } = {}) => {
      src.current?.close()
      flush()
      if (opts.reset) {
        dispatch({ type: 'reset' })
        pending.current = []
        seenSeq.current = 0
        setSeen(0)
        setDropped(0)
      }
      setError(undefined)
      const es = create(tailUrl(filters, opts.fill && seenSeq.current > 0 ? seenSeq.current + 1 : undefined))
      src.current = es
      setStatus('connecting')
      es.onopen = () => setStatus('live')
      es.onerror = () => {
        if (src.current !== es) return
        setStatus(es.readyState === CLOSED ? 'error' : 'reconnecting')
      }
      es.addEventListener('event', (m) => {
        if (src.current !== es) return
        const event = JSON.parse(m.data) as EventDTO
        counter.current++
        if (event.seq > seenSeq.current) {
          seenSeq.current = event.seq
          setSeen(event.seq)
        }
        pending.current.push({ type: 'event', event })
      })
      es.addEventListener('notice', (m) => {
        if (src.current !== es) return
        const notice = JSON.parse(m.data) as Notice
        if (notice.reason.startsWith('error')) {
          es.close()
          flush()
          setError(notice.reason)
          setStatus('error')
          return
        }
        if (notice.rate > 0) setLimit(notice.rate)
        setDropped((d) => d + (notice.dropped || 0))
        pending.current.push({ type: 'notice', notice, at: Date.now() })
      })
    },
    [create, flush],
  )

  const clear = useCallback(() => {
    pending.current = []
    dispatch({ type: 'clear' })
  }, [])

  return { rows: state.rows, newCount: heldCount(state), status, rate, dropped, limit, error, seenSeq: seen, start, stop, clear }
}
