import { Alert, Center, Loader, Stack, Text } from '@mantine/core'
import { useMutation, useQuery } from '@tanstack/react-query'
import { createFileRoute } from '@tanstack/react-router'
import { useState } from 'react'
import { admin, unwrap, type Grant } from '@/api/client'
import { errorMessage } from '@/features/auth/errors'
import { AuthLayout } from '@/features/auth/AuthLayout'
import { ConsentView } from '@/features/mcp/ConsentView'
import type { ToolAccess } from '@/lib/mcp'

interface ConnectSearch {
  req?: string
}

export const Route = createFileRoute('/connect')({
  validateSearch: (s: Record<string, unknown>): ConnectSearch => ({ req: typeof s.req === 'string' ? s.req : undefined }),
  component: Connect,
})

/** The consent page an MCP app sends the operator to (OAuth authorization). It needs a signed-in session. */
function Connect() {
  const { req } = Route.useSearch()
  const [busy, setBusy] = useState<'approve' | 'deny' | null>(null)
  const request = useQuery({
    queryKey: ['mcp-request', req],
    enabled: !!req,
    retry: false,
    queryFn: async () => unwrap(await admin.GET('/mcp/requests', { params: { query: { req: req ?? '' } } })),
  })
  const decide = useMutation({
    mutationFn: async (d: { approve: true; grants: Grant[]; tools?: ToolAccess } | { approve: false }) =>
      d.approve
        ? unwrap(await admin.POST('/mcp/requests/approve', { body: { req: req ?? '', grants: d.grants, tools: d.tools } }))
        : unwrap(await admin.POST('/mcp/requests/deny', { body: { req: req ?? '' } })),
    onMutate: (d) => setBusy(d.approve ? 'approve' : 'deny'),
    onSuccess: (r) => window.location.assign(r.redirect_to),
    onError: () => setBusy(null),
  })
  const name = request.data?.client_name
  return (
    <AuthLayout title="Connect an app" subtitle={name ? `${name} wants to connect to Pulse over MCP.` : 'An app wants to connect to Pulse over MCP.'}>
      {!req || request.isError ? (
        <Alert color="danger" variant="light" title="This request cannot be used" data-testid="consent-gone">
          <Stack gap={4}>
            <Text size="sm">{req ? errorMessage(request.error) : 'The link is incomplete.'}</Text>
            <Text size="sm">{req ? 'Nothing was shared.' : 'Nothing was shared. Start again from the app.'}</Text>
          </Stack>
        </Alert>
      ) : request.isPending ? (
        <Center py="lg">
          <Loader size="sm" />
        </Center>
      ) : (
        <Stack gap="sm">
          {decide.isError && (
            <Alert color="danger" variant="light">
              {errorMessage(decide.error)}
            </Alert>
          )}
          <ConsentView
            request={request.data}
            busy={busy}
            onApprove={(grants, tools) => decide.mutate({ approve: true, grants, tools })}
            onDeny={() => decide.mutate({ approve: false })}
          />
        </Stack>
      )}
    </AuthLayout>
  )
}
