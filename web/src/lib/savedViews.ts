import type { EventsQuery } from '@/api/queries'
import { parseEventsSearch } from './search'

/** An Explorer view (kept in pulsed per user; earlier versions kept them in the browser): the filters (without the focused event) and, for a relative range, its preset. */
export interface SavedView {
  id: string
  name: string
  query: EventsQuery
  /** A relative range preset ("24h"): applying the view recomputes the start instead of reusing the saved instant. */
  preset?: string
}

export const savedViewsKey = 'pulse.explorer.views.v1'
export const tailViewsKey = 'pulse.tail.views.v1'
export const maxSavedViews = 30

type Store = Pick<Storage, 'getItem' | 'setItem'> & Partial<Pick<Storage, 'removeItem'>>

const browserStore = (): Store | undefined => {
  try {
    return typeof localStorage === 'undefined' ? undefined : localStorage
  } catch {
    return undefined // storage blocked
  }
}

/** The query kept in a view: filters only, never the focused event. */
export function viewQuery(q: EventsQuery): EventsQuery {
  const { focus: _focus, limit: _limit, ...rest } = q
  return parseEventsSearch(rest as Record<string, unknown>)
}

function clean(raw: unknown): SavedView[] {
  if (!Array.isArray(raw)) return []
  const out: SavedView[] = []
  for (const v of raw) {
    if (!v || typeof v !== 'object') continue
    const { id, name, query, preset } = v as Record<string, unknown>
    if (typeof id !== 'string' || typeof name !== 'string' || !name.trim() || typeof query !== 'object' || query === null) continue
    out.push({ id, name: name.trim().slice(0, 60), query: viewQuery(query as EventsQuery), preset: typeof preset === 'string' ? preset : undefined })
  }
  return out.slice(0, maxSavedViews)
}

export function loadViews(store: Store | undefined = browserStore(), key = savedViewsKey): SavedView[] {
  if (!store) return []
  try {
    return clean(JSON.parse(store.getItem(key) ?? '[]'))
  } catch {
    return []
  }
}

export function persistViews(views: SavedView[], store: Store | undefined = browserStore(), key = savedViewsKey): void {
  try {
    store?.setItem(key, JSON.stringify(views.slice(0, maxSavedViews)))
  } catch {
    // quota or blocked storage: the view list stays in memory for this session
  }
}

/** Adds a view, or replaces the one with the same name (case-insensitive). Returns the new list; empty names are refused. */
export function addView(views: SavedView[], name: string, query: EventsQuery, preset?: string, newId: () => string = () => crypto.randomUUID()): SavedView[] {
  const n = name.trim().slice(0, 60)
  if (!n) return views
  const view: SavedView = { id: newId(), name: n, query: viewQuery(query), preset: preset && preset !== 'any' && preset !== 'custom' ? preset : undefined }
  const rest = views.filter((v) => v.name.toLowerCase() !== n.toLowerCase())
  return [view, ...rest].slice(0, maxSavedViews)
}

/** Drops the views earlier versions kept in this browser, once they are imported into the account. */
export function clearLegacyViews(store: Store | undefined = browserStore(), key = savedViewsKey): void {
  try {
    store?.removeItem?.(key)
  } catch {
    // blocked storage
  }
}

export function removeView(views: SavedView[], id: string): SavedView[] {
  return views.filter((v) => v.id !== id)
}
