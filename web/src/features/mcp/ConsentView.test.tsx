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
  available_tools: [
    { name: 'whoami', does: 'The connection and its grants', needs: 'nothing' },
    { name: 'read_state', does: 'One state', needs: 'state grant' },
    { name: 'search_events', does: 'Events in a time range', needs: 'subscribe grant' },
  ],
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
  // The operator did not touch the tools, so none are sent: the server keeps the app's stored list.
  expect(onApprove).toHaveBeenCalledWith([{ action: 'state', subject: 'car.*' }], undefined)
})

test('an untouched tool list is not sent back, so approving keeps the stored list', () => {
  const onApprove = vi.fn()
  renderWithTheme(<ConsentView request={{ ...request, tools: ['whoami'] }} onApprove={onApprove} onDeny={() => {}} />)
  fireEvent.change(screen.getByLabelText('Grant 2 subject'), { target: { value: 'car.*' } })
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }))
  expect(onApprove).toHaveBeenCalledTimes(1)
  expect(onApprove.mock.calls[0]).toHaveLength(2)
  expect(onApprove.mock.calls[0][1]).toBeUndefined()
})

test('an operator who changes the tools on the page sends the new list', () => {
  const onApprove = vi.fn()
  renderWithTheme(<ConsentView request={request} onApprove={onApprove} onDeny={() => {}} />)
  fireEvent.change(screen.getByLabelText('Grant 2 subject'), { target: { value: 'car.*' } })
  fireEvent.click(screen.getByRole('switch', { name: /Every tool/ }))
  // Turning "Every tool" off ticks them all; unticking whoami leaves the other two.
  fireEvent.click(screen.getByRole('checkbox', { name: 'whoami' }))
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }))
  expect(onApprove).toHaveBeenCalledWith([{ action: 'state', subject: 'car.*' }], { all: false, tools: ['read_state', 'search_events'] })
})

test('the operator can limit the tools; an app limited before starts from its current list', () => {
  const onApprove = vi.fn()
  renderWithTheme(<ConsentView request={{ ...request, tools: ['whoami'] }} onApprove={onApprove} onDeny={() => {}} />)
  const picker = screen.getByTestId('tools-picker')
  expect(screen.getByRole('switch', { name: /Every tool/ })).not.toBeChecked()
  expect(screen.getByRole('checkbox', { name: 'whoami' })).toBeChecked()
  expect(screen.getByRole('checkbox', { name: 'read_state' })).not.toBeChecked()
  fireEvent.change(screen.getByLabelText('Grant 2 subject'), { target: { value: 'car.*' } })
  // Unticking the last tool blocks approval until one is chosen again.
  fireEvent.click(screen.getByRole('checkbox', { name: 'whoami' }))
  expect(screen.getByRole('button', { name: 'Approve' })).toBeDisabled()
  expect(picker).toBeInTheDocument()
  fireEvent.click(screen.getByRole('checkbox', { name: 'read_state' }))
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }))
  expect(onApprove).toHaveBeenCalledWith([{ action: 'state', subject: 'car.*' }], { all: false, tools: ['read_state'] })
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
