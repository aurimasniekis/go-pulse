import { ActionIcon, Button, Group, Menu, Popover, Stack, Text, TextInput, Tooltip } from '@mantine/core'
import { IconBookmark, IconTrash } from '@tabler/icons-react'
import { useState } from 'react'
import type { SavedView } from '@/lib/savedViews'

/** Saved views kept in the browser: apply one, save the current filters under a name, delete. */
export function SavedViewsMenu({
  views,
  onApply,
  onSave,
  onDelete,
}: {
  views: SavedView[]
  onApply: (v: SavedView) => void
  onSave: (name: string) => void
  onDelete: (v: SavedView) => void
}) {
  const [saving, setSaving] = useState(false)
  const [name, setName] = useState('')
  const save = () => {
    if (!name.trim()) return
    onSave(name)
    setName('')
    setSaving(false)
  }
  return (
    <Group gap="xs">
      <Menu position="bottom-start" width={280} withinPortal>
        <Menu.Target>
          <Button variant="default" leftSection={<IconBookmark size={14} />} aria-label="Saved views">
            Views{views.length ? ` (${views.length})` : ''}
          </Button>
        </Menu.Target>
        <Menu.Dropdown>
          {views.length === 0 && (
            <Text size="xs" c="dimmed" px="sm" py={6}>
              No saved views yet. Set filters, then Save view. Views stay in this browser.
            </Text>
          )}
          {views.map((v) => (
            <Menu.Item
              key={v.id}
              onClick={() => onApply(v)}
              rightSection={
                <Tooltip label="Delete view">
                  <ActionIcon
                    component="span"
                    variant="subtle"
                    color="danger"
                    aria-label={`Delete view ${v.name}`}
                    onClick={(e) => {
                      e.stopPropagation()
                      onDelete(v)
                    }}
                  >
                    <IconTrash size={14} />
                  </ActionIcon>
                </Tooltip>
              }
            >
              {v.name}
            </Menu.Item>
          ))}
        </Menu.Dropdown>
      </Menu>
      <Popover opened={saving} onChange={setSaving} position="bottom-start" withArrow trapFocus>
        <Popover.Target>
          <Button variant="subtle" color="gray" onClick={() => setSaving((s) => !s)}>
            Save view
          </Button>
        </Popover.Target>
        <Popover.Dropdown>
          <form
            onSubmit={(e) => {
              e.preventDefault()
              save()
            }}
          >
            <Stack gap="xs" w={240}>
              <TextInput label="View name" description="Saved with the applied filters." value={name} onChange={(e) => setName(e.currentTarget.value)} maxLength={60} data-autofocus />
              <Button type="submit" size="xs" disabled={!name.trim()}>
                Save
              </Button>
            </Stack>
          </form>
        </Popover.Dropdown>
      </Popover>
    </Group>
  )
}
