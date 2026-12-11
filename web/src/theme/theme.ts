import { AppShell, Badge, createTheme, InputWrapper, type CSSVariablesResolver, type MantineColorsTuple } from '@mantine/core'
import { mix, surfaces, tones, type Scheme, type ToneName } from './tokens'

// Dense observability look (ADR-0014, refreshed for v0.2.0): compact controls, Inter + JetBrains Mono, indigo accent.
// Colours live in tokens.ts and reach Mantine through cssVariablesResolver below, so one place defines light and dark.

/** A 10-step tuple around a base: lighter tints first, darker shades last. Index 5 and 6 are the dark/light primary shades. */
function ramp(solidDark: string, solidLight: string): MantineColorsTuple {
  return [
    mix(solidLight, '#FFFFFF', 0.92),
    mix(solidLight, '#FFFFFF', 0.82),
    mix(solidLight, '#FFFFFF', 0.64),
    mix(solidLight, '#FFFFFF', 0.45),
    mix(solidLight, '#FFFFFF', 0.25),
    solidDark,
    solidLight,
    mix(solidLight, '#000000', 0.12),
    mix(solidLight, '#000000', 0.28),
    mix(solidLight, '#000000', 0.44),
  ] as unknown as MantineColorsTuple
}

const tuple = (name: ToneName): MantineColorsTuple => ramp(tones.dark[name].solid, tones.light[name].solid)

const gray: MantineColorsTuple = [
  '#F6F7F9', '#EBEDF1', '#DDE0E6', '#C6CAD3', '#9AA1AD', '#7A818E', '#5D6471', '#454C59', '#2E343F', '#12151B',
]

// Mantine's dark ladder: 0 text .. 9 darkest; 6 is the body (surface), 7 the canvas, 8 the sidebar.
const dark: MantineColorsTuple = [
  '#F3F4F6', '#C9CDD6', '#9CA3AF', '#868D9B', '#2A2F3A', '#212632', '#161920', '#0F1115', '#0C0E12', '#080A0D',
]

export const theme = createTheme({
  primaryColor: 'indigo',
  primaryShade: { light: 6, dark: 5 },
  colors: {
    indigo: tuple('indigo'),
    ok: tuple('ok'),
    warn: tuple('warn'),
    danger: tuple('danger'),
    info: tuple('info'),
    gray,
    dark,
  },
  fontFamily: "'Inter Variable', Inter, system-ui, -apple-system, 'Segoe UI', sans-serif",
  fontFamilyMonospace: "'JetBrains Mono Variable', 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, monospace",
  headings: {
    fontFamily: "'Inter Variable', Inter, system-ui, sans-serif",
    fontWeight: '600',
    sizes: {
      h1: { fontSize: '28px', lineHeight: '1.25' },
      h2: { fontSize: '24px', lineHeight: '1.3' },
      h3: { fontSize: '20px', lineHeight: '1.3' },
      h4: { fontSize: '16px', lineHeight: '1.35' },
      h5: { fontSize: '14px', lineHeight: '1.4' },
      h6: { fontSize: '13px', lineHeight: '1.4' },
    },
  },
  defaultRadius: 'sm',
  radius: { xs: '4px', sm: '6px', md: '8px', lg: '10px', xl: '12px' },
  fontSizes: { xs: '12px', sm: '13px', md: '14px', lg: '16px', xl: '20px' },
  spacing: { xs: '6px', sm: '8px', md: '12px', lg: '16px', xl: '24px' },
  cursorType: 'pointer',
  components: {
    // Label → input → description → error, everywhere (Mantine's default puts the description above the input).
    InputWrapper: InputWrapper.extend({ defaultProps: { inputWrapperOrder: ['label', 'input', 'description', 'error'] } }),
    AppShell: AppShell.extend({
      styles: {
        navbar: { backgroundColor: 'var(--pulse-bg-sidebar)' },
        main: { backgroundColor: 'var(--pulse-bg-canvas)' },
      },
    }),
    Button: { defaultProps: { size: 'xs' } },
    ActionIcon: { defaultProps: { size: 'md', variant: 'subtle', color: 'gray' } },
    TextInput: { defaultProps: { size: 'xs' } },
    PasswordInput: { defaultProps: { size: 'xs' } },
    NumberInput: { defaultProps: { size: 'xs' } },
    Select: { defaultProps: { size: 'xs' } },
    MultiSelect: { defaultProps: { size: 'xs' } },
    Textarea: { defaultProps: { size: 'xs' } },
    TagsInput: { defaultProps: { size: 'xs' } },
    Switch: { defaultProps: { size: 'xs' } },
    Checkbox: { defaultProps: { size: 'xs' } },
    Autocomplete: { defaultProps: { size: 'xs' } },
    SegmentedControl: { defaultProps: { size: 'xs' } },
    // Sentence case, 12 px: uppercase 10 px labels were unreadable and shouted over the data.
    Badge: Badge.extend({
      defaultProps: { size: 'sm', radius: 'sm', variant: 'light' },
      styles: { root: { textTransform: 'none', fontWeight: 500, letterSpacing: 0 } },
      vars: () => ({ root: { '--badge-fz': 'var(--mantine-font-size-xs)', '--badge-height': '20px' } }),
    }),
    Table: { defaultProps: { fz: 'sm', verticalSpacing: 10, horizontalSpacing: 'sm', highlightOnHover: true } },
    Card: { defaultProps: { withBorder: true, padding: 'md', radius: 'sm' } },
    Paper: { defaultProps: { radius: 'sm' } },
    Tooltip: { defaultProps: { openDelay: 300, fz: 'xs' } },
    NavLink: { defaultProps: { py: 4 } },
  },
})

function toneVariables(scheme: Scheme): Record<string, string> {
  const out: Record<string, string> = {}
  for (const name of Object.keys(tones[scheme]) as ToneName[]) {
    const t = tones[scheme][name]
    const p = `--mantine-color-${name}`
    out[`${p}-text`] = t.fg
    out[`${p}-filled`] = t.solid
    out[`${p}-filled-hover`] = mix(t.solid, '#000000', 0.12)
    out[`${p}-light`] = t.soft
    out[`${p}-light-hover`] = t.softHover
    out[`${p}-light-color`] = t.fg
    out[`${p}-outline`] = t.fg
    out[`${p}-outline-hover`] = t.soft
  }
  return out
}

function schemeVariables(scheme: Scheme): Record<string, string> {
  const s = surfaces[scheme]
  const accent = tones[scheme].indigo
  return {
    '--pulse-bg-canvas': s.canvas,
    '--pulse-bg-sidebar': s.sidebar,
    '--pulse-bg-surface': s.surface,
    '--pulse-bg-hover': s.hover,
    '--pulse-bg-elevated': s.elevated,
    '--pulse-border-subtle': s.borderSubtle,
    '--pulse-border': s.borderDefault,
    '--pulse-border-strong': s.borderStrong,
    '--pulse-text': s.textPrimary,
    '--pulse-text-secondary': s.textSecondary,
    '--pulse-text-muted': s.textMuted,
    '--pulse-accent': accent.solid,
    '--pulse-accent-fg': accent.fg,
    '--pulse-accent-soft': accent.soft,
    '--pulse-shadow-float': `${s.shadowFloat}, 0 0 0 1px ${s.borderDefault}`,
    '--pulse-focus': accent.solid,
    // Mantine's own surfaces: cards, modals, menus and inputs are "body"; the canvas is painted by AppShell and <body>.
    '--mantine-color-body': s.surface,
    '--mantine-color-text': s.textPrimary,
    '--mantine-color-bright': s.textPrimary,
    '--mantine-color-dimmed': s.textMuted,
    '--mantine-color-placeholder': s.textMuted,
    '--mantine-color-anchor': accent.fg,
    '--mantine-color-error': tones[scheme].danger.fg,
    '--mantine-color-default': s.surface,
    '--mantine-color-default-hover': s.hover,
    '--mantine-color-default-color': s.textPrimary,
    '--mantine-color-default-border': s.borderDefault,
    '--mantine-color-disabled': s.hover,
    '--mantine-color-disabled-color': s.textMuted,
    '--mantine-color-disabled-border': s.borderSubtle,
    '--mantine-primary-color-contrast': '#FFFFFF',
    ...toneVariables(scheme),
  }
}

export const cssVariablesResolver: CSSVariablesResolver = () => ({
  variables: {
    '--pulse-mono': 'var(--mantine-font-family-monospace)',
  },
  light: schemeVariables('light'),
  dark: schemeVariables('dark'),
})
