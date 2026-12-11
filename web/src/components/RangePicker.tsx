import { Select, TextInput } from '@mantine/core'
import { useState } from 'react'
import { fromLocalInput, presetFor, presetRange, rangeError, rangePresets, toLocalInput, type TimeRange } from '@/lib/range'

/**
 * A time range with a start and an end: a preset (Any time, Last hour, … Custom) fills the start (open end); Start and End
 * accept any instant, so both "from X" and "until Y" work, in any direction of reading. Renders three fields for a
 * FilterBar grid (wrap them in a Group elsewhere). Presets become absolute instants when picked.
 */
export function RangePicker({
  value,
  onChange,
  label = 'Range',
  error,
}: {
  value: TimeRange
  onChange: (r: TimeRange) => void
  label?: string
  /** An error from the caller (a clash with another filter), shown under End next to the range's own. */
  error?: string | null
}) {
  const [custom, setCustom] = useState(() => presetFor(value) === 'custom')
  const preset = custom ? 'custom' : presetFor(value)
  const own = rangeError(value)
  const shown = own ?? error ?? undefined
  return (
    <>
      <Select
        label={label}
        data={rangePresets}
        value={preset}
        allowDeselect={false}
        onChange={(v) => {
          const p = v ?? 'any'
          setCustom(p === 'custom')
          if (p !== 'custom') onChange(presetRange(p))
        }}
        data-testid="range-preset"
      />
      <TextInput
        label="Start"
        type="datetime-local"
        step={1}
        value={toLocalInput(value.start)}
        onChange={(e) => {
          setCustom(true)
          onChange({ ...value, start: fromLocalInput(e.currentTarget.value) })
        }}
        error={!!shown}
        aria-invalid={!!shown}
      />
      <TextInput
        label="End"
        type="datetime-local"
        step={1}
        value={toLocalInput(value.end)}
        onChange={(e) => {
          setCustom(true)
          onChange({ ...value, end: fromLocalInput(e.currentTarget.value) })
        }}
        error={shown}
        aria-invalid={!!shown}
      />
    </>
  )
}
