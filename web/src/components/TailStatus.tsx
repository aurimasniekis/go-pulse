import { Badge, Group, Progress, Text, Tooltip } from '@mantine/core'
import { formatNumber } from '@/lib/format'
import { statusColor } from '@/lib/status'
import type { TailStatus } from '@/lib/useTail'

const labels: Record<TailStatus, string> = { idle: 'stopped', connecting: 'connecting', live: 'live', reconnecting: 'reconnecting', error: 'failed' }
const hints: Record<TailStatus, string> = {
  idle: 'Not connected. Start tails new events; Fill the gap also replays what arrived since the last event shown.',
  connecting: 'Opening the connection…',
  live: 'Connected: new events appear as they are stored.',
  reconnecting: 'The connection dropped. The browser reconnects by itself and resumes after the last event it received.',
  error: 'The connection failed and will not retry. Start again, or Fill the gap to replay what was missed.',
}

/** The connection state of the tail as a status chip (the word is what a test and a screen reader read). */
export function ConnectionChip({ status }: { status: TailStatus }) {
  return (
    <Tooltip label={hints[status]} multiline w={260} withArrow>
      <Badge color={statusColor(status === 'idle' ? 'idle' : status === 'reconnecting' ? 'connecting' : status)} variant="dot" data-testid="tail-status" data-state={status}>
        {labels[status]}
      </Badge>
    </Tooltip>
  )
}

/**
 * The sampling meter: events received in the last second against the per-session limit, and how many were sampled out
 * since the tail started. Over the limit the server drops the excess (it is stored; the Explorer has it).
 */
export function SamplingMeter({ rate, limit, dropped }: { rate: number; limit: number; dropped: number }) {
  const percent = Math.min(100, Math.round((rate / Math.max(1, limit)) * 100))
  const tone = dropped > 0 ? 'warn' : percent >= 90 ? 'warn' : 'info'
  return (
    <Group gap={8} wrap="nowrap" data-testid="tail-meter" aria-label="Sampling">
      <Progress value={percent} color={tone} w={90} size="sm" aria-label="Events per second against the limit" />
      <Text size="xs" c="dimmed" className="pulse-nowrap">
        {formatNumber(rate)}/s of {formatNumber(limit)}/s
      </Text>
      {dropped > 0 && (
        <Badge color="warn" variant="light" data-testid="tail-sampled">
          {formatNumber(dropped)} sampled out
        </Badge>
      )}
    </Group>
  )
}
