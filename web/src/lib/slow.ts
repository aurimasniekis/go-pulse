import type { Schemas } from '@/api/client'

/** "Slow Consumer (Pending Bytes)" -> "pending bytes limit"; "(Write Deadline)" -> "write deadline". */
export function slowReasonText(reason: string): string {
  const m = /\(([^)]*)\)/.exec(reason)
  const what = m?.[1]?.toLowerCase()
  if (what === 'pending bytes') return 'pending bytes limit'
  return what || reason || '—'
}

/** Who the event is: the Pulse client, else the connection's own name, else its address. */
export function slowWho(e: Pick<Schemas['SlowEvent'], 'client_name' | 'connection_name' | 'ip' | 'cid'>): string {
  return e.client_name || e.connection_name || (e.ip ? `connection from ${e.ip}` : `connection ${e.cid}`)
}

/** The server's count by connection kind, only the kinds that have any: "2 clients · 1 route". */
export function slowByKindText(k: Schemas['SlowByKind'] | undefined): string {
  if (!k) return ''
  const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`
  return [
    k.clients > 0 && plural(k.clients, 'client', 'clients'),
    k.routes > 0 && plural(k.routes, 'route', 'routes'),
    k.gateways > 0 && plural(k.gateways, 'gateway', 'gateways'),
    k.leafs > 0 && plural(k.leafs, 'leaf node', 'leaf nodes'),
  ]
    .filter(Boolean)
    .join(' · ')
}
