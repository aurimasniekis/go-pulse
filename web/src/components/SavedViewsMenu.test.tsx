import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import type { SavedView } from '@/lib/savedViews'
import { SavedViewsMenu } from './SavedViewsMenu'

const views: SavedView[] = [{ id: 'a', name: 'Door events', query: { subject: ['evt.home.door.>'] } }]
const noop = () => {}

describe('SavedViewsMenu', () => {
  it('lists, applies and deletes views', async () => {
    const onApply = vi.fn()
    const onDelete = vi.fn()
    renderWithTheme(<SavedViewsMenu views={views} onApply={onApply} onSave={noop} onDelete={onDelete} />)
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    fireEvent.click(await screen.findByRole('menuitem', { name: /Door events/ }))
    expect(onApply).toHaveBeenCalledWith(views[0])
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    fireEvent.click(await screen.findByLabelText('Delete view Door events'))
    expect(onDelete).toHaveBeenCalledWith(views[0])
    expect(onApply).toHaveBeenCalledTimes(1)
  })

  it('renames a view without applying it', async () => {
    const onApply = vi.fn()
    const onRename = vi.fn()
    renderWithTheme(<SavedViewsMenu views={views} onApply={onApply} onSave={noop} onRename={onRename} onDelete={noop} />)
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    fireEvent.click(await screen.findByLabelText('Rename view Door events'))
    const input = await screen.findByLabelText('New name')
    expect(input).toHaveValue('Door events')
    fireEvent.change(input, { target: { value: '  Doors  ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }))
    expect(onRename).toHaveBeenCalledWith(views[0], '  Doors  ')
    expect(onApply).not.toHaveBeenCalled()
  })

  it('saves the current filters under a name and ignores an empty name', async () => {
    const onSave = vi.fn()
    renderWithTheme(<SavedViewsMenu views={[]} onApply={noop} onSave={onSave} onDelete={noop} />)
    fireEvent.click(screen.getByRole('button', { name: 'Save view' }))
    const name = await screen.findByLabelText('View name')
    expect(screen.getByRole('button', { name: /^Save$/, hidden: true })).toBeDisabled()
    fireEvent.change(name, { target: { value: '  Errors  ' } })
    fireEvent.click(screen.getByRole('button', { name: /^Save$/, hidden: true }))
    expect(onSave).toHaveBeenCalledWith('  Errors  ')
  })

  it('tells how views work when there are none', async () => {
    renderWithTheme(<SavedViewsMenu views={[]} onApply={noop} onSave={noop} onDelete={noop} />)
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    expect(await screen.findByText(/belong to your account/)).toBeInTheDocument()
  })

  it('offers to import the views an earlier version kept in the browser', async () => {
    const onImport = vi.fn()
    renderWithTheme(<SavedViewsMenu views={[]} onApply={noop} onSave={noop} onDelete={noop} legacyCount={2} onImport={onImport} />)
    fireEvent.click(screen.getByRole('button', { name: 'Saved views' }))
    fireEvent.click(await screen.findByRole('menuitem', { name: /Import 2 views from this browser/ }))
    expect(onImport).toHaveBeenCalled()
  })
})
