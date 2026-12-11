import { ActionIcon, Anchor, Badge, Button, Card, CopyButton, Group, Modal, Stack, Table, Text, Tooltip } from '@mantine/core'
import { IconAdjustmentsHorizontal, IconCheck, IconCopy, IconPlugConnectedX, IconRobot, IconTrash } from '@tabler/icons-react'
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
import { ToolsPicker } from '@/features/mcp/ToolsPicker'
import {
  grantSummary,
  mcpSnippets,
  normalizeToolAccess,
  promptsFor,
  toolAccessOf,
  toolAccessProblem,
  toolsLabel,
  type MCPApp,
  type MCPConnection,
  type MCPPromptInfo,
  type MCPToolInfo,
  type ToolAccess,
} from '@/lib/mcp'
import { notifyErr, notifyOk } from '@/lib/notify'

export const Route = createFileRoute('/mcp')({ component: MCP })

function OnOff({ on, testId }: { on: boolean; testId?: string }) {
  return (
    <Badge variant="light" color={on ? 'ok' : 'gray'} data-testid={testId}>
      {on ? 'On' : 'Off'}
    </Badge>
  )
}

/** What the tools dialog edits: an OAuth app or an HTTP token, with its current allowlist (absent: every tool). */
interface ToolsTarget {
  kind: 'app' | 'token'
  id: string
  name: string
  tools?: string[] | null
}

function ToolsBadge({ tools, total, testId }: { tools?: string[] | null; total: number; testId?: string }) {
  const badge = (
    <Badge variant="light" color={tools ? 'warn' : 'gray'} tt="none" data-testid={testId} miw="fit-content" styles={{ root: { flexShrink: 0 }, label: { overflow: 'visible' } }}>
      {toolsLabel(tools, total)}
    </Badge>
  )
  return tools ? (
    <Tooltip label={tools.join(', ')} multiline maw={360}>
      {badge}
    </Tooltip>
  ) : (
    badge
  )
}

/** Limits the MCP tools of an app or token. It only narrows: each tool still checks the grants. */
function ToolsModal({
  target,
  tools,
  prompts,
  saving,
  onClose,
  onSave,
}: {
  target: ToolsTarget
  tools: MCPToolInfo[]
  prompts: MCPPromptInfo[]
  saving: boolean
  onClose: () => void
  onSave: (a: ToolAccess) => void
}) {
  const [value, setValue] = useState<ToolAccess>(() => toolAccessOf(target.tools))
  const problem = toolAccessProblem(value)
  const offered = promptsFor(prompts, value)
  return (
    <Modal opened onClose={onClose} title={`Tools for ${target.name}`} size="lg">
      <Stack gap="sm">
        <Text size="sm" c="dimmed">
          {target.kind === 'app'
            ? 'Applies to every connection of this app from its next call. Tools left out are hidden from it and refused if it calls them.'
            : 'Applies when this token is used as an MCP bearer token, from its next request. It does not change the token API.'}
        </Text>
        <ToolsPicker tools={tools} value={value} onChange={setValue} />
        <Text size="xs" c="dimmed" data-testid="tools-prompts">
          Prompts it gets: {offered.length === 0 ? 'none' : offered.map((p) => p.name).join(', ')}
        </Text>
        {problem && (
          <Text size="xs" c="danger">
            {problem}
          </Text>
        )}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button disabled={problem !== null} loading={saving} onClick={() => onSave(normalizeToolAccess(value))}>
            Save
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

function MCP() {
  const q = useMCPApps()
  const qc = useQueryClient()
  const [disconnecting, setDisconnecting] = useState<{ app: MCPApp; conn: MCPConnection } | null>(null)
  const [deleting, setDeleting] = useState<MCPApp | null>(null)
  const [editing, setEditing] = useState<ToolsTarget | null>(null)
  const done = (msg: string) => {
    notifyOk(msg)
    setDisconnecting(null)
    setDeleting(null)
    setEditing(null)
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
  const saveTools = useMutation({
    mutationFn: async ({ target, access }: { target: ToolsTarget; access: ToolAccess }) =>
      target.kind === 'app'
        ? check(await admin.PUT('/mcp/apps/{id}/tools', { params: { path: { id: target.id } }, body: access }))
        : check(await admin.PUT('/mcp/tokens/{id}/tools', { params: { path: { id: target.id } }, body: access })),
    onSuccess: () => done('Tools saved'),
    onError: notifyErr,
  })
  const d = q.data
  const total = d?.tools.length ?? 0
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
          <CardHeader
            title="Tools"
            description="Every call is checked against the grants of the token or the approved app, and written to the audit log. You can limit each app or token to some of the tools."
          />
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
                {d.tools.map((t) => (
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
      {d?.mcp_enabled && (
        <div className="pulse-row2" style={{ marginBottom: 'var(--mantine-spacing-md)' }}>
          <Card>
            <CardHeader title="Prompts" description="Ready-made requests an app can offer you. An app sees a prompt only if it may use every tool the prompt needs." />
            <Table data-testid="mcp-prompts" verticalSpacing={6}>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Prompt</Table.Th>
                  <Table.Th>Uses</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {d.prompts.map((p) => (
                  <Table.Tr key={p.name}>
                    <Table.Td>
                      <Text size="sm">{p.title}</Text>
                      <Text size="xs" c="dimmed" className="mono">
                        {p.name}
                      </Text>
                    </Table.Td>
                    <Table.Td>
                      <Text size="sm" c="dimmed" className="mono">
                        {p.tools.join(', ')}
                      </Text>
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </Card>
          <Card>
            <CardHeader title="HTTP tokens" description="Active tokens, which apps can also use as MCP bearer tokens, and the tools each may use over MCP." />
            <Table.ScrollContainer minWidth={420}>
              <Table data-testid="mcp-tokens" verticalSpacing={6}>
                <Table.Thead>
                  <Table.Tr>
                    <Table.Th>Token</Table.Th>
                    <Table.Th>Tools</Table.Th>
                    <Table.Th>Last used</Table.Th>
                    <Table.Th />
                  </Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {d.tokens.length === 0 && (
                    <Table.Tr>
                      <Table.Td colSpan={4}>
                        <Text size="sm" c="dimmed">
                          No active tokens.
                        </Text>
                      </Table.Td>
                    </Table.Tr>
                  )}
                  {d.tokens.map((tk) => (
                    <Table.Tr key={tk.id} data-testid={`mcp-token-${tk.name}`}>
                      <Table.Td>
                        <Text size="sm" fw={500}>
                          {tk.name}
                        </Text>
                        <Text size="xs" c="dimmed" className="mono">
                          pulse_{tk.prefix}_…
                        </Text>
                      </Table.Td>
                      <Table.Td>
                        <ToolsBadge tools={tk.tools} total={total} testId={`mcp-token-tools-${tk.name}`} />
                      </Table.Td>
                      <Table.Td>{tk.last_used_at ? timeAgo(tk.last_used_at) : 'never'}</Table.Td>
                      <Table.Td>
                        <Can perm="clients.write">
                          <Group justify="flex-end">
                            <Tooltip label="Limit tools">
                              <ActionIcon aria-label={`Limit the tools of ${tk.name}`} onClick={() => setEditing({ kind: 'token', id: tk.id, name: tk.name, tools: tk.tools })}>
                                <IconAdjustmentsHorizontal size={14} />
                              </ActionIcon>
                            </Tooltip>
                          </Group>
                        </Can>
                      </Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            </Table.ScrollContainer>
          </Card>
        </div>
      )}
      {d?.oauth_enabled && (
        <Card>
          <CardHeader
            title="Connected apps"
            description="Apps that registered themselves to connect with OAuth. Each connection reads only what was approved on the consent page; disconnecting ends it at once."
          />
          <Table.ScrollContainer minWidth={1000}>
            <Table data-testid="mcp-apps" verticalSpacing={8}>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>App</Table.Th>
                  <Table.Th style={{ whiteSpace: 'nowrap' }}>Tools</Table.Th>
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
                    <Table.Td colSpan={7}>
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
                      {i === 0 && (
                        <Table.Td rowSpan={rows.length} style={{ verticalAlign: 'top', whiteSpace: 'nowrap' }}>
                          <ToolsBadge tools={a.tools} total={total} testId={`mcp-app-tools-${a.id}`} />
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
                              <Tooltip label="Limit tools">
                                <ActionIcon aria-label={`Limit the tools of ${a.name}`} onClick={() => setEditing({ kind: 'app', id: a.id, name: a.name, tools: a.tools })}>
                                  <IconAdjustmentsHorizontal size={14} />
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
        <Text size="sm">
          Ends every connection of the app and removes its registration. Its tokens are remembered as revoked until they would have expired, so an app that keeps
          calling is refused without counting as a ban-worthy failure.
        </Text>
      </ConfirmModal>
      {editing && d && (
        <ToolsModal
          key={editing.kind + editing.id}
          target={editing}
          tools={d.tools}
          prompts={d.prompts}
          saving={saveTools.isPending}
          onClose={() => setEditing(null)}
          onSave={(access) => saveTools.mutate({ target: editing, access })}
        />
      )}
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
