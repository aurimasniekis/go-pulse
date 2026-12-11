import { ActionIcon, Alert, Badge, Button, Group, Modal, NumberInput, SegmentedControl, Select, Stack, Switch, Table, Text, Textarea, TextInput, Tooltip } from '@mantine/core'
import { useForm } from '@mantine/form'
import { IconBolt, IconEdit, IconPlus, IconTrash } from '@tabler/icons-react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { useCan } from '@/api/auth'
import { admin, check, unwrap } from '@/api/client'
import { useOutboundHooks, useStateActions } from '@/api/queries'
import { ConfirmModal } from '@/components/ConfirmModal'
import { EmptyState } from '@/components/EmptyState'
import { ErrorAlert } from '@/components/ErrorAlert'
import { formatNumber, timeAgo } from '@/lib/format'
import { notifyErr, notifyOk } from '@/lib/notify'
import {
  actionBodyFromForm, emptyActionForm, formFromAction, targetText, triggers, triggerText, validateActionForm,
  type ActionFormValues, type StateAction,
} from '@/lib/stateActions'

const invalidate = (qc: ReturnType<typeof useQueryClient>, id: string) => qc.invalidateQueries({ queryKey: ['states', 'actions', id] })

function ActionForm({ stateId, action, opened, onClose }: { stateId: string; action: StateAction | null; opened: boolean; onClose: () => void }) {
  const qc = useQueryClient()
  const canHooks = useCan('webhooks.read')
  const hooks = useOutboundHooks(opened && canHooks)
  const form = useForm<ActionFormValues>({ initialValues: emptyActionForm(), validate: validateActionForm })
  useEffect(() => {
    if (!opened) return
    form.setValues(action ? formFromAction(action) : emptyActionForm())
    form.resetDirty()
    form.clearErrors()
  }, [opened, action]) // eslint-disable-line react-hooks/exhaustive-deps
  const save = useMutation({
    mutationFn: async (v: ActionFormValues) => {
      const body = actionBodyFromForm(v)
      return action
        ? unwrap(await admin.PUT('/states/{id}/actions/{action}', { params: { path: { id: stateId, action: action.id } }, body }))
        : unwrap(await admin.POST('/states/{id}/actions', { params: { path: { id: stateId } }, body }))
    },
    onSuccess: () => {
      void invalidate(qc, stateId)
      onClose()
      notifyOk('Action saved')
    },
    onError: notifyErr,
  })
  const v = form.values
  return (
    <Modal opened={opened} onClose={onClose} title={action ? `Edit action ${action.name}` : 'Add action'} size="lg">
      <form onSubmit={form.onSubmit((vals) => save.mutate(vals))}>
        <Stack gap="sm">
          <TextInput label="Name" placeholder="door-open-long" {...form.getInputProps('name')} />
          <Select
            label="When"
            data={triggers.map((t) => ({ value: t.value, label: t.label }))}
            allowDeselect={false}
            description={triggers.find((t) => t.value === v.trigger)?.help}
            {...form.getInputProps('trigger')}
          />
          {v.trigger === 'held' && (
            <NumberInput label="Held for (minutes)" min={0.17} max={10_080} step={1} decimalScale={2} {...form.getInputProps('held_minutes')} />
          )}
          <Textarea
            label="Only if (optional)"
            description="An expression over state, prev, trigger and cause, for example state.value == 'open'."
            autosize
            minRows={1}
            styles={{ input: { fontFamily: 'var(--mantine-font-family-monospace)' } }}
            {...form.getInputProps('condition')}
          />
          <div>
            <Text size="sm" fw={500} mb={4}>
              Then
            </Text>
            <SegmentedControl
              data={[
                { value: 'alert', label: 'Send an alert' },
                { value: 'webhook', label: 'Call a webhook' },
              ]}
              {...form.getInputProps('target')}
            />
          </div>
          {v.target === 'webhook' ? (
            <Select
              label="Outbound webhook"
              placeholder={hooks.data?.length === 0 ? 'Create an outbound webhook first' : 'Pick a webhook'}
              data={(hooks.data ?? []).map((h) => ({ value: h.id, label: `${h.name} · ${h.url}` }))}
              searchable
              {...form.getInputProps('hook_id')}
            />
          ) : (
            <Select label="Severity" data={['info', 'warning', 'critical']} allowDeselect={false} {...form.getInputProps('severity')} />
          )}
          <NumberInput
            label="Cooldown (seconds)"
            description="Firings within this long after the previous one are counted as suppressed and not sent."
            min={0}
            max={86_400}
            {...form.getInputProps('cooldown_seconds')}
          />
          <Switch
            label="Include the value"
            description="Off: the delivery and the alert text leave out the state's value (for protected states)."
            {...form.getInputProps('include_value', { type: 'checkbox' })}
          />
          <Switch label="Enabled" {...form.getInputProps('enabled', { type: 'checkbox' })} />
          <Text size="xs" c="dimmed">
            Actions fire for changes from now on. Backfills never fire them, and changes older than 5 minutes when processed (after downtime) are
            skipped. Deliveries are retried and may arrive more than once: use the event ID to drop duplicates.
          </Text>
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={save.isPending}>
              {action ? 'Save' : 'Add'}
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  )
}

/** A state's webhook and alert actions, with their counters, and the editor. */
export function StateActions({ stateId, stateName }: { stateId: string; stateName: string }) {
  const qc = useQueryClient()
  const actions = useStateActions(stateId)
  const canWrite = useCan('states.write')
  const canHooks = useCan('webhooks.read')
  const hooks = useOutboundHooks(canHooks)
  const [editing, setEditing] = useState<StateAction | null | 'new'>(null)
  const [deleting, setDeleting] = useState<StateAction | null>(null)
  const del = useMutation({
    mutationFn: async (a: StateAction) => check(await admin.DELETE('/states/{id}/actions/{action}', { params: { path: { id: stateId, action: a.id } } })),
    onSuccess: () => {
      setDeleting(null)
      void invalidate(qc, stateId)
      notifyOk('Action deleted')
    },
    onError: notifyErr,
  })
  const list = actions.data?.actions ?? []
  const hookName = (id: string) => hooks.data?.find((h) => h.id === id)?.name
  return (
    <Stack gap="sm" data-testid="state-actions">
      <Group justify="space-between">
        <Text size="sm" c="dimmed">
          Call a webhook or send an alert when {stateName} changes.
        </Text>
        {canWrite && (
          <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEditing('new')} disabled={list.length >= 16}>
            Add action
          </Button>
        )}
      </Group>
      <ErrorAlert error={actions.error} />
      {actions.data && list.length === 0 && (
        <EmptyState icon={IconBolt} title="No actions yet" description="For example: alert when the door has been open for 10 minutes." data-testid="state-actions-empty" />
      )}
      {list.length > 0 && (
        <Table fz="xs" data-testid="state-actions-table">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Action</Table.Th>
              <Table.Th>When</Table.Th>
              <Table.Th>Then</Table.Th>
              <Table.Th ta="right">Fired</Table.Th>
              <Table.Th>Last</Table.Th>
              <Table.Th />
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {list.map((a) => (
              <Table.Tr key={a.id}>
                <Table.Td>
                  <Group gap={4} wrap="nowrap">
                    <Text size="xs" ff="monospace" c={a.enabled ? undefined : 'dimmed'}>
                      {a.name}
                    </Text>
                    {!a.enabled && (
                      <Badge size="xs" color="gray" variant="light">
                        disabled
                      </Badge>
                    )}
                    {a.hook_missing && (
                      <Tooltip label="The outbound hook was deleted: deliveries are dropped. Edit the action to pick another hook.">
                        <Badge size="xs" color="danger" variant="light" data-testid="action-broken">
                          hook deleted
                        </Badge>
                      </Tooltip>
                    )}
                    {a.alert_firing && (
                      <Badge size="xs" color="danger" variant="light">
                        firing
                      </Badge>
                    )}
                  </Group>
                  {a.condition && (
                    <Text size="xs" c="dimmed" ff="monospace" lineClamp={1}>
                      if {a.condition}
                    </Text>
                  )}
                </Table.Td>
                <Table.Td>{triggerText(a)}</Table.Td>
                <Table.Td>{targetText(a, hookName(a.hook_id))}</Table.Td>
                <Table.Td ta="right">
                  <Tooltip
                    label={`${formatNumber(a.suppressed)} suppressed by the cooldown, ${formatNumber(a.skipped)} skipped (older than 5 minutes), ${formatNumber(a.dropped)} dropped (delivery queue full), ${formatNumber(a.errors)} condition errors, ${formatNumber(a.pending)} waiting for delivery`}
                  >
                    <span>
                      {formatNumber(a.fired)}
                      {(a.suppressed > 0 || a.skipped > 0) && <Text span c="dimmed"> (+{formatNumber(a.suppressed + a.skipped)})</Text>}
                      {a.dropped > 0 && (
                        <Badge size="xs" ml={4} color="warn" variant="light" data-testid="action-dropped">
                          {formatNumber(a.dropped)} dropped
                        </Badge>
                      )}
                      {a.pending > 0 && (
                        <Badge size="xs" ml={4} color="info" variant="light">
                          {a.pending} queued
                        </Badge>
                      )}
                    </span>
                  </Tooltip>
                </Table.Td>
                <Table.Td>{a.last_fired_at ? timeAgo(a.last_fired_at) : 'never'}</Table.Td>
                <Table.Td>
                  {canWrite && (
                    <Group gap={2} wrap="nowrap" justify="flex-end">
                      <ActionIcon variant="subtle" color="gray" aria-label={`Edit ${a.name}`} onClick={() => setEditing(a)}>
                        <IconEdit size={14} />
                      </ActionIcon>
                      <ActionIcon variant="subtle" color="danger" aria-label={`Delete ${a.name}`} onClick={() => setDeleting(a)}>
                        <IconTrash size={14} />
                      </ActionIcon>
                    </Group>
                  )}
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      )}
      {list.some((a) => a.errors > 0 && a.last_error) && (
        <Alert color="warn" variant="light" title="Condition errors">
          {list
            .filter((a) => a.last_error)
            .map((a) => (
              <Text key={a.id} size="xs" ff="monospace">
                {a.name}: {a.last_error}
              </Text>
            ))}
        </Alert>
      )}
      <ActionForm stateId={stateId} action={editing === 'new' ? null : editing} opened={editing !== null} onClose={() => setEditing(null)} />
      <ConfirmModal
        opened={deleting !== null}
        onClose={() => setDeleting(null)}
        title={`Delete action ${deleting?.name ?? ''}`}
        confirmText={deleting?.name ?? ''}
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting)}
      >
        <Text size="sm">Deliveries still queued for this action are dropped.</Text>
      </ConfirmModal>
    </Stack>
  )
}
