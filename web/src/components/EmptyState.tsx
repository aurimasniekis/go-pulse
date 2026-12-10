import { Stack, Text } from '@mantine/core'
import type { ComponentType, ReactNode } from 'react'

/** The one empty-state block: icon, a sentence-case title, an optional hint and an optional action. */
export function EmptyState({
  icon: Icon,
  title,
  description,
  action,
  py = 'xl',
  ...rest
}: {
  icon?: ComponentType<{ size?: number; stroke?: number }>
  title: string
  description?: ReactNode
  action?: ReactNode
  py?: string
  'data-testid'?: string
}) {
  return (
    <Stack align="center" gap={6} py={py} ta="center" {...rest}>
      {Icon && (
        <Text c="dimmed" component="span" lh={1} aria-hidden>
          <Icon size={28} stroke={1.4} />
        </Text>
      )}
      <Text fw={500} size="sm">
        {title}
      </Text>
      {description && (
        <Text size="xs" c="dimmed" maw={420}>
          {description}
        </Text>
      )}
      {action}
    </Stack>
  )
}
