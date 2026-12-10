import { describe, expect, it } from 'vitest'
import { addView, loadViews, maxSavedViews, persistViews, removeView, savedViewsKey, viewQuery } from './savedViews'

function memory(initial?: string) {
  const m = new Map<string, string>(initial === undefined ? [] : [[savedViewsKey, initial]])
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v), raw: () => m.get(savedViewsKey) }
}

let n = 0
const id = () => `v${++n}`

describe('saved views', () => {
  it('keeps filters but never the focused event or the page size', () => {
    expect(viewQuery({ stream: 'EVENTS', subject: ['evt.a.>'], focus: 12, limit: 100, type: 'a.b.c.v1' })).toEqual({ stream: 'EVENTS', subject: ['evt.a.>'], type: 'a.b.c.v1' })
  })

  it('adds, replaces by name and removes', () => {
    let v = addView([], 'Doors', { subject: ['evt.home.door.>'] }, '24h', id)
    expect(v).toHaveLength(1)
    expect(v[0].preset).toBe('24h')
    v = addView(v, 'doors', { type: 'x.y.z.v1' }, 'custom', id)
    expect(v).toHaveLength(1)
    expect(v[0].query).toEqual({ type: 'x.y.z.v1' })
    expect(v[0].preset).toBeUndefined()
    expect(addView(v, '   ', {}, undefined, id)).toBe(v)
    expect(removeView(v, v[0].id)).toEqual([])
  })

  it('caps the list at the maximum', () => {
    let v = [] as ReturnType<typeof addView>
    for (let i = 0; i < maxSavedViews + 5; i++) v = addView(v, `view ${i}`, {}, undefined, id)
    expect(v).toHaveLength(maxSavedViews)
    expect(v[0].name).toBe(`view ${maxSavedViews + 4}`)
  })

  it('round-trips through storage', () => {
    const store = memory()
    const v = addView([], 'Errors', { contains: 'error', dir: 'forward' }, undefined, id)
    persistViews(v, store)
    expect(loadViews(store)).toEqual([{ ...v[0], preset: undefined }])
  })

  it('survives garbage and missing storage', () => {
    expect(loadViews(memory('{not json'))).toEqual([])
    expect(loadViews(memory('{"a":1}'))).toEqual([])
    expect(loadViews(memory(JSON.stringify([{ id: 1 }, null, { id: 'x', name: ' ', query: {} }, { id: 'ok', name: 'Fine', query: { stream: 'S', evil: 1 } }])))).toEqual([
      { id: 'ok', name: 'Fine', query: { stream: 'S' }, preset: undefined },
    ])
    expect(loadViews(undefined)).toEqual([])
    expect(() => persistViews([], undefined)).not.toThrow()
    const failing = { getItem: () => null, setItem: () => { throw new Error('quota') } }
    expect(() => persistViews([], failing)).not.toThrow()
  })
})
