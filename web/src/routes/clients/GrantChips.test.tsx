import { act, screen } from '@testing-library/react'
import { renderWithTheme } from '@/test/render'
import { GrantChips, grantLabel } from './index'

test('grantLabel names the action and subject', () => {
  expect(grantLabel({ action: 'publish', subject: 'evt.home.>' })).toBe('publish evt.home.>')
  expect(grantLabel({ action: 'blobs' })).toBe('blobs')
})

test('GrantChips shows every grant when few and folds the rest into "+N more"', () => {
  const grants = Array.from({ length: 6 }, (_, i) => ({ action: 'subscribe' as const, subject: `evt.room${i}.>` }))
  const { unmount } = renderWithTheme(<GrantChips grants={grants.slice(0, 2)} />)
  expect(screen.getByText('subscribe evt.room1.>')).toBeInTheDocument()
  expect(screen.queryByText(/more/)).toBeNull()
  unmount()
  renderWithTheme(<GrantChips grants={grants} />)
  expect(screen.getByText('subscribe evt.room3.>')).toBeInTheDocument()
  expect(screen.queryByText('subscribe evt.room4.>')).toBeNull()
  expect(screen.getByText('+2 more')).toBeInTheDocument()
})

test('GrantChips says so when there are no grants', () => {
  renderWithTheme(<GrantChips grants={[]} />)
  expect(screen.getByText('no grants')).toBeInTheDocument()
})

test('the "+N more" trigger is keyboard reachable and shows the full list on focus', async () => {
  const grants = Array.from({ length: 6 }, (_, i) => ({ action: 'subscribe' as const, subject: `evt.room${i}.>` }))
  renderWithTheme(<GrantChips grants={grants} />)
  const trigger = screen.getByRole('button', { name: /2 more grants/ })
  await act(async () => trigger.focus())
  expect(trigger).toHaveFocus()
  const tip = await screen.findByRole('tooltip')
  expect(tip).toHaveTextContent('subscribe evt.room5.>')
  expect(tip).toHaveTextContent('subscribe evt.room0.>')
})
