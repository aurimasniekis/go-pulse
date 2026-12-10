import { TextInput } from '@mantine/core'
import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import { Field } from './Field'
import { FilterBar } from './FilterBar'

describe('FilterBar', () => {
  it('applies on submit and resets', () => {
    const onApply = vi.fn()
    const onReset = vi.fn()
    renderWithTheme(
      <FilterBar onApply={onApply} onReset={onReset} activeCount={2} extra={<span>extra</span>}>
        <TextInput label="Type" />
      </FilterBar>,
    )
    fireEvent.click(screen.getByRole('button', { name: /Apply/ }))
    expect(onApply).toHaveBeenCalledTimes(1)
    fireEvent.click(screen.getByRole('button', { name: /Reset/ }))
    expect(onReset).toHaveBeenCalledTimes(1)
    expect(screen.getByLabelText('2 active filters')).toBeInTheDocument()
    expect(screen.getByText('extra')).toBeInTheDocument()
  })

  it('does not apply while the draft is invalid', () => {
    const onApply = vi.fn()
    renderWithTheme(
      <FilterBar onApply={onApply} onReset={() => {}} applyDisabled>
        <TextInput label="Type" />
      </FilterBar>,
    )
    expect(screen.getByRole('button', { name: /Apply/ })).toBeDisabled()
    fireEvent.submit(screen.getByRole('form', { name: 'Filters' }))
    expect(onApply).not.toHaveBeenCalled()
  })
})

describe('Field', () => {
  it('puts the label first, then the control, then the hint and the error', () => {
    renderWithTheme(
      <Field label="Order" description="Which end first" error="Bad">
        <button type="button">control</button>
      </Field>,
    )
    const root = screen.getByText('Order').closest('.mantine-InputWrapper-root') as HTMLElement
    const order = Array.from(root.children).map((c) =>
      c.tagName === 'LABEL' ? 'label' : c.classList.contains('mantine-InputWrapper-description') ? 'description' : c.classList.contains('mantine-InputWrapper-error') ? 'error' : 'control',
    )
    expect(order).toEqual(['label', 'control', 'description', 'error'])
  })
})
