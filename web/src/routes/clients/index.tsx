import { Anchor, Badge, Button, Group, Modal, NumberInput, Stack, Table, TagsInput, Text, TextInput, Textarea, Tooltip } from '@mantine/core'
import { useForm } from '@mantine/form'
import { IconPlus } from '@tabler/icons-react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useState } from 'react'
import { admin, unwrap, type ClientDTO, type Grant } from '@/api/client'
import { useClients, useSystemInfo } from '@/api/queries'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { cleanGrants, GrantsEditor } from '@/components/GrantsEditor'
import { PageHeader } from '@/components/PageHeader'
import { Can } from '@/components/Can'
import { SecretModal } from '@/components/SecretModal'
import { Snippets } from '@/components/Snippets'
import { statusColor } from '@/lib/status'
import { timeAgo } from '@/lib/format'
import { notifyErr } from '@/lib/notify'
import { clientSnippets } from '@/lib/snippets'

export const Route = createFileRoute('/clients/')({ component: Clients })

export function StatusBadge({ c }: { c: ClientDTO }) {
  const color = c.status === 'active' && c.expires_soon ? 'warn' : statusColor(c.status)
  return (
    <Badge color={color} variant="light">
      {c.status === 'active' && c.expires_soon ? 'expires soon' : c.status}
    </Badge>
  )
}

/** One grant as a short label: "publish evt.home.>", "blobs". */
export function grantLabel(g: Grant): string {
  return g.action === 'blobs' ? 'blobs' : `${g.action} ${g.subject}${g.name ? ` (${g.name})` : ''}`
}

export function grantSummary(gs: Grant[]): string {
  if (!gs.length) return 'no grants'
  return gs.map(grantLabel).join(', ')
}

const SHOWN_GRANTS = 4

/** Grants as wrapped chips; past SHOWN_GRANTS the rest collapse into "+N more" with the full list on hover. */
export function GrantChips({ grants }: { grants: Grant[] }) {
  if (!grants.length) {
    return (
      <Text size="sm" c="dimmed">
        no grants
      </Text>
    )
  }
  const shown = grants.slice(0, SHOWN_GRANTS)
  const rest = grants.slice(SHOWN_GRANTS)
  return (
    <Group gap={4} data-testid="grant-chips">
      {shown.map((g) => (
        <Badge key={grantLabel(g)} size="sm" variant="light" color="gray" tt="none" ff="monospace" fw={400} title={grantLabel(g)}>
          {grantLabel(g)}
        </Badge>
      ))}
      {rest.length > 0 && (
        <Tooltip
          label={grants.map(grantLabel).join('\n')}
          multiline
          maw={480}
          events={{ hover: true, focus: true, touch: true }}
          style={{ whiteSpace: 'pre-line', fontFamily: 'var(--mantine-font-family-monospace)' }}
        >
          <Badge
            component="button"
            type="button"
            size="sm"
            variant="outline"
            color="gray"
            tt="none"
            fw={500}
            aria-label={`${rest.length} more grants: show all`}
            style={{ cursor: 'default' }}
          >
            +{rest.length} more
          </Badge>
        </Tooltip>
      )}
    </Group>
  )
}

export interface IssuedState {
  name: string
  creds: string
  grants: Grant[]
}

/** The once-only .creds modal with connection snippets. */
export function CredsModal({ issued, onClose }: { issued: IssuedState | null; onClose: () => void }) {
  const sys = useSystemInfo()
  return (
    <SecretModal secret={issued?.creds ?? null} title={`Credentials for ${issued?.name ?? ''}`} filename={`${issued?.name}.creds`} onClose={onClose}>
      {issued && sys.data && (
        <Snippets snippets={clientSnippets({ name: issued.name, natsUrl: sys.data.connect.nats_url, publicUrl: sys.data.connect.public_url, grants: issued.grants })} />
      )}
    </SecretModal>
  )
}

function CreateClient({ opened, onClose, onIssued }: { opened: boolean; onClose: () => void; onIssued: (i: IssuedState) => void }) {
  const qc = useQueryClient()
  const form = useForm({
    initialValues: { name: '', description: '', tags: [] as string[], grants: [] as Grant[], days: 365 },
    validate: { name: (v) => (/^[a-z0-9][a-z0-9_.-]{0,63}$/.test(v) ? null : 'lowercase letters, digits, _ . -') },
  })
  const create = useMutation({
    mutationFn: async (v: typeof form.values) =>
      unwrap(
        await admin.POST('/clients', {
          body: { name: v.name, description: v.description || undefined, tags: v.tags, grants: cleanGrants(v.grants), expires_in_days: v.days },
        }),
      ),
    onSuccess: (r, v) => {
      void qc.invalidateQueries({ queryKey: ['clients'] })
      onIssued({ name: r.client.name, creds: r.creds, grants: cleanGrants(v.grants) })
      form.reset()
      onClose()
    },
    onError: notifyErr,
  })
  return (
    <Modal opened={opened} onClose={onClose} title="Create client" size="xl">
      <form onSubmit={form.onSubmit((v) => create.mutate(v))}>
        <Stack gap="sm">
          <Group grow>
            <TextInput label="Name" placeholder="home-assistant" required {...form.getInputProps('name')} />
            <NumberInput label="Credentials valid for (days)" min={1} max={3650} {...form.getInputProps('days')} />
          </Group>
          <Textarea label="Description" autosize minRows={1} {...form.getInputProps('description')} />
          <TagsInput label="Tags" {...form.getInputProps('tags')} />
          <div>
            <Text size="xs" fw={500} mb={4}>
              Grants
            </Text>
            <GrantsEditor value={form.values.grants} onChange={(g) => form.setFieldValue('grants', g)} />
          </div>
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending}>
              Create and issue credentials
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  )
}

function Clients() {
  const clients = useClients()
  const [creating, setCreating] = useState(false)
  const [issued, setIssued] = useState<IssuedState | null>(null)
  return (
    <>
      <PageHeader
        title="Clients"
        description="Tool identities on NATS. New clients have no permissions until you add grants."
        actions={
          <Can perm="clients.write">
            <Button leftSection={<IconPlus size={14} />} onClick={() => setCreating(true)}>
              Create client
            </Button>
          </Can>
        }
      />
      <ErrorAlert error={clients.error} />
      <Table.ScrollContainer minWidth={960}>
        <Table striped data-testid="clients-table">
          <Table.Thead>
            <Table.Tr>
              <Table.Th miw={160}>Name</Table.Th>
              <Table.Th miw={130}>Status</Table.Th>
              <Table.Th w="42%">Grants</Table.Th>
              <Table.Th ta="right" w={1}>Connections</Table.Th>
              <Table.Th w={1}>Expires</Table.Th>
              <Table.Th w={1}>Created</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {clients.data?.length === 0 && (
              <Table.Tr>
                <Table.Td colSpan={6}>
                  <EmptyState title="No clients yet." py="md" />
                </Table.Td>
              </Table.Tr>
            )}
            {(clients.data ?? []).map((c) => (
              <Table.Tr key={c.id}>
                <Table.Td>
                  <Group gap={4} align="center" style={{ overflowWrap: 'anywhere' }}>
                    <Anchor size="sm" fw={500} renderRoot={(p) => <Link {...p} to="/clients/$id" params={{ id: c.id }} />}>
                      {c.name}
                    </Anchor>
                    {c.tags.map((t) => (
                      <Badge key={t} size="xs" variant="outline" color="gray">
                        {t}
                      </Badge>
                    ))}
                  </Group>
                </Table.Td>
                <Table.Td style={{ whiteSpace: 'nowrap', minWidth: 130 }}>
                  <StatusBadge c={c} />
                </Table.Td>
                <Table.Td>
                  <GrantChips grants={c.grants} />
                </Table.Td>
                <Table.Td ta="right">{c.connections}</Table.Td>
                <Table.Td style={{ whiteSpace: 'nowrap' }}>{new Date(c.expires_at).toLocaleDateString()}</Table.Td>
                <Table.Td style={{ whiteSpace: 'nowrap' }}>{timeAgo(c.created_at)}</Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
      <CreateClient opened={creating} onClose={() => setCreating(false)} onIssued={setIssued} />
      <CredsModal issued={issued} onClose={() => setIssued(null)} />
    </>
  )
}
