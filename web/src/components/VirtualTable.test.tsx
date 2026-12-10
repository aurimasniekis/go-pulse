import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import { VirtualTable } from './VirtualTable'

// jsdom has no layout, so the virtualizer renders no rows here: the grid semantics and the empty state are what is testable.
describe('VirtualTable', () => {
  it('is a labelled grid with a header row and shows the empty state', () => {
    renderWithTheme(<VirtualTable rows={[]} columns={[{ key: 'a', header: 'A', width: '1fr', render: () => null }]} rowKey={(r: number) => r} label="Things" empty={<p>nothing</p>} />)
    expect(screen.getByRole('grid', { name: 'Things' })).toBeInTheDocument()
    expect(screen.getByRole('columnheader', { name: 'A' })).toBeInTheDocument()
    expect(screen.getByText('nothing')).toBeInTheDocument()
  })

  it('ignores keys when empty', () => {
    const onRowClick = vi.fn()
    renderWithTheme(<VirtualTable rows={[]} columns={[]} rowKey={(r: number) => r} onRowClick={onRowClick} label="Things" />)
    fireEvent.keyDown(screen.getByRole('grid'), { key: 'Enter' })
    expect(onRowClick).not.toHaveBeenCalled()
  })
})
