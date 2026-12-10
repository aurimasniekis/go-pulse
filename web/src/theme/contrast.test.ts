import { describe, expect, it } from 'vitest'
import { composite, contrast, surfaces, tones, type Scheme, type ToneName } from './tokens'

const AA = 4.5
const schemes: Scheme[] = ['light', 'dark']
const bases = ['canvas', 'sidebar', 'surface', 'hover', 'elevated'] as const
const statusTones: ToneName[] = ['ok', 'warn', 'danger', 'info']

describe.each(schemes)('%s tokens contrast (WCAG AA)', (scheme) => {
  const s = surfaces[scheme]
  const t = tones[scheme]

  it.each(bases)('primary, secondary and muted text on %s', (base) => {
    expect(contrast(s.textPrimary, s[base])).toBeGreaterThanOrEqual(AA)
    expect(contrast(s.textSecondary, s[base])).toBeGreaterThanOrEqual(AA)
    expect(contrast(s.textMuted, s[base])).toBeGreaterThanOrEqual(AA)
  })

  it.each(bases)('accent text on %s', (base) => {
    expect(contrast(t.indigo.fg, s[base])).toBeGreaterThanOrEqual(AA)
  })

  it.each(statusTones)('%s text on every surface', (name) => {
    for (const base of bases) expect(contrast(t[name].fg, s[base]), `${name} on ${base}`).toBeGreaterThanOrEqual(AA)
  })

  it.each([...statusTones, 'indigo', 'gray'] as ToneName[])('%s text on its own tint over the surface and canvas', (name) => {
    for (const base of ['surface', 'canvas'] as const) {
      expect(contrast(t[name].fg, composite(t[name].soft, s[base])), `${name} soft on ${base}`).toBeGreaterThanOrEqual(AA)
      expect(contrast(t[name].fg, composite(t[name].softHover, s[base])), `${name} soft hover on ${base}`).toBeGreaterThanOrEqual(AA)
    }
  })

  it.each([...statusTones, 'indigo'] as ToneName[])('white text on the %s solid (filled buttons and badges)', (name) => {
    expect(contrast('#FFFFFF', t[name].solid)).toBeGreaterThanOrEqual(AA)
  })

  it('the soft chip text for muted gray stays readable', () => {
    expect(contrast(t.gray.fg, composite(t.gray.soft, s.surface))).toBeGreaterThanOrEqual(AA)
  })
})

describe('contrast helper', () => {
  it('matches the WCAG reference values', () => {
    expect(contrast('#000000', '#FFFFFF')).toBeCloseTo(21, 1)
    expect(contrast('#767676', '#FFFFFF')).toBeCloseTo(4.54, 1)
  })
})
