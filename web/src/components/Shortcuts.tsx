import { Kbd, Popover, Stack, Group, Text } from '@mantine/core'
import type { ReactElement } from 'react'

export type KeyList = [string[], string][]

const explorerKeys: KeyList = [
  [['Tab'], 'Focus the event table'],
  [['↑', '↓'], 'Move the active row'],
  [['Enter'], 'Open the active row in the pane'],
  [['j', 'k'], 'Next / previous event'],
  [[']', '['], 'Next / previous event'],
  [['Esc'], 'Close the detail pane'],
  [['f'], 'Focus the subject filter'],
]

/** A popover listing a page's keyboard shortcuts (the Explorer's by default) around its trigger. */
export function Shortcuts({ children, keys = explorerKeys }: { children: ReactElement; keys?: KeyList }) {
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
