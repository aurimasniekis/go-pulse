import { fireEvent, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import { ReplayModal } from './ReplayModal'

const start = vi.fn()
const cancel = vi.fn()
let jobs: unknown[] = []

vi.mock('@/api/queries', () => ({
  useOutboundHooks: () => ({ data: [{ id: 'hook1', name: 'backfill', filter: 'evt.home.>', paused: false }, { id: 'hook2', name: 'old', filter: 'evt.>', paused: true }] }),
  useReplays: () => ({ data: jobs }),
  useReplayMutations: () => ({ start: { mutate: start, isPending: false }, cancel: { mutate: cancel, isPending: false, variables: undefined } }),
}))

const job = (over: Record<string, unknown>) => ({
  id: 'job1', hook_id: 'hook1', state: 'running', filter: {}, max_events: 100, rate: 10, scanned: 500, sent: 20, failed: 5, skipped: 1,
  created_by: 'admin', created_at: '2026-12-11T10:00:00Z', updated_at: '2026-12-11T10:00:01Z', ...over,
})

describe('ReplayModal', () => {
  beforeEach(() => {
    start.mockReset()
    cancel.mockReset()
    jobs = []
  })

  it('starts a replay of the Explorer filters oldest first, with the cap and the rate', async () => {
    renderWithTheme(<ReplayModal opened onClose={() => {}} hookId="hook1" query={{ subject: ['evt.home.door.>'], type: 'a.b.c.v1', header: ['k=v'], start_time: '2026-12-10T00:00:00Z', start_seq: 50 }} />)
    fireEvent.change(await screen.findByLabelText(/Event cap/), { target: { value: '250' } })
    fireEvent.click(screen.getByRole('button', { name: 'Start replay' }))
    await waitFor(() => expect(start).toHaveBeenCalled())
    expect(start.mock.calls[0][0]).toEqual({
      filter: { subjects: ['evt.home.door.>'], type: 'a.b.c.v1', headers: { k: 'v' }, start_time: '2026-12-10T00:00:00Z', to_seq: 50 },
      max_events: 250,
      rate: 10,
    })
  })

  it('needs a hook, and skips paused ones', async () => {
    renderWithTheme(<ReplayModal opened onClose={() => {}} />)
    expect(await screen.findByRole('button', { name: 'Start replay' })).toBeDisabled()
  })

  it('shows progress of a running job, cancels it, and blocks a second start', async () => {
    jobs = [job({}), job({ id: 'job0', state: 'completed', reason: 'max_events', sent: 100, failed: 0 })]
    renderWithTheme(<ReplayModal opened onClose={() => {}} hookId="hook1" />)
    const rows = await screen.findAllByTestId('replay-job')
    expect(rows).toHaveLength(2)
    expect(rows[0]).toHaveTextContent('sent 20')
    expect(rows[0]).toHaveTextContent('failed 5')
    expect(rows[1]).toHaveTextContent('stopped at the event cap')
    expect(screen.getByRole('button', { name: 'A replay is running' })).toBeDisabled()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel replay job1' }))
    expect(cancel.mock.calls[0][0]).toBe('job1')
    expect(screen.queryByRole('button', { name: 'Cancel replay job0' })).toBeNull()
  })
})
