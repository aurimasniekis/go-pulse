import { Alert, Badge, Button, Code, Group, Modal, NumberInput, SegmentedControl, Stack, Table, Text, TextInput } from '@mantine/core'
import { IconAlertTriangle, IconCircleCheck, IconTrash } from '@tabler/icons-react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'
import { admin, ApiError, unwrap, type Schemas } from '@/api/client'
import { formatNumber } from '@/lib/format'
import { notifyErr } from '@/lib/notify'

type Preview = Schemas['PurgePreview']
type Result = Schemas['PurgeResult']
type Mode = 'all' | 'before' | 'keep'

/** True for a filter with only wildcards after "evt" (evt.>, evt.*.>): it matches every event and needs all_events. */
export function matchesEverything(filter: string): boolean {
  const tokens = filter.split('.')
  return tokens[0] === 'evt' && tokens.length > 1 && tokens.slice(1).every((t) => t === '*' || t === '>')
}

interface Props {
  opened: boolean
  onClose: () => void
  /** The subject filter to start from (the Subjects page and the Explorer pass the one the user is looking at). */
  filter?: string
  /** Set when the filter is "path.>" for a subject that also has events of its own: those are not matched. */
  selfPath?: string
}

/**
 * Deletes events of EVENTS by subject filter (ADR-0056): dry-run preview, typed confirmation of the filter, then the
 * result. The deletion needs a recent sign-in with a second factor; the session layer prompts for it and retries.
 */
export function DeleteEventsModal({ opened, onClose, filter: initial = '', selfPath }: Props) {
  const qc = useQueryClient()
  const [filter, setFilter] = useState(initial)
  const [mode, setMode] = useState<Mode>('all')
  const [before, setBefore] = useState('')
  const [keep, setKeep] = useState<number | string>(1)
  const [preview, setPreview] = useState<Preview | null>(null)
  const [typed, setTyped] = useState('')
  const [result, setResult] = useState<Result | null>(null)
  const [failure, setFailure] = useState<ApiError | null>(null)

  useEffect(() => {
    if (opened) {
      setFilter(initial)
      setMode('all')
      setBefore('')
      setKeep(1)
      setPreview(null)
      setTyped('')
      setResult(null)
      setFailure(null)
    }
  }, [opened, initial])

  const f = filter.trim()
  const cutoff = mode === 'before' && before ? new Date(before) : null
  const keepN = typeof keep === 'number' ? keep : Number(keep)
  const optionsValid = mode === 'all' || (mode === 'before' ? cutoff !== null && !Number.isNaN(cutoff.getTime()) : Number.isInteger(keepN) && keepN >= 1)
  const body = (): Schemas['DeleteEventsInput'] => ({
    filter: f,
    ...(mode === 'before' && cutoff ? { before: cutoff.toISOString() } : {}),
    ...(mode === 'keep' ? { keep: keepN } : {}),
    ...(matchesEverything(f) ? { all_events: true } : {}),
  })
  const everything = matchesEverything(f)
  // The request body as of the latest render: a preview answer is kept only if it was asked for this one.
  const currentKey = useRef('')
  currentKey.current = JSON.stringify([mode, body()])
  const stale = () => {
    setPreview(null)
    setTyped('')
    setFailure(null)
  }

  const doPreview = useMutation({
    mutationFn: async ({ b, requestMode }: { b: Schemas['DeleteEventsInput']; requestMode: Mode }) => {
      const p = unwrap(await admin.POST('/events/delete/preview', { body: b }))
      // An answer for a filter or option the user has since changed is dropped.
      return JSON.stringify([requestMode, b]) === currentKey.current ? p : null
    },
    onSuccess: (p) => {
      if (!p) return
      setPreview(p)
      setTyped('')
      setFailure(null)
    },
    onError: (e) => {
      setPreview(null)
      notifyErr(e)
    },
  })
  const doDelete = useMutation({
    mutationFn: async () => unwrap(await admin.POST('/events/delete', { params: { query: { confirm: f } }, body: body() })),
    onSuccess: (r) => setResult(r),
    onError: (e) => {
      // 409 (another deletion, a backup or a restore) and 504 (stopped early) are results to read, not toasts.
      if (e instanceof ApiError && (e.status === 409 || e.status === 504)) {
        setFailure(e)
        // A fresh preview is needed after a partial or refused deletion.
        if (e.status === 504) {
          setPreview(null)
          setTyped('')
        }
      }
      else notifyErr(e)
    },
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['subjects'] })
      void qc.invalidateQueries({ queryKey: ['subject'] })
      void qc.invalidateQueries({ queryKey: ['events'] })
      void qc.invalidateQueries({ queryKey: ['streams'] })
      void qc.invalidateQueries({ queryKey: ['overview'] })
      void qc.invalidateQueries({ queryKey: ['throughput'] })
    },
  })

  const empty = preview !== null && preview.events === 0
  const canDelete = preview !== null && !empty && typed === f && f !== '' && optionsValid

  return (
    <Modal opened={opened} onClose={onClose} title="Delete events" size="lg">
      {result ? (
        <Stack gap="sm" data-testid="delete-result">
          <Alert color="ok" icon={<IconCircleCheck size={16} />} title="Events deleted">
            {formatNumber(result.deleted)} event{result.deleted === 1 ? '' : 's'} deleted from <Code>{f}</Code>;{' '}
            {formatNumber(result.subjects_removed)} subject{result.subjects_removed === 1 ? '' : 's'} left the subject tree. The counts on the charts are corrected.
          </Alert>
          <Text size="xs" c="dimmed">
            Backups, States, webhook deliveries already made and consumers that have read the events are not changed.
          </Text>
          <Group justify="flex-end">
            <Button onClick={onClose}>Close</Button>
          </Group>
        </Stack>
      ) : (
        <Stack gap="sm">
          <TextInput
            label="Subject filter"
            description="Within evt.>, with NATS wildcards: * for one token, > for the rest."
            placeholder="evt.home.door.>"
            className="mono"
            value={filter}
            onChange={(e) => {
              setFilter(e.currentTarget.value)
              stale()
            }}
            data-autofocus
            data-testid="delete-filter"
          />
          {selfPath && f === `${selfPath}.>` && (
            <Text size="xs" c="dimmed" data-testid="delete-self-note">
              Events of <Code>{selfPath}</Code> itself are not included; delete them from its panel.
            </Text>
          )}
          <div>
            <Text size="sm" fw={500} mb={4}>
              Which events
            </Text>
            <SegmentedControl
              fullWidth
              value={mode}
              onChange={(v) => {
                setMode(v as Mode)
                stale()
              }}
              data={[
                { value: 'all', label: 'All matching' },
                { value: 'before', label: 'Older than' },
                { value: 'keep', label: 'Keep newest N per subject' },
              ]}
            />
          </div>
          {mode === 'before' && (
            <TextInput
              type="datetime-local"
              label="Delete events stored before"
              description="Your local time."
              value={before}
              onChange={(e) => {
                setBefore(e.currentTarget.value)
                stale()
              }}
            />
          )}
          {mode === 'keep' && (
            <NumberInput
              label="Keep the newest N events of each subject"
              min={1}
              allowDecimal={false}
              value={keep}
              onChange={(v) => {
                setKeep(v)
                stale()
              }}
            />
          )}
          <Group justify="flex-end">
            <Button variant="default" onClick={() => doPreview.mutate({ b: body(), requestMode: mode })} loading={doPreview.isPending} disabled={!f || !optionsValid}>
              Preview
            </Button>
          </Group>

          {preview && (
            <Stack gap="xs" data-testid="delete-preview">
              <Alert color={empty ? 'gray' : 'warn'} icon={<IconAlertTriangle size={16} />} title={empty ? 'Nothing matches' : `${formatNumber(preview.events)} event${preview.events === 1 ? '' : 's'} would be deleted`}>
                {empty
                  ? 'No stored event matches this filter and option.'
                  : `From ${formatNumber(preview.subjects_total)} subject${preview.subjects_total === 1 ? '' : 's'}${mode === 'before' ? ', stored before the cutoff' : mode === 'keep' ? `, keeping the newest ${keepN} of each` : ''}. This cannot be undone.`}
              </Alert>
              {!empty && (
                <>
                  <Table verticalSpacing={2} data-testid="delete-subjects">
                    <Table.Thead>
                      <Table.Tr>
                        <Table.Th>Subject</Table.Th>
                        <Table.Th ta="right">Stored</Table.Th>
                        <Table.Th ta="right">{mode === 'before' ? '' : 'Deleted'}</Table.Th>
                      </Table.Tr>
                    </Table.Thead>
                    <Table.Tbody>
                      {preview.subjects.slice(0, 10).map((s) => (
                        <Table.Tr key={s.subject}>
                          <Table.Td>
                            <Text size="sm" ff="monospace">
                              {s.subject}
                            </Text>
                          </Table.Td>
                          <Table.Td ta="right">{formatNumber(s.stored)}</Table.Td>
                          <Table.Td ta="right">{s.deleted === undefined ? '' : formatNumber(s.deleted)}</Table.Td>
                        </Table.Tr>
                      ))}
                    </Table.Tbody>
                  </Table>
                  {(preview.subjects.length > 10 || preview.truncated) && (
                    <Text size="xs" c="dimmed">
                      Showing {Math.min(10, preview.subjects.length)} of {formatNumber(preview.subjects_total)} subjects, the ones with the most events first.
                    </Text>
                  )}
                  {mode === 'before' && (
                    <Text size="xs" c="dimmed">
                      With a cutoff only the total is exact; the table lists each subject's stored events.
                    </Text>
                  )}
                  {everything && (
                    <Badge color="danger" variant="light" size="lg" tt="none">
                      This filter matches every event in EVENTS
                    </Badge>
                  )}
                  <Text size="xs" c="dimmed">
                    Backups already taken, States, webhook deliveries already made and consumers that have read the events are not changed. Deleting needs a recent sign-in with a second factor.
                  </Text>
                  <TextInput
                    label={
                      <Text size="xs" span>
                        Type <b>{f}</b> to confirm
                      </Text>
                    }
                    value={typed}
                    onChange={(e) => setTyped(e.currentTarget.value)}
                    aria-label="confirmation"
                    className="mono"
                  />
                </>
              )}
            </Stack>
          )}

          {failure && failure.status === 504 && (
            <Alert color="warn" icon={<IconAlertTriangle size={16} />} title="Stopped before the end" data-testid="delete-partial">
              {failure.message}. The events deleted so far are already corrected in the counts. Preview again, then repeat the deletion to finish.
            </Alert>
          )}
          {failure && failure.status === 409 && (
            <Alert color="warn" icon={<IconAlertTriangle size={16} />} title="Busy" data-testid="delete-busy">
              {failure.message}. Nothing was deleted by this request.
            </Alert>
          )}

          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button color="danger" leftSection={<IconTrash size={14} />} disabled={!canDelete} loading={doDelete.isPending} onClick={() => doDelete.mutate()}>
              Delete {preview && !empty ? formatNumber(preview.events) : ''} events
            </Button>
          </Group>
        </Stack>
      )}
    </Modal>
  )
}
