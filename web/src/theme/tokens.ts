// Design tokens (v0.2.0 UI refresh). Dark values follow the Orbit/PlayHead ladder; light is the matching
// light ladder. Every text token is checked against its surfaces in contrast.test.ts (WCAG AA, 4.5:1).

export type Scheme = 'light' | 'dark'

export interface Surfaces {
  canvas: string
  sidebar: string
  surface: string
  hover: string
  elevated: string
  borderSubtle: string
  borderDefault: string
  borderStrong: string
  textPrimary: string
  textSecondary: string
  textMuted: string
  shadowFloat: string
}

export interface Tone {
  /** Text/icon colour on canvas and surfaces. */
  fg: string
  /** Filled backgrounds (white text on it). */
  solid: string
  /** Tinted background (an rgba over a surface). */
  soft: string
  /** The soft tint with a higher alpha, used on hover. */
  softHover: string
}

export type ToneName = 'indigo' | 'ok' | 'warn' | 'danger' | 'info' | 'gray'

export const surfaces: Record<Scheme, Surfaces> = {
  dark: {
    canvas: '#0F1115',
    sidebar: '#0C0E12',
    surface: '#161920',
    hover: '#1C2029',
    elevated: '#212632',
    borderSubtle: 'rgba(255, 255, 255, 0.06)',
    borderDefault: 'rgba(255, 255, 255, 0.10)',
    borderStrong: 'rgba(255, 255, 255, 0.16)',
    textPrimary: '#F3F4F6',
    textSecondary: '#9CA3AF',
    textMuted: '#868D9B',
    shadowFloat: '0 16px 40px rgba(0, 0, 0, 0.45)',
  },
  light: {
    canvas: '#F6F7F9',
    sidebar: '#EFF1F4',
    surface: '#FFFFFF',
    hover: '#EBEDF1',
    elevated: '#FFFFFF',
    borderSubtle: 'rgba(18, 21, 27, 0.07)',
    borderDefault: 'rgba(18, 21, 27, 0.12)',
    borderStrong: 'rgba(18, 21, 27, 0.20)',
    textPrimary: '#12151B',
    textSecondary: '#454C59',
    textMuted: '#5D6471',
    shadowFloat: '0 12px 32px rgba(18, 21, 27, 0.14)',
  },
}

// The four status tones plus the accent. "solid" is the same deep shade in both schemes so white text on a
// filled button or badge always passes; "fg" is what text uses and is tuned per scheme.
export const tones: Record<Scheme, Record<ToneName, Tone>> = {
  dark: {
    indigo: { fg: '#A5B4FC', solid: '#5F62E7', soft: 'rgba(99, 102, 241, 0.14)', softHover: 'rgba(99, 102, 241, 0.20)' },
    ok: { fg: '#34D399', solid: '#047857', soft: 'rgba(16, 185, 129, 0.12)', softHover: 'rgba(16, 185, 129, 0.18)' },
    warn: { fg: '#FBBF24', solid: '#935306', soft: 'rgba(245, 158, 11, 0.12)', softHover: 'rgba(245, 158, 11, 0.18)' },
    danger: { fg: '#FB7185', solid: '#C0254A', soft: 'rgba(244, 63, 94, 0.12)', softHover: 'rgba(244, 63, 94, 0.18)' },
    info: { fg: '#C084FC', solid: '#7E3BC9', soft: 'rgba(168, 85, 247, 0.12)', softHover: 'rgba(168, 85, 247, 0.18)' },
    gray: { fg: '#9CA3AF', solid: '#4B5260', soft: 'rgba(156, 163, 175, 0.12)', softHover: 'rgba(156, 163, 175, 0.18)' },
  },
  light: {
    indigo: { fg: '#4346C8', solid: '#4F52D9', soft: 'rgba(79, 82, 217, 0.10)', softHover: 'rgba(79, 82, 217, 0.12)' },
    ok: { fg: '#036648', solid: '#047857', soft: 'rgba(4, 120, 87, 0.10)', softHover: 'rgba(4, 120, 87, 0.12)' },
    warn: { fg: '#935306', solid: '#935306', soft: 'rgba(180, 110, 10, 0.12)', softHover: 'rgba(180, 110, 10, 0.18)' },
    danger: { fg: '#C0254A', solid: '#C0254A', soft: 'rgba(192, 37, 74, 0.10)', softHover: 'rgba(192, 37, 74, 0.12)' },
    info: { fg: '#7E3BC9', solid: '#7E3BC9', soft: 'rgba(126, 59, 201, 0.10)', softHover: 'rgba(126, 59, 201, 0.12)' },
    gray: { fg: '#454C59', solid: '#5D6471', soft: 'rgba(69, 76, 89, 0.08)', softHover: 'rgba(69, 76, 89, 0.14)' },
  },
}

/** The status tones statusColor() can return. */
export type StatusTone = 'ok' | 'warn' | 'danger' | 'info' | 'gray'

// --- colour maths (used to derive the Mantine colour tuples and by the contrast test) ---

export function hexToRgb(hex: string): [number, number, number] {
  const h = hex.replace('#', '')
  return [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16)) as [number, number, number]
}

export function rgbToHex([r, g, b]: [number, number, number]): string {
  return '#' + [r, g, b].map((v) => Math.round(v).toString(16).padStart(2, '0')).join('').toUpperCase()
}

/** Mix a colour with another one; t=0 is a, t=1 is b. */
export function mix(a: string, b: string, t: number): string {
  const x = hexToRgb(a)
  const y = hexToRgb(b)
  return rgbToHex([0, 1, 2].map((i) => x[i]! + (y[i]! - x[i]!) * t) as [number, number, number])
}

/** Parse "rgba(r, g, b, a)" or "#rrggbb" into rgb + alpha. */
export function parseColor(c: string): { rgb: [number, number, number]; a: number } {
  const m = /^rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*(?:,\s*([\d.]+)\s*)?\)$/.exec(c)
  if (m) return { rgb: [Number(m[1]), Number(m[2]), Number(m[3])], a: m[4] === undefined ? 1 : Number(m[4]) }
  return { rgb: hexToRgb(c), a: 1 }
}

/** The opaque colour of "fg" (maybe translucent) drawn over the opaque "bg". */
export function composite(fg: string, bg: string): string {
  const { rgb, a } = parseColor(fg)
  const b = hexToRgb(bg)
  return rgbToHex([0, 1, 2].map((i) => rgb[i]! * a + b[i]! * (1 - a)) as [number, number, number])
}

function channel(v: number): number {
  const s = v / 255
  return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4
}

export function luminance(hex: string): number {
  const [r, g, b] = hexToRgb(hex)
  return 0.2126 * channel(r) + 0.7152 * channel(g) + 0.0722 * channel(b)
}

/** WCAG 2.x contrast ratio of two opaque colours. */
export function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x) as [number, number]
  return (hi + 0.05) / (lo + 0.05)
}
