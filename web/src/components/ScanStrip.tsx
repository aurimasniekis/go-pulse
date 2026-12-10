import { Badge, Button, Group, Paper, Progress, Text } from '@mantine/core'
import { IconPlayerPlay, IconPlayerStop, IconPlayerTrackNext } from '@tabler/icons-react'
import type { ScanProgress } from '@/lib/explorer'
import { formatNumber } from '@/lib/format'

export type StripState = 'scanning' | 'partial' | 'more' | 'end'

const reasonText: Record<string, string> = { msgs: 'message', bytes: 'byte', time: 'time' }

/** The budget that ran out, as a word: "message", "byte" or "time". */
export const reasonLabel = (reason?: string) => reasonText[reason ?? ''] ?? 'scan'

/** What the strip says: scanning, the budget ran out (partial), more pages exist, or the end was reached. */
export function stripState({ fetching, partial, hasNext }: { fetching: boolean; partial: boolean; hasNext: boolean }): StripState {
  if (fetching) return 'scanning'
  if (partial) return 'partial'
  return hasNext ? 'more' : 'end'
}

/**
 * The Explorer's scan status: pulsed scans a budgeted page at a time, so a short or empty page may only mean the scan
 * stopped early. Shows the last scanned sequence, how far along the stream that is, the matches and the browser-timed
 * seconds, and offers Continue scan and Scan to end.
 */
export function ScanStrip({
  state,
  matches,
  scanned,
  progress,
  reason,
  seconds,
  scanningAll,
  onContinue,
  onScanAll,
  onStop,
}: {
  state: StripState
  matches: number
  scanned: number
  progress?: ScanProgress
  reason?: string
  seconds: number
  scanningAll: boolean
  onContinue: () => void
  onScanAll: () => void
  onStop: () => void
}) {
  const tone = state === 'partial' ? 'warn' : state === 'scanning' ? 'info' : state === 'end' ? 'ok' : 'gray'
  // A finished scan is 100 %, whatever the last scanned sequence says (the far end may hold no event); and the strip
  // never says "Reached the end" beside a lower share.
  const percent = progress?.percent === undefined ? undefined : state === 'end' ? 100 : Math.min(progress.percent, 99)
  const headline =
    state === 'scanning'
      ? 'Scanning…'
      : state === 'partial'
        ? `Paused at the ${reasonLabel(reason)} budget`
        : state === 'more'
          ? 'More to scan'
          : 'Reached the end'
  return (
    <Paper withBorder p="xs" mb="sm" className="pulse-scan" data-state={state} data-testid="scan-strip" role="status" aria-live="polite">
      <Group justify="space-between" gap="sm" wrap="wrap">
        <Group gap="sm" wrap="wrap">
          <Badge color={tone} variant="light">
            {headline}
          </Badge>
          <Text size="xs" c="dimmed" data-testid="events-summary">
            {formatNumber(matches)} {matches === 1 ? 'event' : 'events'} loaded · scanned {formatNumber(scanned)} messages
            {progress ? ` · last scanned seq ${formatNumber(progress.scannedSeq)}` : ''} · {seconds.toFixed(1)} s
          </Text>
          {percent !== undefined && (
            <Group gap={6} wrap="nowrap">
              <Progress value={percent} w={120} size="sm" color={tone} aria-label="Share of the stream scanned" />
              <Text size="xs" c="dimmed">
                {percent}% of the stream
              </Text>
            </Group>
          )}
        </Group>
        <Group gap="xs">
          {scanningAll ? (
            <Button size="xs" variant="default" leftSection={<IconPlayerStop size={14} />} onClick={onStop}>
              Stop
            </Button>
          ) : (
            state !== 'end' && (
              <>
                <Button size="xs" variant="default" leftSection={<IconPlayerPlay size={14} />} loading={state === 'scanning'} onClick={onContinue}>
                  {state === 'partial' ? 'Continue scan' : 'Load more'}
                </Button>
                <Button size="xs" variant="subtle" color="gray" leftSection={<IconPlayerTrackNext size={14} />} disabled={state === 'scanning'} onClick={onScanAll}>
                  Scan to end
                </Button>
              </>
            )
          )}
        </Group>
      </Group>
    </Paper>
  )
}
