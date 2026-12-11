import { describe, expect, it } from 'vitest'
import { flagColor, statusColor } from './status'

describe('statusColor', () => {
  it('maps status words to the four tones', () => {
    expect(statusColor('active')).toBe('ok')
    expect(statusColor('OK')).toBe('ok')
    expect(statusColor('paused')).toBe('warn')
    expect(statusColor('denied')).toBe('warn')
    expect(statusColor('failed')).toBe('danger')
    expect(statusColor('revoked')).toBe('danger')
    expect(statusColor('info')).toBe('info')
  })
  it('is neutral for unknown or missing words', () => {
    expect(statusColor('whatever')).toBe('gray')
    expect(statusColor(undefined)).toBe('gray')
    expect(statusColor('')).toBe('gray')
  })
  it('maps flags', () => {
    expect(flagColor(true)).toBe('ok')
    expect(flagColor(false)).toBe('danger')
    expect(flagColor(false, 'gray')).toBe('gray')
  })
})
