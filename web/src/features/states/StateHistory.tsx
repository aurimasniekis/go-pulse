import { Alert, Anchor, Badge, Button, Group, SimpleGrid, Stack, Text, Timeline, Tooltip } from '@mantine/core'
import { IconHistory, IconShieldX } from '@tabler/icons-react'
import { Link } from '@tanstack/react-router'
import { useState } from 'react'
import { useStateHistory } from '@/api/queries'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { RangePicker } from '@/components/RangePicker'
import { formatTime, timeAgo } from '@/lib/format'
import { presetRange, rangeError, type TimeRange } from '@/lib/range'
import { causeText, historyTone } from '@/lib/stateActions'
import { valueText } from '@/lib/states'

/** The timeline of a state's past values, read from its change events in EVENTS (newest first, paged). */
export function StateHistory({ id, changeEvents }: { id: string; changeEvents: boolean }) {
  const [range, setRange] = useState<TimeRange>(() => presetRange('24h'))
  const invalid = rangeError(range)
  const hist = useStateHistory(id, range, !invalid)
  const entries = hist.data?.pages.flatMap((p) => p.entries) ?? []
  const partial = hist.data?.pages.at(-1)?.partial ?? false
  return (
    <Stack gap="sm" data-testid="state-history">
      {!changeEvents && (
        <Alert color="info" variant="light" title="Change events are off" data-testid="state-history-off">
          This state does not store its changes in EVENTS, so there is no new history to show. Turn on change events in the definition to record
          them; changes stored before they were turned off still appear below.
        </Alert>
      )}
      <SimpleGrid cols={3} spacing="xs">
        <RangePicker value={range} onChange={setRange} />
      </SimpleGrid>
      <ErrorAlert error={hist.error} />
      {hist.data && entries.length === 0 && (
        <EmptyState
          icon={IconHistory}
          title={changeEvents ? 'No changes in this range' : 'No stored changes'}
          description={changeEvents ? 'Pick a longer range, or wait for the state to change.' : undefined}
          data-testid="state-history-empty"
        />
      )}
      {entries.length > 0 && (
        <Timeline bulletSize={14} lineWidth={2} active={entries.length - 1} color="gray">
          {entries.map((e) => (
            <Timeline.Item
              key={e.seq}
              color={historyTone(e)}
              bullet={!e.verified ? <IconShieldX size={10} /> : undefined}
              title={
                <Group gap={6} wrap="nowrap">
                  <Text size="sm" ff="monospace" c={e.active ? undefined : 'dimmed'} data-testid="history-value">
                    {e.active ? valueText(e.value, 80) : `cleared · ${valueText(e.value, 60)}`}
                  </Text>
                  {!e.verified && (
                    <Tooltip label="pulsed's signature did not verify: do not rely on this entry">
                      <Badge size="xs" color="danger" variant="light">
                        unverified
                      </Badge>
                    </Tooltip>
                  )}
                </Group>
              }
              data-testid="history-entry"
            >
              <Text size="xs" c="dimmed">
                {formatTime(e.time)} ({timeAgo(e.time)}) · {causeText(e.cause)} · revision {e.revision}
                {e.source_seq ? (
                  <>
                    {' · '}
                    <Anchor
                      size="xs"
                      renderRoot={(props) => <Link to="/explorer" search={{ start_seq: e.source_seq, dir: 'forward', limit: 1 }} {...props} />}
                    >
                      source #{e.source_seq}
                    </Anchor>
                  </>
                ) : null}
              </Text>
            </Timeline.Item>
          ))}
        </Timeline>
      )}
      {(hist.hasNextPage || partial) && (
        <Group justify="center">
          <Button variant="default" size="xs" loading={hist.isFetchingNextPage} onClick={() => void hist.fetchNextPage()} data-testid="history-more">
            {partial ? 'Keep scanning' : 'Load older'}
          </Button>
        </Group>
      )}
      <Text size="xs" c="dimmed">
        Read from the state's change events. They are combined to at most one per second, so short-lived values can be missing.
      </Text>
    </Stack>
  )
}
