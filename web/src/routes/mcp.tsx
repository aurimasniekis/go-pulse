import { ActionIcon, Anchor, Badge, Card, CopyButton, Group, Stack, Table, Text, Tooltip } from '@mantine/core'
import { IconCheck, IconCopy, IconPlugConnectedX, IconRobot, IconTrash } from '@tabler/icons-react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useState } from 'react'
import { admin, check } from '@/api/client'
import { useMCPApps } from '@/api/queries'
import { Can } from '@/components/Can'
import { CardHeader } from '@/components/CardHeader'
import { ConfirmModal } from '@/components/ConfirmModal'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { KeyValueList } from '@/components/KeyValueList'
import { PageHeader } from '@/components/PageHeader'
import { Snippets } from '@/components/Snippets'
import { formatTime, timeAgo } from '@/lib/format'
import { grantSummary, mcpSnippets, mcpTools, type MCPApp, type MCPConnection } from '@/lib/mcp'
import { notifyErr, notifyOk } from '@/lib/notify'

export const Route = createFileRoute('/mcp')({ component: MCP })

function OnOff({ on, testId }: { on: boolean; testId?: string }) {
  return (
    <Badge variant="light" color={on ? 'ok' : 'gray'} data-testid={testId}>
      {on ? 'On' : 'Off'}
    </Badge>
  )
}

function MCP() {
  const q = useMCPApps()
  const qc = useQueryClient()
  const [disconnecting, setDisconnecting] = useState<{ app: MCPApp; conn: MCPConnection } | null>(null)
  const [deleting, setDeleting] = useState<MCPApp | null>(null)
  const done = (msg: string) => {
    notifyOk(msg)
    setDisconnecting(null)
    setDeleting(null)
    void qc.invalidateQueries({ queryKey: ['mcp-apps'] })
  }
  const disconnect = useMutation({
    mutationFn: async (id: string) => check(await admin.POST('/mcp/connections/{id}/revoke', { params: { path: { id } } })),
    onSuccess: () => done('App disconnected'),
    onError: notifyErr,
  })
  const remove = useMutation({
    mutationFn: async (id: string) => check(await admin.DELETE('/mcp/apps/{id}', { params: { path: { id } } })),
    onSuccess: () => done('App deleted'),
    onError: notifyErr,
  })
  const d = q.data
  return (
    <>
      <PageHeader title="MCP apps" description="AI apps such as Claude and ChatGPT read Pulse over the Model Context Protocol, limited to the grants you give them." />
      <ErrorAlert error={q.error} />
      {d && !d.mcp_enabled && (
        <Card mb="md">
          <EmptyState
            icon={IconRobot}
            title="MCP is off"
            description="Set PULSE_MCP=true to serve the MCP endpoint on the public listener, and PULSE_MCP_OAUTH=true to let remote apps connect with OAuth."
            data-testid="mcp-off"
          />
        </Card>
      )}
      {d?.mcp_enabled && (
        <div className="pulse-row2" style={{ marginBottom: 'var(--mantine-spacing-md)' }}>
          <Card>
            <CardHeader title="Connect with a token" description="For apps that accept a header, such as Claude Code. Create an HTTP token with state or subscribe grants and use it as the bearer token." />
            <Snippets snippets={mcpSnippets(d.mcp_url)} />
          </Card>
          <Card>
            <CardHeader title="Server" />
            <KeyValueList
              testId="mcp-server"
              rows={[
                {
                  label: 'MCP URL',
                  mono: true,
                  value: d.mcp_url ? (
                    <Group gap={4} wrap="nowrap" justify="flex-end">
                      <Text size="sm" className="mono" truncate>
                        {d.mcp_url}
                      </Text>
                      <CopyButton value={d.mcp_url}>
                        {({ copied, copy }) => (
                          <ActionIcon size="sm" onClick={copy} aria-label="Copy the MCP URL">
                            {copied ? <IconCheck size={12} /> : <IconCopy size={12} />}
                          </ActionIcon>
                        )}
                      </CopyButton>
                    </Group>
                  ) : (
                    'Set PULSE_PUBLIC_URL'
                  ),
                },
                { label: 'HTTP tokens', value: <Anchor component={Link} to="/tokens" size="sm">Manage tokens</Anchor> },
                { label: 'OAuth for remote apps', value: <OnOff on={d.oauth_enabled} testId="mcp-oauth" /> },
                { label: 'Self-registration', value: <OnOff on={d.registration_enabled} /> },
                { label: 'Scopes an app can ask for', value: d.scopes.map((s) => s.scope).join(', '), mono: true },
              ]}
            />
          </Card>
        </div>
      )}
      {d?.mcp_enabled && (
        <Card mb="md">
          <CardHeader title="Tools" description="Every call is checked against the grants of the token or the approved app, and written to the audit log." />
          <Table.ScrollContainer minWidth={640}>
            <Table data-testid="mcp-tools" verticalSpacing={6}>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Tool</Table.Th>
                  <Table.Th>What it does</Table.Th>
                  <Table.Th>Needs</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {mcpTools.map((t) => (
                  <Table.Tr key={t.name}>
                    <Table.Td>
                      <Text size="sm" className="mono">
                        {t.name}
                      </Text>
                    </Table.Td>
                    <Table.Td>{t.does}</Table.Td>
                    <Table.Td>
                      <Text size="sm" c="dimmed">
                        {t.needs}
                      </Text>
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        </Card>
      )}
      {d?.oauth_enabled && (
        <Card>
          <CardHeader
            title="Connected apps"
            description="Apps that registered themselves to connect with OAuth. Each connection reads only what was approved on the consent page; disconnecting ends it at once."
          />
          <Table.ScrollContainer minWidth={860}>
            <Table data-testid="mcp-apps" verticalSpacing={8}>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>App</Table.Th>
                  <Table.Th>Grants</Table.Th>
                  <Table.Th>Approved by</Table.Th>
                  <Table.Th>Last used</Table.Th>
                  <Table.Th>Expires</Table.Th>
                  <Table.Th />
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {d.apps.length === 0 && (
                  <Table.Tr>
                    <Table.Td colSpan={6}>
                      <EmptyState title="No apps yet." description={`Add Pulse as a connector in the app with the MCP URL. The app sends you to a consent page here to approve it.`} py="md" />
                    </Table.Td>
                  </Table.Tr>
                )}
                {d.apps.map((a) => {
                  const rows = a.connections.length > 0 ? a.connections : [null]
                  return rows.map((c, i) => (
                    <Table.Tr key={a.id + (c?.id ?? '')} data-testid={`mcp-app-${a.id}`}>
                      {i === 0 && (
                        <Table.Td rowSpan={rows.length} style={{ verticalAlign: 'top' }}>
                          <Stack gap={2}>
                            <Group gap={6} wrap="nowrap">
                              <Text size="sm" fw={500}>
                                {a.name}
                              </Text>
                              <Badge size="xs" variant="light" color="warn">
                                Self-registered
                              </Badge>
                            </Group>
                            <Text size="xs" c="dimmed" className="mono">
                              {a.redirect_uris.map((u) => new URL(u).host).join(', ')}
                            </Text>
                            <Text size="xs" c="dimmed">
                              Registered {timeAgo(a.created_at)}
                            </Text>
                          </Stack>
                        </Table.Td>
                      )}
                      {c ? (
                        <>
                          <Table.Td>
                            <Text size="sm" className="mono" truncate maw={320}>
                              {grantSummary(c.grants)}
                            </Text>
                          </Table.Td>
                          <Table.Td>{c.approved_by}</Table.Td>
                          <Table.Td>{c.last_used_at ? `${timeAgo(c.last_used_at)}${c.last_used_ip ? ` from ${c.last_used_ip}` : ''}` : 'never'}</Table.Td>
                          <Table.Td>{formatTime(c.expires_at)}</Table.Td>
                        </>
                      ) : (
                        <Table.Td colSpan={4}>
                          <Text size="sm" c="dimmed">
                            Not connected
                          </Text>
                        </Table.Td>
                      )}
                      <Table.Td>
                        <Can perm="clients.write">
                          <Group gap={4} wrap="nowrap" justify="flex-end">
                            {c && (
                              <Tooltip label="Disconnect">
                                <ActionIcon color="danger" aria-label={`Disconnect ${a.name}`} onClick={() => setDisconnecting({ app: a, conn: c })}>
                                  <IconPlugConnectedX size={14} />
                                </ActionIcon>
                              </Tooltip>
                            )}
                            {i === 0 && (
                              <Tooltip label="Delete app">
                                <ActionIcon color="danger" variant="subtle" aria-label={`Delete ${a.name}`} onClick={() => setDeleting(a)}>
                                  <IconTrash size={14} />
                                </ActionIcon>
                              </Tooltip>
                            )}
                          </Group>
                        </Can>
                      </Table.Td>
                    </Table.Tr>
                  ))
                })}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        </Card>
      )}
      <ConfirmModal
        opened={disconnecting !== null}
        onClose={() => setDisconnecting(null)}
        title={`Disconnect ${disconnecting?.app.name ?? ''}`}
        confirmText={disconnecting?.app.name ?? ''}
        action="Disconnect"
        loading={disconnect.isPending}
        onConfirm={() => disconnecting && disconnect.mutate(disconnecting.conn.id)}
      >
        <Text size="sm">The app's tokens stop working at once. It can ask to connect again, and you decide on the consent page.</Text>
      </ConfirmModal>
      <ConfirmModal
        opened={deleting !== null}
        onClose={() => setDeleting(null)}
        title={`Delete ${deleting?.name ?? ''}`}
        confirmText={deleting?.name ?? ''}
        loading={remove.isPending}
        onConfirm={() => deleting && remove.mutate(deleting.id)}
      >
        <Text size="sm">Ends every connection of the app and removes its registration.</Text>
      </ConfirmModal>
      {d && d.mcp_enabled && !d.oauth_enabled && (
        <Text size="xs" c="dimmed" mt="xs">
          Remote apps such as ChatGPT connect with OAuth: set PULSE_MCP_OAUTH=true and an https PULSE_PUBLIC_URL.
        </Text>
      )}
      <Text size="xs" mt="sm">
        <Link to="/audit" search={{ action: 'mcp.' }} className="pulse-link">
          Tool calls in the audit log
        </Link>
      </Text>
    </>
  )
}
