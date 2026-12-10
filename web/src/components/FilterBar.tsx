import { Badge, Button, Group, Paper } from '@mantine/core'
import { IconFilter, IconX } from '@tabler/icons-react'
import type { FormEvent, ReactNode } from 'react'

/**
 * The shared filter bar (Explorer, Audit): a responsive grid of fields (use Field or a Mantine input with a label), then
 * Reset and Apply at the right and optional `extra` controls (saved views, a count) at the left. Submitting the form
 * applies; `applyDisabled` blocks it while the draft is invalid.
 */
export function FilterBar({
  onApply,
  onReset,
  applyDisabled,
  extra,
  activeCount,
  children,
  testId,
}: {
  onApply: () => void
  onReset: () => void
  applyDisabled?: boolean
  extra?: ReactNode
  /** Filters in the applied view: shown as a badge next to Reset. */
  activeCount?: number
  children: ReactNode
  testId?: string
}) {
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (!applyDisabled) onApply()
  }
  return (
    <Paper withBorder p="sm" mb="sm" data-testid={testId}>
      <form onSubmit={submit} aria-label="Filters">
        <div className="pulse-filters">{children}</div>
        <Group justify="space-between" mt="sm" gap="xs">
          <Group gap="xs">{extra}</Group>
          <Group gap="xs">
            <Button variant="subtle" color="gray" leftSection={<IconX size={14} />} onClick={onReset}>
              Reset
              {!!activeCount && (
                <Badge ml={6} size="xs" circle variant="light" aria-label={`${activeCount} active filters`}>
                  {activeCount}
                </Badge>
              )}
            </Button>
            <Button type="submit" leftSection={<IconFilter size={14} />} disabled={applyDisabled}>
              Apply
            </Button>
          </Group>
        </Group>
      </form>
    </Paper>
  )
}
