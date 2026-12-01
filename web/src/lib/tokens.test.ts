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

const state = (subject: string) => ({ action: 'state' as const, subject })

test('never-expiring scope accepts narrow state grants beside narrow publish grants', () => {
  expect(neverExpiresProblem([state('car.driving')])).toBeNull()
  expect(neverExpiresProblem([state('office-occupied')])).toBeNull()
  expect(neverExpiresProblem([state('car.*'), state('home.*.open')])).toBeNull()
  expect(neverExpiresProblem([pub('evt.car.driving.*'), state('car.driving')])).toBeNull()
})

test('never-expiring scope refuses broad state grants', () => {
  expect(neverExpiresProblem([state('>')])).toMatch(/'>'/)
  expect(neverExpiresProblem([state('car.>')])).toMatch(/'>'/)
  expect(neverExpiresProblem([state('*')])).toMatch(/literal/)
  expect(neverExpiresProblem([state('*.driving')])).toMatch(/literal/)
  expect(neverExpiresProblem([state('pulse.*')])).toMatch(/pulse/)
  expect(neverExpiresProblem([state('car.driving'), { action: 'subscribe', subject: 'evt.pulse.state.>' }])).toMatch(/publish and state/)
})
