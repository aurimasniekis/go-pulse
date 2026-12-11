import { grantSubjectError } from './GrantsEditor'

test('grantSubjectError checks state grants against the state grammar', () => {
  expect(grantSubjectError({ action: 'state', subject: 'car.*' })).toBeUndefined()
  expect(grantSubjectError({ action: 'state', subject: 'car.>.x' })).toMatch("'>'")
  expect(grantSubjectError({ action: 'state', subject: 'Car' })).toMatch('Invalid token')
  expect(grantSubjectError({ action: 'publish', subject: '>' })).toBe('Not grantable')
  expect(grantSubjectError({ action: 'publish', subject: 'evt.home.>' })).toBeUndefined()
  expect(grantSubjectError({ action: 'blobs' })).toBeUndefined()
})
