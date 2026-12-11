import { Checkbox, NumberInput, Select, TagsInput, Textarea, TextInput } from '@mantine/core'
import { screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { renderWithTheme } from '@/test/render'

// Mantine's default order is label, description, input, error: helper text ends up between the label and the box and
// inputs in a row stop lining up. The theme puts the description under the input.
function childOrder(root: HTMLElement): string[] {
  return Array.from(root.children).map((c) => {
    if (c.tagName === 'LABEL') return 'label'
    if (c.classList.contains('mantine-InputWrapper-description')) return 'description'
    if (c.classList.contains('mantine-InputWrapper-error')) return 'error'
    return 'input'
  })
}

function wrapperOf(el: Element): HTMLElement {
  return el.closest('.mantine-InputWrapper-root') as HTMLElement
}

describe('input wrapper order', () => {
  it('renders label, input, description, error', () => {
    renderWithTheme(<TextInput label="Max age" description="e.g. 30d" error="Required" />)
    expect(childOrder(wrapperOf(screen.getByLabelText('Max age')))).toEqual(['label', 'input', 'description', 'error'])
  })

  it.each([
    ['TextInput', <TextInput key="t" label="Field" description="help" />],
    ['Textarea', <Textarea key="a" label="Field" description="help" />],
    ['NumberInput', <NumberInput key="n" label="Field" description="help" />],
    ['Select', <Select key="s" label="Field" description="help" data={['a']} />],
    ['TagsInput', <TagsInput key="g" label="Field" description="help" />],
  ])('%s keeps the description under the input', (_name, ui) => {
    renderWithTheme(ui)
    const order = childOrder(wrapperOf(screen.getByText('Field', { selector: 'label' })))
    expect(order.indexOf('input')).toBeLessThan(order.indexOf('description'))
    expect(order.indexOf('label')).toBeLessThan(order.indexOf('input'))
  })

  it('lets a field opt back into another order', () => {
    renderWithTheme(<TextInput label="Field" description="help" inputWrapperOrder={['label', 'description', 'input', 'error']} />)
    expect(childOrder(wrapperOf(screen.getByText('Field', { selector: 'label' })))).toEqual(['label', 'description', 'input'])
  })

  it('leaves checkbox descriptions beside their label', () => {
    renderWithTheme(<Checkbox label="Enabled" description="help" />)
    expect(screen.getByText('help')).toBeTruthy()
  })
})

describe('mono fields', () => {
  it('marks the wrapper so the stylesheet can make only the input mono', () => {
    renderWithTheme(<TextInput label="Subject filter" className="mono" />)
    const wrapper = wrapperOf(screen.getByLabelText('Subject filter'))
    expect(wrapper.classList.contains('mono')).toBe(true)
    expect(wrapper.querySelector('.mantine-Input-input')).toBeTruthy()
    // ff="monospace" would put the font on the wrapper style, and with it on the label.
    expect(wrapper.getAttribute('style') ?? '').not.toContain('font-family')
  })
})
