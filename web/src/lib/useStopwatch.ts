import { useEffect, useRef, useState } from 'react'

/**
 * Seconds spent `running`, summed over the runs since `resetKey` last changed (the browser's clock: the API reports no
 * scan time). Ticks about 5 times a second while running.
 */
export function useStopwatch(running: boolean, resetKey: string): number {
  const [ms, setMs] = useState(0)
  const acc = useRef(0)
  const t0 = useRef<number | null>(null)
  useEffect(() => {
    acc.current = 0
    t0.current = running ? performance.now() : null
    setMs(0)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [resetKey])
  useEffect(() => {
    if (!running) return
    t0.current = performance.now()
    const id = setInterval(() => setMs(acc.current + performance.now() - (t0.current ?? performance.now())), 200)
    return () => {
      clearInterval(id)
      if (t0.current !== null) {
        acc.current += performance.now() - t0.current
        t0.current = null
        setMs(acc.current)
      }
    }
  }, [running])
  return ms / 1000
}
