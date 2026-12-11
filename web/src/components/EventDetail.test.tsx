import { screen } from '@testing-library/react'
import type { EventDTO } from '@/api/client'
import { renderWithTheme } from '@/test/render'
import { EventDetail } from './EventDetail'
import { payloadCell, typeCell } from './EventTable'

const placeholder: EventDTO = {
  stream: 'EVENTS',
  seq: 4,
  subject: 'evt.door.front.opened',
  stream_time: '2026-12-11T06:00:00Z',
  size: 21,
  headers: {},
  data: '',
  encoding: 'utf8',
  untyped: true,
  subject_valid: true,
  undecodable: true,
  reason: 'malformed header block',
}

test('an undecodable event shows a note instead of a payload', () => {
  renderWithTheme(<EventDetail event={placeholder} publicUrl="https://events.example.com" />)
  expect(screen.getByTestId('undecodable-note').textContent).toContain('malformed header block')
  expect(screen.queryByTestId('payload')).toBeNull()
  expect(screen.getAllByText('undecodable').length).toBeGreaterThan(0)
})

test('the table marks an undecodable event in the type and payload cells', () => {
  renderWithTheme(
    <>
      {typeCell(placeholder)}
      {payloadCell(placeholder)}
    </>,
  )
  expect(screen.getByText('undecodable')).toBeInTheDocument()
  expect(screen.getByText('unreadable: malformed header block')).toBeInTheDocument()
})
