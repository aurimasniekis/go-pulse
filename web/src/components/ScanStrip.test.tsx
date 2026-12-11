import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import { ScanStrip, stripState } from './ScanStrip'

const base = { matches: 0, scanned: 50_000, seconds: 1.234, scanningAll: false, onContinue: () => {}, onScanAll: () => {}, onStop: () => {} }

describe('stripState', () => {
  it('prefers scanning, then partial, then more, then end', () => {
    expect(stripState({ fetching: true, partial: true, hasNext: true })).toBe('scanning')
    expect(stripState({ fetching: false, partial: true, hasNext: true })).toBe('partial')
    expect(stripState({ fetching: false, partial: false, hasNext: true })).toBe('more')
    expect(stripState({ fetching: false, partial: false, hasNext: false })).toBe('end')
  })
})

describe('ScanStrip', () => {
  it('says a partial scan is not final and offers Continue scan', () => {
    const onContinue = vi.fn()
    renderWithTheme(<ScanStrip {...base} state="partial" reason="msgs" progress={{ covered: 250, total: 1000, percent: 25, scannedSeq: 750 }} onContinue={onContinue} />)
    expect(screen.getByText('Paused at the message budget')).toBeInTheDocument()
    expect(screen.getByTestId('events-summary')).toHaveTextContent('0 events loaded · scanned 50,000 messages · last scanned seq 750 · 1.2 s')
    expect(screen.getByText('25% of the stream')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Continue scan' }))
    expect(onContinue).toHaveBeenCalled()
    expect(screen.getByRole('button', { name: /Scan to end/ })).toBeEnabled()
  })

  it('offers Stop while scanning to the end', () => {
    const onStop = vi.fn()
    renderWithTheme(<ScanStrip {...base} state="scanning" scanningAll onStop={onStop} />)
    fireEvent.click(screen.getByRole('button', { name: /Stop/ }))
    expect(onStop).toHaveBeenCalled()
  })

  it('has no actions at the end', () => {
    renderWithTheme(<ScanStrip {...base} state="end" matches={1} />)
    expect(screen.getByText('Reached the end')).toBeInTheDocument()
    expect(screen.getByTestId('events-summary')).toHaveTextContent('1 event loaded')
    expect(screen.queryByRole('button')).toBeNull()
  })
})
