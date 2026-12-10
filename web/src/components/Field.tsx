import { Input } from '@mantine/core'
import type { ReactNode } from 'react'

/**
 * The one wrapper for a control that is not a Mantine input (a segmented control, a range, a toggle row): the same
 * label, control, hint, error order as the theme gives every input. The hint goes under the control.
 * `span` makes it wider in a FilterBar grid.
 */
export function Field({ label, description, error, span, id, children }: { label: ReactNode; description?: ReactNode; error?: ReactNode; span?: 2 | 3 | 4; id?: string; children: ReactNode }) {
  return (
    <Input.Wrapper label={label} description={description} error={error} id={id} className="pulse-field" style={span ? { gridColumn: `span ${span}` } : undefined}>
      {children}
    </Input.Wrapper>
  )
}
