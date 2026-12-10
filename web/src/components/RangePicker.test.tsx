import { fireEvent, screen } from '@testing-library/react'
import { useState } from 'react'
import { describe, expect, it } from 'vitest'
import { renderWithTheme } from '@/test/render'
import { fromLocalInput, type TimeRange } from '@/lib/range'
import { RangePicker } from './RangePicker'

function Harness({ initial = {}, onChange }: { initial?: TimeRange; onChange?: (r: TimeRange) => void }) {
  const [v, setV] = useState<TimeRange>(initial)
  return (
    <RangePicker
      value={v}
      onChange={(r) => {
        setV(r)
        onChange?.(r)
      }}
    />
  )
}

describe('RangePicker', () => {
  it('sets a start and an end independently', () => {
    const seen: TimeRange[] = []
    renderWithTheme(<Harness onChange={(r) => seen.push(r)} />)
    fireEvent.change(screen.getByLabelText('Start'), { target: { value: '2026-03-01T10:00:00' } })
    fireEvent.change(screen.getByLabelText('End'), { target: { value: '2026-03-01T11:00:00' } })
    expect(seen.at(-1)).toEqual({ start: fromLocalInput('2026-03-01T10:00:00'), end: fromLocalInput('2026-03-01T11:00:00') })
    // the end alone (no start) is a valid range: "everything until"
    fireEvent.change(screen.getByLabelText('Start'), { target: { value: '' } })
    expect(seen.at(-1)).toEqual({ start: undefined, end: fromLocalInput('2026-03-01T11:00:00') })
  })

  it('shows an error when the end is before the start', () => {
    renderWithTheme(<Harness initial={{ start: '2026-03-02T00:00:00.000Z', end: '2026-03-01T00:00:00.000Z' }} />)
    expect(screen.getByText('The end is before the start.')).toBeInTheDocument()
    expect(screen.getByLabelText('End')).toHaveAttribute('aria-invalid', 'true')
  })

  it('shows the caller error under End', () => {
    renderWithTheme(<RangePicker value={{}} onChange={() => {}} error="Clashes with From seq" />)
    expect(screen.getByText('Clashes with From seq')).toBeInTheDocument()
  })

  it('a preset fills an open-ended range and the inputs follow', () => {
    const seen: TimeRange[] = []
    renderWithTheme(<Harness onChange={(r) => seen.push(r)} />)
    fireEvent.click(screen.getByRole('textbox', { name: 'Range' }))
    fireEvent.click(screen.getByRole('option', { name: 'Last hour' }))
    const r = seen.at(-1)!
    expect(r.end).toBeUndefined()
    expect(Date.now() - Date.parse(r.start!)).toBeGreaterThan(3_500_000)
    expect((screen.getByLabelText('Start') as HTMLInputElement).value).not.toBe('')
  })
})
