import { fireEvent, screen } from '@testing-library/react'
import { expect, test, vi } from 'vitest'
import { renderWithTheme } from '@/test/render'
import type { MCPRequest } from '@/lib/mcp'
import { ConsentView } from './ConsentView'

const request: MCPRequest = {
  client_id: 'c1',
  client_name: 'Example assistant',
  client_uri: 'https://app.example.net',
  redirect_host: 'app.example.net',
  scopes: [
    { scope: 'events:read', action: 'subscribe', description: 'Read stored events' },
    { scope: 'states:read', action: 'state', description: 'Read states' },
  ],
  expires_at: '2026-12-11T10:10:00Z',
  can_approve: true,
} as MCPRequest

test('nothing is pre-granted: Approve stays off until the operator names a subject', () => {
  const onApprove = vi.fn()
  renderWithTheme(<ConsentView request={request} onApprove={onApprove} onDeny={() => {}} />)
  expect(screen.getByText('Unverified app')).toBeInTheDocument()
  expect(screen.getByTestId('consent-app')).toHaveTextContent('app.example.net')
  const approve = screen.getByRole('button', { name: 'Approve' })
  expect(approve).toBeDisabled()
  fireEvent.change(screen.getByLabelText('Grant 2 subject'), { target: { value: ' car.* ' } })
  expect(approve).toBeEnabled()
  fireEvent.click(approve)
  expect(onApprove).toHaveBeenCalledWith([{ action: 'state', subject: 'car.*' }])
})

test('without the permission to approve, only Deny is offered', () => {
  const onDeny = vi.fn()
  renderWithTheme(<ConsentView request={{ ...request, can_approve: false }} onApprove={() => {}} onDeny={onDeny} />)
  expect(screen.getByTestId('consent-no-permission')).toBeInTheDocument()
  fireEvent.change(screen.getByLabelText('Grant 1 subject'), { target: { value: 'evt.home.>' } })
  expect(screen.getByRole('button', { name: 'Approve' })).toBeDisabled()
  fireEvent.click(screen.getByRole('button', { name: 'Deny' }))
  expect(onDeny).toHaveBeenCalled()
})
