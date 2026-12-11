import { ActionIcon, Button, Group, Menu, Modal, Popover, Stack, Text, TextInput, Tooltip } from '@mantine/core'
import { IconBookmark, IconDownload, IconPencil, IconTrash } from '@tabler/icons-react'
import { useState } from 'react'
import type { SavedView } from '@/lib/savedViews'

/** Saved views of the signed-in user, kept in pulsed: apply one, save the current filters under a name, rename, delete. */
export function SavedViewsMenu({
  views,
  onApply,
  onSave,
  onRename,
  onDelete,
  legacyCount = 0,
  onImport,
  saving: busy,
}: {
  views: SavedView[]
  onApply: (v: SavedView) => void
  onSave: (name: string) => void
  onRename?: (v: SavedView, name: string) => void
  onDelete: (v: SavedView) => void
  /** Views left in this browser by earlier versions; offered for import into the account. */
  legacyCount?: number
  onImport?: () => void
  saving?: boolean
}) {
  const [saving, setSaving] = useState(false)
  const [name, setName] = useState('')
  const [renaming, setRenaming] = useState<SavedView | null>(null)
  const [newName, setNewName] = useState('')
  const save = () => {
    if (!name.trim()) return
    onSave(name)
    setName('')
    setSaving(false)
  }
  const rename = () => {
    if (!renaming || !newName.trim()) return
    onRename?.(renaming, newName)
    setRenaming(null)
  }
  return (
    <Group gap="xs">
      <Menu position="bottom-start" width={300} withinPortal>
        <Menu.Target>
          <Button variant="default" leftSection={<IconBookmark size={14} />} aria-label="Saved views">
            Views{views.length ? ` (${views.length})` : ''}
          </Button>
        </Menu.Target>
        <Menu.Dropdown>
          {views.length === 0 && (
            <Text size="xs" c="dimmed" px="sm" py={6}>
              No saved views yet. Set filters, then Save view. Views belong to your account and follow you across browsers.
            </Text>
          )}
          {views.map((v) => (
            <Menu.Item
              key={v.id}
              onClick={() => onApply(v)}
              rightSection={
                <Group gap={2} wrap="nowrap">
                  {onRename && (
                    <Tooltip label="Rename view">
                      <ActionIcon
                        component="span"
                        variant="subtle"
                        aria-label={`Rename view ${v.name}`}
                        onClick={(e) => {
                          e.stopPropagation()
                          setNewName(v.name)
                          setRenaming(v)
                        }}
                      >
                        <IconPencil size={14} />
                      </ActionIcon>
                    </Tooltip>
                  )}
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
                </Group>
              }
            >
              {v.name}
            </Menu.Item>
          ))}
          {legacyCount > 0 && onImport && (
            <>
              <Menu.Divider />
              <Menu.Item leftSection={<IconDownload size={14} />} onClick={onImport}>
                Import {legacyCount} view{legacyCount === 1 ? '' : 's'} from this browser
              </Menu.Item>
            </>
          )}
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
              <Button type="submit" size="xs" disabled={!name.trim()} loading={busy}>
                Save
              </Button>
            </Stack>
          </form>
        </Popover.Dropdown>
      </Popover>
      <Modal opened={renaming !== null} onClose={() => setRenaming(null)} title="Rename view" size="sm">
        <form
          onSubmit={(e) => {
            e.preventDefault()
            rename()
          }}
        >
          <Stack gap="xs">
            <TextInput label="New name" value={newName} onChange={(e) => setNewName(e.currentTarget.value)} maxLength={60} data-autofocus />
            <Group justify="flex-end">
              <Button variant="default" onClick={() => setRenaming(null)}>
                Cancel
              </Button>
              <Button type="submit" disabled={!newName.trim()}>
                Rename
              </Button>
            </Group>
          </Stack>
        </form>
      </Modal>
    </Group>
  )
}
