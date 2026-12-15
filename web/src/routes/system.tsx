import { Alert, Badge, Button, Card, Code, CopyButton, Group, SimpleGrid, Stack, Table, Text, Title, Tooltip } from '@mantine/core'
import { IconAlertTriangle, IconCertificate, IconCheck, IconCopy } from '@tabler/icons-react'
import { createFileRoute, Link } from '@tanstack/react-router'
import type { ReactNode } from 'react'
import { useCertificates, useConnections, useSlowConsumers, useSystemInfo } from '@/api/queries'
import { CardHeader } from '@/components/CardHeader'
import { ErrorAlert } from '@/components/ErrorAlert'
import { PageHeader } from '@/components/PageHeader'
import { expiryBadge } from '@/lib/certs'
import { formatBytes, formatCompact, formatGoDuration, formatNumber, formatTime, timeAgo } from '@/lib/format'
import { filesystemText, onDiskText, pulsedVersionText } from '@/lib/overview'
import { slowByKindText, slowReasonText, slowWho } from '@/lib/slow'

export const Route = createFileRoute('/system')({ component: System })

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <Group justify="space-between" wrap="nowrap" gap="md">
      <Text size="sm" c="dimmed">
        {label}
      </Text>
      <Text size="sm" ta="right" component="div">
        {children}
      </Text>
    </Group>
  )
}

function System() {
  const info = useSystemInfo()
  const certs = useCertificates()
  const conns = useConnections()
  const slow = useSlowConsumers()
  const s = info.data
  const srv = s?.server
  const rt = s?.runtime
  const acme = certs.data?.acme
  return (
    <>
      <PageHeader
        title="System"
        description="Server, NATS, connections and certificates. Prometheus metrics are on the metrics listener (/metrics, host loopback)."
      />
      <ErrorAlert error={info.error ?? certs.error} />
      <SimpleGrid cols={{ base: 1, md: 3 }} mb="sm">
        <Card>
          <CardHeader title="pulsed" />
          <Stack gap={6}>
            <Row label="Version">
              <Code>{s ? pulsedVersionText(s) : '…'}</Code>
            </Row>
            <Row label="Profile">{s?.profile}</Row>
            <Row label="Ready">
              <Badge variant="dot" color={s?.ready ? 'ok' : 'danger'}>
                {s?.ready ? 'ready' : 'not ready'}
              </Badge>
            </Row>
            <Row label="Started">{rt?.started ? timeAgo(rt.started) : ''}</Row>
            <Row label="Go">{rt ? `${rt.go_version} · ${rt.cpus} CPUs` : ''}</Row>
            <Row label="Goroutines">{formatNumber(rt?.goroutines)}</Row>
            <Row label="Heap / from OS">{rt ? `${formatBytes(rt.heap_bytes)} / ${formatBytes(rt.sys_bytes)}` : ''}</Row>
            <Row label="GC cycles">{formatNumber(rt?.gc_cycles)}</Row>
          </Stack>
        </Card>
        <Card>
          <CardHeader title="NATS" />
          <Stack gap={6}>
            <Row label="Connection">
              <Badge variant="dot" color={s?.nats.connected ? 'ok' : 'danger'}>
                {s?.nats.connected ? 'connected' : 'disconnected'}
              </Badge>
            </Row>
            <Row label="Server">{s?.nats.server_name}</Row>
            <Row label="Version">{s?.nats.version}</Row>
            <Row label="RTT">{s ? `${s.nats.rtt_ms.toFixed(2)} ms` : ''}</Row>
            <Row label="Uptime">{srv?.uptime}</Row>
            <Row label="Memory / CPU">{srv ? `${formatBytes(srv.mem_bytes)} · ${srv.cpu_percent.toFixed(1)}%` : ''}</Row>
            <Row label="Connections">{srv ? `${formatNumber(srv.connections)} (${formatNumber(srv.total_connections)} since start)` : ''}</Row>
            <Row label="Messages in / out">{srv ? `${formatCompact(srv.in_msgs)} / ${formatCompact(srv.out_msgs)}` : ''}</Row>
            <Row label="Slow consumers">
              {srv && (
                <Link to="/system" hash="slow-consumers" className="pulse-link">
                  <Badge variant="light" color={srv.slow_consumers > 0 ? 'warn' : 'gray'} style={{ cursor: 'pointer' }}>
                    {formatNumber(srv.slow_consumers)}
                  </Badge>
                </Link>
              )}
            </Row>
          </Stack>
        </Card>
        <Card>
          <CardHeader title="JetStream" />
          <Stack gap={6}>
            <Row label="Data (uncompressed)">
              {formatBytes(s?.jetstream?.storage)}
              {s?.jetstream?.config.max_storage ? ` of ${formatBytes(s.jetstream.config.max_storage)}` : ''}
            </Row>
            <Row label="On disk (compressed)">{onDiskText(s)}</Row>
            <Row label="Filesystem">{filesystemText(s)}</Row>
            <Row label="Memory">{formatBytes(s?.jetstream?.memory)}</Row>
            <Row label="Streams / consumers">
              {s?.jetstream ? `${s.jetstream.streams} / ${s.jetstream.consumers}` : ''}
            </Row>
            <Row label="Messages">{formatNumber(s?.jetstream?.messages)}</Row>
            <Row label="API errors">{s?.jetstream ? `${formatNumber(s.jetstream.api.errors)} of ${formatNumber(s.jetstream.api.total)}` : ''}</Row>
          </Stack>
        </Card>
      </SimpleGrid>

      <Card mb="sm" id="slow-consumers" data-testid="slow-consumers">
        <Group justify="space-between" mb="xs">
          <Title order={5}>Slow consumers</Title>
          <Text size="xs" c="dimmed">
            {slow.data && slow.data.total > 0 ? `${formatNumber(slow.data.total)} since start · ${slowByKindText(slow.data.by_kind)}` : ''}
          </Text>
        </Group>
        <ErrorAlert error={slow.error} />
        {!slow.data || slow.data.total === 0 ? (
          <Text size="sm" c="dimmed">
            The server has not disconnected any slow consumer since it started.
          </Text>
        ) : (
          <>
            <Text size="xs" c="dimmed" mb="xs">
              The server disconnects a connection it cannot send to fast enough (its pending bytes grow past the limit, or a write times out). It keeps
              the most recent closed connections; older ones, and routes, gateways and leaf nodes, are only counted.
            </Text>
            {slow.data.events.length === 0 ? (
              <Text size="sm" c="dimmed">
                None of them is in the server's closed connection list any more.
              </Text>
            ) : (
              <Table.ScrollContainer minWidth={760}>
                <Table data-testid="slow-events" verticalSpacing={4}>
                  <Table.Thead>
                    <Table.Tr>
                      <Table.Th>When</Table.Th>
                      <Table.Th>Consumer</Table.Th>
                      <Table.Th>Connection</Table.Th>
                      <Table.Th>Reason</Table.Th>
                      <Table.Th ta="right">Pending</Table.Th>
                      <Table.Th>Subscriptions</Table.Th>
                    </Table.Tr>
                  </Table.Thead>
                  <Table.Tbody>
                    {slow.data.events.map((e) => (
                      <Table.Tr key={`${e.cid}-${e.time}`}>
                        <Table.Td className="pulse-nowrap">
                          <Tooltip label={formatTime(e.time)}>
                            <Text size="sm">{timeAgo(e.time)}</Text>
                          </Tooltip>
                        </Table.Td>
                        <Table.Td>
                          {e.client_id ? (
                            <Link to="/clients/$id" params={{ id: e.client_id }} className="pulse-link">
                              {slowWho(e)}
                            </Link>
                          ) : (
                            <Text size="sm">{slowWho(e)}</Text>
                          )}
                          <Text size="xs" c="dimmed">
                            {e.kind}
                          </Text>
                        </Table.Td>
                        <Table.Td>
                          <Text size="sm" ff="monospace">
                            {e.connection_name || `cid ${e.cid}`}
                          </Text>
                          <Text size="xs" c="dimmed" ff="monospace">
                            {e.ip}
                          </Text>
                        </Table.Td>
                        <Table.Td>
                          <Badge variant="light" color="warn">
                            {slowReasonText(e.reason)}
                          </Badge>
                        </Table.Td>
                        <Table.Td ta="right">
                          <Text size="sm" ff="monospace">
                            {formatBytes(e.pending_bytes)}
                          </Text>
                        </Table.Td>
                        <Table.Td>
                          <Text size="xs" c="dimmed" ff="monospace">
                            {e.subjects?.length ? e.subjects.join(', ') : `${e.subscription_count}`}
                          </Text>
                        </Table.Td>
                      </Table.Tr>
                    ))}
                  </Table.Tbody>
                </Table>
              </Table.ScrollContainer>
            )}
          </>
        )}
      </Card>

      <Card mb="sm">
        <CardHeader title="Connect" />
        <Stack gap={6}>
          <Row label="NATS (tools)">
            <Code>{s?.connect.nats_url}</Code>
          </Row>
          <Row label="Public HTTP API">
            <Code>{s?.connect.public_url || '—'}</Code>
          </Row>
          <Row label="Internal CA">
            <CopyButton value={s?.connect.ca_cert ?? ''}>
              {({ copied, copy }) => (
                <Button size="compact-xs" variant="default" leftSection={copied ? <IconCheck size={12} /> : <IconCopy size={12} />} onClick={copy}>
                  {copied ? 'Copied' : 'Copy PEM'}
                </Button>
              )}
            </CopyButton>
          </Row>
        </Stack>
      </Card>

      {acme && (
        <Card mb="sm" data-testid="acme-status">
          <Group justify="space-between" mb="xs">
            <Title order={5}>Let's Encrypt for {acme.domain}</Title>
            <Badge variant="dot" color={acme.last_error ? 'danger' : acme.verified ? 'ok' : 'warn'}>
              {acme.last_error ? 'renewal failing' : acme.verified ? 'served by NATS' : 'not verified yet'}
            </Badge>
          </Group>
          {acme.last_error && (
            <Alert color="danger" icon={<IconAlertTriangle size={16} />} mb="xs" title="Last attempt failed">
              <Text size="sm" ff="monospace">
                {acme.last_error}
              </Text>
            </Alert>
          )}
          <SimpleGrid cols={{ base: 1, md: 2 }} spacing="xs">
            <Row label="Directory">
              <Code>{acme.directory}</Code>
            </Row>
            <Row label="Serial">
              <Code>{acme.serial || '—'}</Code>
            </Row>
            <Row label="Last attempt">{acme.last_attempt ? timeAgo(acme.last_attempt) : 'none since start'}</Row>
            <Row label="Last success">{acme.last_success ? timeAgo(acme.last_success) : 'none since start'}</Row>
          </SimpleGrid>
        </Card>
      )}

      <Card mb="sm">
        <Group justify="space-between" mb="xs">
          <Title order={5}>Connections</Title>
          <Text size="xs" c="dimmed">
            {conns.data ? `${conns.data.connections.length} of ${conns.data.total}, busiest first` : ''}
          </Text>
        </Group>
        <Table.ScrollContainer minWidth={760}>
          <Table data-testid="connections" verticalSpacing={4}>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Name</Table.Th>
                <Table.Th>Account</Table.Th>
                <Table.Th>Address</Table.Th>
                <Table.Th>Client</Table.Th>
                <Table.Th ta="right">Msgs in / out</Table.Th>
                <Table.Th ta="right">Pending</Table.Th>
                <Table.Th>RTT</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(conns.data?.connections ?? []).map((c) => (
                <Table.Tr key={c.cid}>
                  <Table.Td>
                    <Text size="sm" ff="monospace">
                      {c.name || `cid ${c.cid}`}
                    </Text>
                  </Table.Td>
                  <Table.Td>
                    <Badge variant="outline" color="gray" size="sm">
                      {c.account || '—'}
                    </Badge>
                  </Table.Td>
                  <Table.Td>
                    <Text size="sm" ff="monospace">
                      {c.ip}:{c.port}
                    </Text>
                  </Table.Td>
                  <Table.Td>
                    <Text size="xs" c="dimmed">
                      {c.lang} {c.version} · {c.kind}
                    </Text>
                  </Table.Td>
                  <Table.Td ta="right">
                    <Text size="sm" ff="monospace">
                      {formatCompact(c.in_msgs)} / {formatCompact(c.out_msgs)}
                    </Text>
                  </Table.Td>
                  <Table.Td ta="right">
                    <Text size="sm" ff="monospace" c={c.pending_bytes > 0 ? 'warn' : undefined}>
                      {formatBytes(c.pending_bytes)}
                    </Text>
                  </Table.Td>
                  <Table.Td>
                    <Text size="xs" ff="monospace">
                      {formatGoDuration(c.rtt)}
                    </Text>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      </Card>

      <Card>
        <Group gap={6} mb="xs">
          <IconCertificate size={16} />
          <Title order={5}>Certificates</Title>
        </Group>
        <Table.ScrollContainer minWidth={760}>
          <Table data-testid="certificates" verticalSpacing={6}>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Certificate</Table.Th>
                <Table.Th>Names</Table.Th>
                <Table.Th>Issuer</Table.Th>
                <Table.Th>Expires</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(certs.data?.certificates ?? []).map((c) => {
                const b = expiryBadge(c)
                return (
                  <Table.Tr key={c.name}>
                    <Table.Td>
                      <Text size="sm" fw={500}>
                        {c.name}
                      </Text>
                      <Text size="xs" c="dimmed">
                        {c.purpose}
                      </Text>
                    </Table.Td>
                    <Table.Td>
                      <Text size="sm" ff="monospace">
                        {c.dns_names.length ? c.dns_names.join(', ') : c.subject || '—'}
                      </Text>
                    </Table.Td>
                    <Table.Td>
                      <Text size="sm">{c.issuer || '—'}</Text>
                    </Table.Td>
                    <Table.Td>
                      <Group gap={6} wrap="nowrap">
                        <Badge variant="light" color={b.color}>
                          {b.label}
                        </Badge>
                        {c.not_after && (
                          <Tooltip label={`Serial ${c.serial}`}>
                            <Text size="xs" c="dimmed" ff="monospace">
                              {formatTime(c.not_after)}
                            </Text>
                          </Tooltip>
                        )}
                      </Group>
                      {c.error && (
                        <Text size="xs" c="danger">
                          {c.error}
                        </Text>
                      )}
                    </Table.Td>
                  </Table.Tr>
                )
              })}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      </Card>
    </>
  )
}
