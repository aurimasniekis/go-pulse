import { neverExpiresProblem } from './tokens'

const pub = (subject: string) => ({ action: 'publish' as const, subject })

test('never-expiring scope accepts narrow publish-only grants', () => {
  expect(neverExpiresProblem([pub('evt.home.door.opened')])).toBeNull()
  expect(neverExpiresProblem([pub('evt.home.door.*'), pub('evt.phone.shortcut.run.*')])).toBeNull()
})

test('never-expiring scope refuses everything the server refuses', () => {
  expect(neverExpiresProblem([])).toMatch(/at least one/)
  expect(neverExpiresProblem([pub('evt.home.>')])).toMatch(/'>'/)
  expect(neverExpiresProblem([pub('evt.home.door')])).toMatch(/at least 4 tokens/)
  expect(neverExpiresProblem([pub('evt.*.door.opened')])).toMatch(/literal/)
  expect(neverExpiresProblem([pub('evt.home.*.opened')])).toMatch(/literal/)
  expect(neverExpiresProblem([pub('foo.home.door.opened')])).toMatch(/literal/)
  expect(neverExpiresProblem([pub('evt.home.door.opened'), { action: 'subscribe', subject: 'evt.home.door.opened' }])).toMatch(/publish/)
  expect(neverExpiresProblem([pub('evt.home.door.opened'), pub('evt.home.>')])).toMatch(/'>'/)
})
