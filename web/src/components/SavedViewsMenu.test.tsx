import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import type { SavedView } from '@/lib/savedViews'
import { SavedViewsMenu } from './SavedViewsMenu'

const views: SavedView[] = [{ id: 'a', name: 'Door events', query: { subject: ['evt.home.door.>'] } }]

describe('SavedViewsMenu', () => {
  it('lists, applies and deletes views', async () => {
    const onApply = vi.fn()
    const onDelete = vi.fn()
    renderWithTheme(<SavedViewsMenu views={views} onApply={onApply} onSave={() => {}} onDelete={onDelete} />)
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    fireEvent.click(await screen.findByRole('menuitem', { name: /Door events/ }))
    expect(onApply).toHaveBeenCalledWith(views[0])
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    fireEvent.click(await screen.findByLabelText('Delete view Door events'))
    expect(onDelete).toHaveBeenCalledWith(views[0])
    expect(onApply).toHaveBeenCalledTimes(1)
  })

  it('saves the current filters under a name and ignores an empty name', async () => {
    const onSave = vi.fn()
    renderWithTheme(<SavedViewsMenu views={[]} onApply={() => {}} onSave={onSave} onDelete={() => {}} />)
    fireEvent.click(screen.getByRole('button', { name: 'Save view' }))
    const name = await screen.findByLabelText('View name')
    expect(screen.getByRole('button', { name: /^Save$/, hidden: true })).toBeDisabled()
    fireEvent.change(name, { target: { value: '  Errors  ' } })
    fireEvent.click(screen.getByRole('button', { name: /^Save$/, hidden: true }))
    expect(onSave).toHaveBeenCalledWith('  Errors  ')
  })

  it('tells how views work when there are none', async () => {
    renderWithTheme(<SavedViewsMenu views={[]} onApply={() => {}} onSave={() => {}} onDelete={() => {}} />)
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    expect(await screen.findByText(/stay in this browser/)).toBeInTheDocument()
  })
})
