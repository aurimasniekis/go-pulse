import { Group, Stack, Text, Title } from '@mantine/core'
import type { ReactNode } from 'react'

/** The heading row of a card: title, optional description, optional actions on the right. */
export function CardHeader({ title, description, actions, mb = 'xs' }: { title: ReactNode; description?: ReactNode; actions?: ReactNode; mb?: string }) {
  return (
    <Group justify="space-between" align="flex-start" wrap="nowrap" mb={mb}>
      <Stack gap={2}>
        <Title order={5}>{title}</Title>
        {description && (
          <Text size="xs" c="dimmed">
            {description}
          </Text>
        )}
      </Stack>
      {actions && (
        <Group gap="xs" wrap="nowrap">
          {actions}
        </Group>
      )}
    </Group>
  )
}
