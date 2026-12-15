import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { admin, check, unwrap, type EventsPage, type Schemas } from './client'
import { statesRefetchInterval } from '@/lib/states'

/** Query parameters of GET /events, as kept in the explorer URL. */
export interface EventsQuery {
  stream?: string
  subject?: string[]
  dir?: 'forward' | 'backward'
  start_seq?: number
  start_time?: string
  /** Stream time, inclusive: nothing newer is read, in either direction. */
  end_time?: string
  /** Last sequence to read, inclusive, in either direction. */
  to_seq?: number
  limit?: number
  type?: string
  header?: string[]
  contains?: string
  json_path?: string
  json_value?: string
  /** UI only, never sent: the sequence of the event shown in the detail pane. */
  focus?: number
}

export const qk = {
  system: ['system'] as const,
  streams: ['streams'] as const,
  stream: (name: string) => ['streams', name] as const,
  consumers: (name: string) => ['streams', name, 'consumers'] as const,
  events: (q: EventsQuery) => ['events', q] as const,
  overview: (stream: string) => ['overview', stream] as const,
  throughput: (stream: string, range: string, dim: string) => ['throughput', stream, range, dim] as const,
  tree: (stream: string, prefix: string) => ['subjects', stream, prefix] as const,
  subject: (stream: string, subject: string) => ['subject', stream, subject] as const,
}

export function useSystemInfo(enabled = true) {
  return useQuery({
    queryKey: qk.system,
    enabled,
    queryFn: async () => unwrap(await admin.GET('/system/info')),
    refetchInterval: 10_000,
    retry: false,
  })
}

export function useStreams() {
  return useQuery({ queryKey: qk.streams, queryFn: async () => unwrap(await admin.GET('/streams')), refetchInterval: 10_000 })
}

export function useStream(name: string) {
  return useQuery({
    queryKey: qk.stream(name),
    queryFn: async () => unwrap(await admin.GET('/streams/{name}', { params: { path: { name } } })),
    refetchInterval: 10_000,
  })
}

export function useConsumers(name: string) {
  return useQuery({
    queryKey: qk.consumers(name),
    queryFn: async () => unwrap(await admin.GET('/streams/{name}/consumers', { params: { path: { name } } })),
    refetchInterval: 10_000,
  })
}

export function useEvents(query: EventsQuery) {
  const { focus: _focus, ...q } = query // the focused event is not part of the search: moving it must not rescan
  return useInfiniteQuery({
    queryKey: qk.events(q),
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }): Promise<EventsPage> =>
      unwrap(await admin.GET('/events', { params: { query: { ...q, cursor: pageParam } } })),
    getNextPageParam: (last) => last.next || undefined,
    placeholderData: keepPreviousData,
    staleTime: 0,
  })
}

/** One stored event by sequence (the Explorer's focus link when the row is not in the loaded pages). */
export function useEvent(stream: string, seq: number | undefined, enabled: boolean) {
  return useQuery({
    queryKey: ['event', stream, seq] as const,
    enabled: enabled && seq !== undefined,
    retry: false,
    queryFn: async () => unwrap(await admin.GET('/events/{stream}/{seq}', { params: { path: { stream, seq: seq! } } })),
  })
}

export type StreamInput = Schemas['StreamInput']

export function useStreamMutations() {
  const qc = useQueryClient()
  const invalidate = () => qc.invalidateQueries({ queryKey: qk.streams })
  return {
    create: useMutation({
      mutationFn: async (body: StreamInput) => unwrap(await admin.POST('/streams', { body })),
      onSuccess: invalidate,
    }),
    update: useMutation({
      mutationFn: async (body: StreamInput) => unwrap(await admin.PUT('/streams/{name}', { params: { path: { name: body.name } }, body })),
      onSuccess: invalidate,
    }),
    remove: useMutation({
      mutationFn: async (name: string) => {
        const res = await admin.DELETE('/streams/{name}', { params: { path: { name }, query: { confirm: name } } })
        if (res.error) unwrap(res)
      },
      onSuccess: invalidate,
    }),
    removeConsumer: useMutation({
      mutationFn: async ({ stream, consumer }: { stream: string; consumer: string }) => {
        const res = await admin.DELETE('/streams/{name}/consumers/{consumer}', {
          params: { path: { name: stream, consumer }, query: { confirm: consumer } },
        })
        if (res.error) unwrap(res)
      },
      onSuccess: (_d, v) => qc.invalidateQueries({ queryKey: qk.consumers(v.stream) }),
    }),
  }
}

export function useOverview(stream = 'EVENTS') {
  return useQuery({
    queryKey: qk.overview(stream),
    placeholderData: keepPreviousData,
    queryFn: async () => unwrap(await admin.GET('/overview', { params: { query: { stream } } })),
    refetchInterval: 15_000,
  })
}

export function useThroughput(stream: string, range: '1h' | '24h' | '7d' | '30d' | '1y', dim: 'total' | 'type' | 'p1' | 'p2' | 'p3' | 'p4', enabled = true) {
  return useQuery({
    queryKey: qk.throughput(stream, range, dim),
    enabled,
    queryFn: async () => unwrap(await admin.GET('/throughput', { params: { query: { stream, range, dim, top: 6 } } })),
    refetchInterval: range === '1h' ? 15_000 : 60_000,
    placeholderData: keepPreviousData,
  })
}

export function useSubjectTree(stream: string, prefix: string, enabled = true) {
  return useQuery({
    queryKey: qk.tree(stream, prefix),
    queryFn: async () => unwrap(await admin.GET('/subjects/tree', { params: { query: { stream, prefix } } })),
    enabled,
    staleTime: 15_000,
  })
}

export function useSubjectInfo(stream: string, subject: string | null) {
  return useQuery({
    queryKey: qk.subject(stream, subject ?? ''),
    queryFn: async () => unwrap(await admin.GET('/subjects/info', { params: { query: { stream, subject: subject ?? '' } } })),
    enabled: !!subject,
  })
}

export function useClients() {
  return useQuery({ queryKey: ['clients'], queryFn: async () => unwrap(await admin.GET('/clients')), refetchInterval: 15_000 })
}

export function useClient(id: string) {
  return useQuery({
    queryKey: ['clients', id],
    queryFn: async () => unwrap(await admin.GET('/clients/{id}', { params: { path: { id } } })),
    refetchInterval: 15_000,
  })
}

export function useClientConnections(id: string, enabled: boolean) {
  return useQuery({
    queryKey: ['clients', id, 'connections'],
    queryFn: async () => unwrap(await admin.GET('/clients/{id}/connections', { params: { path: { id } } })),
    refetchInterval: 5_000,
    enabled,
  })
}

export function useTokens() {
  return useQuery({ queryKey: ['tokens'], queryFn: async () => unwrap(await admin.GET('/tokens')), refetchInterval: 30_000 })
}

export interface AuditQuery {
  action?: string
  actor?: string
  target?: string
  result?: 'ok' | 'denied' | 'error'
  since?: string // ISO time
  until?: string
}

export function useAudit(q: AuditQuery) {
  return useInfiniteQuery({
    queryKey: ['audit', q],
    initialPageParam: 0,
    queryFn: async ({ pageParam }) =>
      unwrap(await admin.GET('/audit', { params: { query: { ...q, limit: 100, before_id: pageParam || undefined } } })),
    getNextPageParam: (last) => last.next || undefined,
  })
}

export function useInboundHooks() {
  return useQuery({ queryKey: ['hooks', 'in'], queryFn: async () => unwrap(await admin.GET('/hooks/inbound')), refetchInterval: 15_000 })
}

export function useOutboundHooks(enabled = true) {
  return useQuery({ queryKey: ['hooks', 'out'], enabled, queryFn: async () => unwrap(await admin.GET('/hooks/outbound')), refetchInterval: 10_000 })
}

export function useDeliveries(id: string | null) {
  return useQuery({
    queryKey: ['hooks', 'out', id, 'deliveries'],
    queryFn: async () => unwrap(await admin.GET('/hooks/outbound/{id}/deliveries', { params: { path: { id: id! }, query: { limit: 200 } } })),
    enabled: !!id,
    refetchInterval: 5_000,
  })
}

export function useSecurity(enabled = true) {
  return useQuery({ queryKey: ['security'], enabled, queryFn: async () => unwrap(await admin.GET('/security')), refetchInterval: 5_000 })
}

export function useCertificates(enabled = true) {
  return useQuery({ queryKey: ['certificates'], enabled, queryFn: async () => unwrap(await admin.GET('/system/certificates')), refetchInterval: 30_000 })
}

export function useAlerts(enabled = true) {
  return useQuery({ queryKey: ['alerts'], enabled, queryFn: async () => unwrap(await admin.GET('/alerts')), refetchInterval: 10_000 })
}

/** Firing alert instances, for the sidebar count; 0 until loaded or when the user cannot read alerts. */
export function useFiringAlerts(enabled = true): number {
  const { data } = useQuery({ queryKey: ['alerts'], queryFn: async () => unwrap(await admin.GET('/alerts')), refetchInterval: 10_000, enabled })
  return data?.firing ?? 0
}

export function useAlertHistory(rule?: string) {
  return useInfiniteQuery({
    queryKey: ['alerts', 'history', rule ?? ''],
    initialPageParam: 0,
    queryFn: async ({ pageParam }) =>
      unwrap(await admin.GET('/alerts/history', { params: { query: { rule: rule || undefined, before_id: pageParam || undefined, limit: 50 } } })),
    getNextPageParam: (last) => (last.length === 50 ? last[last.length - 1].id : undefined),
    refetchInterval: 15_000,
  })
}

export function useConnections() {
  return useQuery({
    queryKey: ['connections'],
    queryFn: async () => unwrap(await admin.GET('/system/connections', { params: { query: { limit: 50 } } })),
    refetchInterval: 10_000,
  })
}

export function useSlowConsumers(enabled = true) {
  return useQuery({
    queryKey: ['slow-consumers'],
    enabled,
    queryFn: async () => unwrap(await admin.GET('/system/slow-consumers', { params: { query: { limit: 25 } } })),
    refetchInterval: 15_000,
  })
}

export function useBackups(enabled = true) {
  return useQuery({
    queryKey: ['backups'],
    enabled,
    queryFn: async () => unwrap(await admin.GET('/backups')),
    // Poll faster while a backup or restore runs.
    refetchInterval: (q) => (q.state.data?.settings?.running || q.state.data?.last_restore?.status === 'running' ? 2_000 : 15_000),
  })
}

export function useBuckets() {
  return useQuery({ queryKey: ['buckets'], queryFn: async () => unwrap(await admin.GET('/kv')), refetchInterval: 15_000 })
}

export function useKVKeys(bucket: string | null, filter: string) {
  return useQuery({
    queryKey: ['kv', bucket, 'keys', filter],
    enabled: !!bucket,
    queryFn: async () => unwrap(await admin.GET('/kv/{bucket}/keys', { params: { path: { bucket: bucket! }, query: { filter: filter || undefined } } })),
  })
}

export function useKVEntry(bucket: string | null, key: string | null) {
  return useQuery({
    queryKey: ['kv', bucket, 'entry', key],
    enabled: !!bucket && !!key,
    queryFn: async () => unwrap(await admin.GET('/kv/{bucket}/entry', { params: { path: { bucket: bucket! }, query: { key: key! } } })),
  })
}

export function useObjects(bucket: string | null) {
  return useQuery({
    queryKey: ['objects', bucket],
    enabled: !!bucket,
    queryFn: async () => unwrap(await admin.GET('/objects/{bucket}', { params: { path: { bucket: bucket! } } })),
  })
}

export function useConfig() {
  return useQuery({ queryKey: ['config'], queryFn: async () => unwrap(await admin.GET('/system/config')), staleTime: 60_000 })
}

/** States, ordered by name; the first page carries the configured limits and what is in use. */
export function useStates(enabled = true) {
  return useInfiniteQuery({
    queryKey: ['states'] as const,
    enabled,
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) => unwrap(await admin.GET('/states', { params: { query: { cursor: pageParam, limit: 100 } } })),
    getNextPageParam: (last) => last.next || undefined,
    refetchInterval: (q) => statesRefetchInterval(q.state.data?.pages.length ?? 0),
  })
}

/** Health of the States engine: lag, progress and counters since pulsed started. */
export function useStatesEngine(enabled = true) {
  return useQuery({
    queryKey: ['states', 'engine'] as const,
    enabled,
    queryFn: async () => unwrap(await admin.GET('/states/engine')),
    refetchInterval: 10_000,
    retry: false,
  })
}

export function useStateDetail(id: string | null) {
  return useQuery({
    queryKey: ['states', 'detail', id] as const,
    enabled: id !== null,
    queryFn: async () => unwrap(await admin.GET('/states/{id}', { params: { path: { id: id ?? '' } } })),
    refetchInterval: 5_000,
  })
}

/** A state's past values from its change events, newest first, within a range; pages go back in time. */
export function useStateHistory(id: string | null, range: { start?: string; end?: string }, enabled = true) {
  return useInfiniteQuery({
    queryKey: ['states', 'history', id, range.start ?? '', range.end ?? ''] as const,
    enabled: enabled && id !== null,
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) =>
      unwrap(
        await admin.GET('/states/{id}/history', {
          params: { path: { id: id ?? '' }, query: { cursor: pageParam, limit: 50, start_time: range.start, end_time: range.end } },
        }),
      ),
    getNextPageParam: (last) => last.next || undefined,
    retry: false,
  })
}

/** A state's actions with their counters. */
export function useStateActions(id: string | null) {
  return useQuery({
    queryKey: ['states', 'actions', id] as const,
    enabled: id !== null,
    queryFn: async () => unwrap(await admin.GET('/states/{id}/actions', { params: { path: { id: id ?? '' } } })),
    refetchInterval: 5_000,
  })
}

export function useMCPApps() {
  return useQuery({
    queryKey: ['mcp-apps'],
    refetchInterval: 30_000,
    queryFn: async () => unwrap(await admin.GET('/mcp/apps')),
  })
}

export type ExplorerView = Schemas['ExplorerView']
export type ReplayJob = Schemas['ReplayJob']
export type ReplayInput = Schemas['ReplayInput']

const viewsKey = ['explorer', 'views'] as const

/** The signed-in user's saved Explorer views, stored in pulsed. */
export function useExplorerViews() {
  return useQuery({ queryKey: viewsKey, queryFn: async () => unwrap(await admin.GET('/explorer/views')), staleTime: 30_000 })
}

export function useExplorerViewMutations() {
  const qc = useQueryClient()
  const done = () => qc.invalidateQueries({ queryKey: viewsKey })
  return {
    create: useMutation({
      mutationFn: async (body: { name: string; query: ExplorerView['query']; preset?: string }) => unwrap(await admin.POST('/explorer/views', { body })),
      onSuccess: done,
    }),
    update: useMutation({
      mutationFn: async ({ id, ...body }: { id: string; name?: string; query?: ExplorerView['query']; preset?: string }) =>
        unwrap(await admin.PUT('/explorer/views/{id}', { params: { path: { id } }, body })),
      onSuccess: done,
    }),
    remove: useMutation({
      mutationFn: async (id: string) => check(await admin.DELETE('/explorer/views/{id}', { params: { path: { id } } })),
      onSuccess: done,
    }),
  }
}

/** The replay jobs of an outbound hook, newest first; polled quickly while one runs. */
export function useReplays(hookId: string | null) {
  return useQuery({
    queryKey: ['hooks', 'out', hookId, 'replays'],
    enabled: !!hookId,
    queryFn: async () => unwrap(await admin.GET('/hooks/outbound/{id}/replays', { params: { path: { id: hookId! } } })),
    refetchInterval: (q) => (q.state.data?.some((j) => j.state === 'running') ? 1_000 : 5_000),
  })
}

export function useReplayMutations(hookId: string | null) {
  const qc = useQueryClient()
  const done = () => qc.invalidateQueries({ queryKey: ['hooks', 'out', hookId, 'replays'] })
  return {
    start: useMutation({
      mutationFn: async (body: ReplayInput) => unwrap(await admin.POST('/hooks/outbound/{id}/replays', { params: { path: { id: hookId! } }, body })),
      onSuccess: done,
    }),
    cancel: useMutation({
      mutationFn: async (job: string) => unwrap(await admin.POST('/hooks/replays/{job}/cancel', { params: { path: { job } } })),
      onSuccess: done,
    }),
  }
}
