import { Kbd, Popover, Stack, Group, Text } from '@mantine/core'
import type { ReactElement } from 'react'

const keys: [string[], string][] = [
  [['Tab'], 'Focus the event table'],
  [['↑', '↓'], 'Move the active row'],
  [['Enter'], 'Open the active row in the pane'],
  [['j', 'k'], 'Next / previous event'],
  [[']', '['], 'Next / previous event'],
  [['Esc'], 'Close the detail pane'],
  [['/'], 'Focus the subject filter'],
]

/** A popover listing the Explorer's keyboard shortcuts around its trigger. */
export function Shortcuts({ children }: { children: ReactElement }) {
  return (
    <Popover position="bottom-end" withArrow shadow="md">
      <Popover.Target>{children}</Popover.Target>
      <Popover.Dropdown>
        <Stack gap={6} w={280} aria-label="Keyboard shortcuts" role="group">
          {keys.map(([k, what]) => (
            <Group key={what + k.join()} justify="space-between" wrap="nowrap">
              <Text size="xs">{what}</Text>
              <Group gap={4} wrap="nowrap">
                {k.map((x) => (
                  <Kbd key={x}>{x}</Kbd>
                ))}
              </Group>
            </Group>
          ))}
        </Stack>
      </Popover.Dropdown>
    </Popover>
  )
}
