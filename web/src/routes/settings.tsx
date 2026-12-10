import { Badge, Card, Code, Group, SegmentedControl, SimpleGrid, Stack, Table, Tabs, Text, useMantineColorScheme } from '@mantine/core'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useCan } from '@/api/auth'
import { SSOSettings } from '@/features/sso/SSOSettings'
import { useState } from 'react'
import { useConfig } from '@/api/queries'
import { CardHeader } from '@/components/CardHeader'
import { ErrorAlert } from '@/components/ErrorAlert'
import { PageHeader } from '@/components/PageHeader'
import { formatTime, getTimeZone, setTimeZone, type TimeZonePref } from '@/lib/format'

interface SettingsSearch {
  tab?: 'server' | 'sso'
  test_login?: string
}

export const Route = createFileRoute('/settings')({
  validateSearch: (s: Record<string, unknown>): SettingsSearch => ({
    tab: s.tab === 'sso' || s.tab === 'server' ? s.tab : undefined,
    test_login: typeof s.test_login === 'string' ? s.test_login : undefined,
  }),
  component: Settings,
})

function Settings() {
  const { tab, test_login } = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const canSSO = useCan('auth.settings')
  const active = tab === 'sso' && canSSO ? 'sso' : tab === 'server' ? 'server' : 'preferences'
  const cfg = useConfig()
  const { colorScheme, setColorScheme } = useMantineColorScheme()
  const [tz, setTz] = useState<TimeZonePref>(getTimeZone())
  return (
    <>
      <PageHeader
        title="Settings"
        description="Preferences are stored in this browser only. Server configuration and single sign-on apply to everyone and are managed on the server."
      />
      <Tabs value={active} onChange={(v) => void navigate({ search: v === 'sso' || v === 'server' ? { tab: v } : {} })} keepMounted={false}>
        <Tabs.List mb="sm">
          <Tabs.Tab value="preferences">Preferences</Tabs.Tab>
          <Tabs.Tab value="server">Server configuration</Tabs.Tab>
          {canSSO && <Tabs.Tab value="sso">Single sign-on</Tabs.Tab>}
        </Tabs.List>
        <Tabs.Panel value="preferences">
      <Card mb="sm">
        <CardHeader title="Display" description="Saved in this browser only; other browsers and users are not affected." />
        <SimpleGrid cols={{ base: 1, md: 2 }}>
          <Stack gap={4}>
            <Text size="sm" fw={500}>
              Time zone
            </Text>
            <SegmentedControl
              data-testid="tz"
              value={tz}
              onChange={(v) => {
                setTimeZone(v as TimeZonePref)
                setTz(v as TimeZonePref)
              }}
              data={[
                { value: 'local', label: 'Local' },
                { value: 'utc', label: 'UTC' },
              ]}
            />
            <Text size="xs" c="dimmed" data-testid="tz-example">
              Now: {formatTime(new Date().toISOString())}. Pages opened after the change use it.
            </Text>
          </Stack>
          <Stack gap={4}>
            <Text size="sm" fw={500}>
              Color scheme
            </Text>
            <SegmentedControl
              value={colorScheme}
              onChange={(v) => setColorScheme(v as 'light' | 'dark' | 'auto')}
              data={[
                { value: 'auto', label: 'System' },
                { value: 'light', label: 'Light' },
                { value: 'dark', label: 'Dark' },
              ]}
            />
          </Stack>
        </SimpleGrid>
      </Card>
        </Tabs.Panel>
        <Tabs.Panel value="server">
      <Text size="sm" c="dimmed" mb="sm">
        The effective configuration of the running pulsed. It is set with PULSE_* environment variables (docs/operator/configuration.md) and read-only here; restart pulsed to change it.
      </Text>
      <ErrorAlert error={cfg.error} />
      <SimpleGrid cols={{ base: 1, lg: 2 }} data-testid="config">
        {(cfg.data ?? []).map((s) => (
          <Card key={s.title}>
            <CardHeader title={s.title} />
            <Table verticalSpacing={3}>
              <Table.Tbody>
                {s.items.map((i) => (
                  <Table.Tr key={i.env}>
                    <Table.Td>
                      <Code>{i.env}</Code>
                    </Table.Td>
                    <Table.Td ta="right">
                      {i.secret ? (
                        <Badge size="sm" variant="light" color={i.value === 'set' ? 'ok' : 'gray'}>
                          {i.value}
                        </Badge>
                      ) : (
                        <Group justify="flex-end">
                          <Text size="sm" ff="monospace" style={{ wordBreak: 'break-all' }}>
                            {i.value}
                          </Text>
                        </Group>
                      )}
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </Card>
        ))}
      </SimpleGrid>
        </Tabs.Panel>
        {canSSO && (
          <Tabs.Panel value="sso">
            <SSOSettings testLogin={test_login} />
          </Tabs.Panel>
        )}
      </Tabs>
    </>
  )
}
