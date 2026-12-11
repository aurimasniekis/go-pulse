// State change signature verification against sdk/conformance/statesig.json (shared with the Go and Python SDKs).
import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'
import { parseStateKey, parseStateKeys, StateSignatureError, StateVerifier, stateKeyString, verifyStateChange, isStateSubject, type StateKey } from '../src/statesig.js'

interface Case {
  name: string
  subject: string
  headers: Record<string, string[]>
  body: string
  keys?: string[]
  error?: string
}
const V = JSON.parse(readFileSync(new URL('../../conformance/statesig.json', import.meta.url), 'utf8')) as {
  keys: { key_id: string; public_key: string }[]
  invalid_public_keys: string[]
  valid: Case[]
  invalid: Case[]
}
const enc = new TextEncoder()
const fileKeys = await Promise.all(V.keys.map((k) => parseStateKey(k.public_key)))
const keysOf = async (c: Case): Promise<StateKey[]> => (c.keys ? Promise.all(c.keys.map(parseStateKey)) : fileKeys)

describe('state signature vectors', () => {
  it('key ids and encoding', () => {
    expect(fileKeys.map((k) => k.id)).toEqual(V.keys.map((k) => k.key_id))
    expect(fileKeys.map(stateKeyString)).toEqual(V.keys.map((k) => k.public_key))
  })
  it.each(V.valid.map((c) => [c.name, c] as const))('valid: %s', async (_n, c) => {
    await verifyStateChange(c.subject, c.headers, enc.encode(c.body), await keysOf(c))
  })
  it.each(V.invalid.map((c) => [c.name, c] as const))('invalid: %s', async (_n, c) => {
    const err = await verifyStateChange(c.subject, c.headers, enc.encode(c.body), await keysOf(c)).then(() => undefined, (e) => e)
    expect(err).toBeInstanceOf(StateSignatureError)
    expect((err as StateSignatureError).reason).toBe(c.error)
  })
  it.each(V.invalid_public_keys.map((k) => [k] as const))('invalid public key %j', async (k) => {
    await expect(parseStateKey(k)).rejects.toThrow()
  })
  it('parses the keys endpoint response', async () => {
    const doc = { header: 'Pulse-State-Signature', keys: V.keys.map((k, i) => ({ id: k.key_id, algorithm: 'ed25519', public_key: k.public_key, current: i === 0 })) }
    expect(await parseStateKeys(doc)).toEqual(fileKeys)
    expect(await parseStateKeys(JSON.stringify(doc))).toEqual(fileKeys)
    doc.keys[0]!.id = 'WRONG'
    await expect(parseStateKeys(doc)).rejects.toThrow()
  })
  it('accepts nats-style header objects', async () => {
    const c = V.valid[0]!
    const h = { values: (k: string) => c.headers[k] ?? [] }
    await verifyStateChange(c.subject, h, enc.encode(c.body), fileKeys)
  })
  it('covers the reserved subjects', () => {
    expect(isStateSubject('evt.pulse.state.changed.x') && isStateSubject('_sys.state.x') && isStateSubject('evt.pulse.state.other')).toBe(true)
    expect(isStateSubject('evt.pulse.other.x.y')).toBe(false)
  })
})

describe('StateVerifier', () => {
  const c = V.valid[0]!
  const body = enc.encode(c.body)
  it('delivers, drops and reports once without keys', async () => {
    expect((await new StateVerifier({ keys: fileKeys }).check(c.subject, c.headers, body)).action).toBe('deliver')
    expect((await new StateVerifier({ off: true }).check(c.subject, {}, body)).action).toBe('deliver')
    expect((await new StateVerifier({ keys: fileKeys }).check('evt.home.door.opened', {}, body)).action).toBe('deliver')
    const bad = await new StateVerifier({ keys: fileKeys }).check(c.subject, c.headers, enc.encode('{}'))
    expect(bad.action).toBe('drop')
    expect(bad.err).toBeDefined()
    const sv = new StateVerifier()
    const first = await sv.check(c.subject, c.headers, body)
    const second = await sv.check(c.subject, c.headers, body)
    expect(first.action).toBe('drop')
    expect(first.err).toBeDefined()
    expect(second).toEqual({ action: 'drop' })
  })
  it('retries when the keys cannot be fetched, then delivers', async () => {
    let calls = 0
    let now = 1_000
    const sv = new StateVerifier({
      keysFunc: async () => {
        if (++calls === 1) throw new Error('down')
        return fileKeys
      },
      now: () => now,
    })
    const r = await sv.check(c.subject, c.headers, body)
    expect(r.action).toBe('retry')
    expect(r.err?.message).toContain('down')
    now += 11_000
    expect((await sv.check(c.subject, c.headers, body)).action).toBe('deliver')
    expect(sv.giveUp(10) && !sv.giveUp(9) && sv.giveUp(3, 3)).toBe(true)
  })
})
