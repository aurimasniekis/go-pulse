import { Alert, Anchor, Badge, Button, Group, Stack, Text } from '@mantine/core'
import { IconAlertTriangle } from '@tabler/icons-react'
import { useState } from 'react'
import type { Grant } from '@/api/client'
import { GrantsEditor } from '@/components/GrantsEditor'
import { KeyValueList } from '@/components/KeyValueList'
import { formatTime } from '@/lib/format'
import { allowedActions, consentProblem, grantsToApprove, initialGrants, type MCPRequest } from '@/lib/mcp'

/**
 * The operator's decision on an app's request to connect (ADR-0049). Nothing is pre-granted: the operator types the
 * subjects and state names the app may read, within the scopes it asked for (reading, and publishing when it asks to).
 */
export function ConsentView({
  request,
  busy,
  onApprove,
  onDeny,
}: {
  request: MCPRequest
  busy?: 'approve' | 'deny' | null
  onApprove: (grants: Grant[]) => void
  onDeny: () => void
}) {
  const [grants, setGrants] = useState<Grant[]>(() => initialGrants(request.scopes))
  const problem = consentProblem(grants, request.scopes)
  const local = request.redirect_host.startsWith('this computer')
  return (
    <Stack gap="md" data-testid="consent">
      <Alert color="warn" variant="light" icon={<IconAlertTriangle size={16} />} title="Unverified app">
        Anyone can register an app under any name. Approve only if you started this connection from the app yourself.
      </Alert>
      <KeyValueList
        testId="consent-app"
        rows={[
          {
            label: 'App',
            value: (
              <Group gap={6} wrap="nowrap">
                <Text size="sm" fw={500} span>
                  {request.client_name}
                </Text>
                {request.client_uri && (
                  <Anchor size="xs" href={request.client_uri} target="_blank" rel="noopener noreferrer">
                    {new URL(request.client_uri).host}
                  </Anchor>
                )}
              </Group>
            ),
          },
          { label: 'Returns to', value: request.redirect_host, mono: !local },
          {
            label: 'Asks for',
            value: (
              <Group gap={4}>
                {request.scopes.map((s) => (
                  <Badge key={s.scope} variant="light" color="gray" className="mono" tt="none">
                    {s.scope}
                  </Badge>
                ))}
              </Group>
            ),
          },
          { label: 'Request expires', value: formatTime(request.expires_at) },
        ]}
      />
      <div>
        <Text size="sm" fw={500}>
          What it may access
        </Text>
        <Text size="xs" c="dimmed" mb={6}>
          {request.scopes.map((s) => s.description).join('. ')}. The app gets exactly these grants; you can disconnect it at any time under MCP.
        </Text>
        <GrantsEditor value={grants} onChange={setGrants} actions={allowedActions(request.scopes)} />
      </div>
      {!request.can_approve && (
        <Alert color="info" variant="light" data-testid="consent-no-permission">
          Your role cannot approve apps: approving needs the clients.write permission. You can deny the request, or ask an operator.
        </Alert>
      )}
      {problem && request.can_approve && (
        <Text size="xs" c="dimmed" data-testid="consent-problem">
          {problem}
        </Text>
      )}
      <Group justify="flex-end" gap="xs">
        <Button variant="default" onClick={onDeny} loading={busy === 'deny'} disabled={busy === 'approve'}>
          Deny
        </Button>
        <Button onClick={() => onApprove(grantsToApprove(grants))} loading={busy === 'approve'} disabled={!request.can_approve || problem !== null || busy === 'deny'}>
          Approve
        </Button>
      </Group>
    </Stack>
  )
}
