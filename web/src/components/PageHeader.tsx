import { Group, Stack, Text, Title } from '@mantine/core'
import { useRouterState } from '@tanstack/react-router'
import type { ComponentType, ReactNode } from 'react'
import { nav } from '@/lib/nav'

type Icon = ComponentType<{ size?: number; stroke?: number }>

/** The nav entry whose section the path is in; its icon is the page's icon unless one is passed. */
export function iconForPath(path: string): Icon | undefined {
  return nav.find((n) => (n.to === '/' ? path === '/' : path === n.to || path.startsWith(n.to + '/')))?.icon
}

export function PageHeader({ title, description, actions, icon }: { title: string; description?: string; actions?: ReactNode; icon?: Icon }) {
  const path = useRouterState({ select: (s) => s.location.pathname })
  const Icon = icon ?? iconForPath(path)
  return (
    <Group justify="space-between" align="flex-end" mb="md" wrap="nowrap">
      <Group gap="sm" align="flex-start" wrap="nowrap">
        {Icon && (
          <span className="pulse-page-icon" aria-hidden>
            <Icon size={18} stroke={1.7} />
          </span>
        )}
        <Stack gap={2}>
          <Title order={3}>{title}</Title>
          {description && <Text size="sm" c="dimmed">{description}</Text>}
        </Stack>
      </Group>
      {actions && <Group gap="xs">{actions}</Group>}
    </Group>
  )
}
