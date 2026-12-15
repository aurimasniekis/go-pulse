import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import { DeleteEventsModal, matchesEverything } from './DeleteEventsModal'

const post = vi.fn()

vi.mock('@/api/client', async (orig) => ({
  ...(await orig<typeof import('@/api/client')>()),
  admin: { POST: (...a: unknown[]) => post(...a) },
}))

const ok = (data: unknown) => ({ data, response: { status: 200 } })
const preview = { events: 12, subjects_total: 2, truncated: false, subjects: [{ subject: 'evt.home.door.front', stored: 9, deleted: 9 }, { subject: 'evt.home.door.back', stored: 3, deleted: 3 }] }

const open = (filter = 'evt.home.door.>', selfPath?: string) =>
  renderWithTheme(
    <QueryClientProvider client={new QueryClient()}>
      <DeleteEventsModal opened onClose={() => {}} filter={filter} selfPath={selfPath} />
    </QueryClientProvider>,
  )
const previewIt = async () => {
  fireEvent.click(screen.getByRole('button', { name: 'Preview' }))
  await screen.findByTestId('delete-preview')
}

describe('matchesEverything', () => {
  it('is true only for wildcards after evt', () => {
    expect(matchesEverything('evt.>')).toBe(true)
    expect(matchesEverything('evt.*.>')).toBe(true)
    expect(matchesEverything('evt.home.>')).toBe(false)
    expect(matchesEverything('evt.*.door')).toBe(false)
    expect(matchesEverything('evt')).toBe(false)
  })
})

describe('DeleteEventsModal', () => {
  beforeEach(() => post.mockReset())

  it('previews first, then needs the filter typed before deleting', async () => {
    post.mockResolvedValueOnce(ok(preview)).mockResolvedValueOnce(ok({ deleted: 12, subjects_removed: 2, batches: 1 }))
    open()
    expect(screen.getByRole('button', { name: /^Delete/ })).toBeDisabled()
    await previewIt()
    expect(post.mock.calls[0][0]).toBe('/events/delete/preview')
    expect(post.mock.calls[0][1].body).toEqual({ filter: 'evt.home.door.>' })
    expect(screen.getByText('12 events would be deleted')).toBeInTheDocument()
    expect(screen.getByTestId('delete-subjects')).toHaveTextContent('evt.home.door.front')
    const del = screen.getByRole('button', { name: /^Delete 12/ })
    expect(del).toBeDisabled()
    fireEvent.change(screen.getByLabelText('confirmation'), { target: { value: 'evt.home.door' } })
    expect(del).toBeDisabled()
    fireEvent.change(screen.getByLabelText('confirmation'), { target: { value: 'evt.home.door.>' } })
    expect(del).toBeEnabled()
    fireEvent.click(del)
    const result = await screen.findByTestId('delete-result')
    expect(result).toHaveTextContent('12 events deleted')
    expect(post.mock.calls[1][0]).toBe('/events/delete')
    expect(post.mock.calls[1][1].params.query).toEqual({ confirm: 'evt.home.door.>' })
    expect(post.mock.calls[1][1].body).toEqual({ filter: 'evt.home.door.>' })
  })

  it('sets all_events for a wildcard-only filter and warns', async () => {
    post.mockResolvedValueOnce(ok(preview))
    open('evt.>')
    await previewIt()
    expect(post.mock.calls[0][1].body).toEqual({ filter: 'evt.>', all_events: true })
    expect(screen.getByText('This filter matches every event in EVENTS')).toBeInTheDocument()
  })

  it('sends keep, and drops the preview when an option changes', async () => {
    post.mockResolvedValue(ok(preview))
    open()
    fireEvent.click(screen.getByText('Keep newest N per subject'))
    fireEvent.change(screen.getByLabelText(/Keep the newest N/), { target: { value: '5' } })
    await previewIt()
    expect(post.mock.calls[0][1].body).toEqual({ filter: 'evt.home.door.>', keep: 5 })
    fireEvent.change(screen.getByLabelText(/Keep the newest N/), { target: { value: '6' } })
    expect(screen.queryByTestId('delete-preview')).toBeNull()
  })

  it('sends a cutoff as an ISO time and needs one to preview', async () => {
    post.mockResolvedValue(ok(preview))
    open()
    fireEvent.click(screen.getByText('Older than'))
    expect(screen.getByRole('button', { name: 'Preview' })).toBeDisabled()
    fireEvent.change(screen.getByLabelText(/stored before/), { target: { value: '2026-12-01T10:00' } })
    await previewIt()
    expect(post.mock.calls[0][1].body).toEqual({ filter: 'evt.home.door.>', before: new Date('2026-12-01T10:00').toISOString() })
  })

  it('ignores a preview that lands after the filter was edited', async () => {
    let resolve!: (v: unknown) => void
    post.mockReturnValueOnce(new Promise((r) => (resolve = r)))
    open()
    fireEvent.click(screen.getByRole('button', { name: 'Preview' }))
    fireEvent.change(screen.getByTestId('delete-filter'), { target: { value: 'evt.home.window.>' } })
    resolve(ok(preview))
    await waitFor(() => expect(screen.getByRole('button', { name: 'Preview' })).not.toBeDisabled())
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.queryByTestId('delete-preview')).toBeNull()
    expect(screen.getByRole('button', { name: /^Delete/ })).toBeDisabled()
  })

  it.each([
    ['the filter', () => fireEvent.change(screen.getByTestId('delete-filter'), { target: { value: 'evt.home.window.>' } })],
    ['mode all to older-than without a date', () => fireEvent.click(screen.getByText('Older than'))],
    ['mode all to keep', () => fireEvent.click(screen.getByText('Keep newest N per subject'))],
    ['the cutoff date', () => {
      fireEvent.click(screen.getByText('Older than'))
      fireEvent.change(screen.getByLabelText(/stored before/), { target: { value: '2026-12-01T10:00' } })
    }],
    ['the keep value', () => {
      fireEvent.click(screen.getByText('Keep newest N per subject'))
      fireEvent.change(screen.getByLabelText(/Keep the newest N/), { target: { value: '5' } })
    }],
  ])('drops an in-flight preview when %s changes', async (_name, edit) => {
    let resolve!: (v: unknown) => void
    post.mockReturnValueOnce(new Promise((r) => (resolve = r)))
    open()
    fireEvent.click(screen.getByRole('button', { name: 'Preview' }))
    edit()
    resolve(ok(preview))
    await new Promise((r) => setTimeout(r, 30))
    expect(screen.queryByTestId('delete-preview')).toBeNull()
    expect(screen.getByRole('button', { name: /^Delete/ })).toBeDisabled()
  })

  it('notes that the events of the node itself are not included', () => {
    open('evt.home.>', 'evt.home')
    expect(screen.getByTestId('delete-self-note')).toHaveTextContent('evt.home itself are not included')
    fireEvent.change(screen.getByTestId('delete-filter'), { target: { value: 'evt.home.door.>' } })
    expect(screen.queryByTestId('delete-self-note')).toBeNull()
  })

  it('offers no delete when nothing matches', async () => {
    post.mockResolvedValueOnce(ok({ events: 0, subjects: [], subjects_total: 0, truncated: false }))
    open()
    await previewIt()
    expect(screen.getByText('Nothing matches')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^Delete/ })).toBeDisabled()
  })

  it('shows a partial (504) and a busy (409) answer in the modal', async () => {
    post
      .mockResolvedValueOnce(ok(preview))
      .mockResolvedValueOnce({ error: { detail: 'deletion stopped early (5 events deleted so far)' }, response: { status: 504 } })
      .mockResolvedValueOnce(ok(preview))
    open()
    await previewIt()
    fireEvent.change(screen.getByLabelText('confirmation'), { target: { value: 'evt.home.door.>' } })
    fireEvent.click(screen.getByRole('button', { name: /^Delete 12/ }))
    expect(await screen.findByTestId('delete-partial')).toHaveTextContent('5 events deleted so far')
    expect(screen.queryByTestId('delete-preview')).toBeNull()
    expect(screen.queryByTestId('delete-result')).toBeNull()
    // The partial answer keeps the modal usable: preview again, confirm again, and the next attempt is busy.
    await previewIt()
    fireEvent.change(screen.getByLabelText('confirmation'), { target: { value: 'evt.home.door.>' } })
    post.mockResolvedValueOnce({ error: { detail: 'a backup, prune or restore is running; try again when it ends' }, response: { status: 409 } })
    fireEvent.click(screen.getByRole('button', { name: /^Delete 12/ }))
    await waitFor(() => expect(screen.getByTestId('delete-busy')).toHaveTextContent('Nothing was deleted'))
  })
})
