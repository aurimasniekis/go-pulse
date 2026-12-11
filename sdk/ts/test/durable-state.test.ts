// The durable state change path of Client.subscribe against a fake JetStream: term on forged, nak on a key that cannot be
// found, and a final term with StateDroppedError at the durable's server-side MaxDeliver.
import { readFileSync } from 'node:fs'
import { describe, expect, it, vi } from 'vitest'

interface Fake {
  info: { config: { max_deliver: number } }
  existing: boolean
  msgs: unknown[]
}
const fake: Fake = { info: { config: { max_deliver: 0 } }, existing: false, msgs: [] }

vi.mock('@nats-io/jetstream', async (orig) => ({
  ...(await orig<typeof import('@nats-io/jetstream')>()),
  jetstream: () => ({
    consumers: {
      get: async () => ({
        info: async () => fake.info,
        consume: async () => ({ stop: () => undefined, async *[Symbol.asyncIterator]() { yield* fake.msgs } }),
      }),
    },
  }),
  jetstreamManager: async () => ({
    consumers: {
      add: async (_s: string, cfg: { max_deliver?: number }) => {
        if (fake.existing) throw new Error('consumer name already in use')
        return { config: { max_deliver: cfg.max_deliver ?? -1 } }
      },
    },
  }),
}))

const { Client } = await import('../src/client.js')
const { StateDroppedError, StateUnverifiedError, parseStateKey } = await import('../src/statesig.js')

interface Case { name: string; subject: string; headers: Record<string, string[]>; body: string }
const V = JSON.parse(readFileSync(new URL('../../conformance/statesig.json', import.meta.url), 'utf8')) as { keys: { public_key: string }[]; valid: Case[]; invalid: Case[] }
const keys = await Promise.all(V.keys.map((k) => parseStateKey(k.public_key)))
const valid = V.valid[0]!
const forged = V.invalid.find((c) => c.name === 'forged key id')!

function msg(c: Case, deliveryCount: number) {
  const calls: unknown[] = []
  return {
    calls,
    subject: c.subject,
    headers: { values: (k: string) => c.headers[k] ?? [] },
    data: new TextEncoder().encode(c.body),
    info: { deliveryCount, stream: 'EVENTS', streamSequence: 1 },
    timestampNanos: 0,
    term: () => calls.push('term'),
    nak: (ms?: number) => calls.push(['nak', ms]),
    ack: () => calls.push('ack'),
  }
}

async function run(msgs: ReturnType<typeof msg>[], o: Record<string, unknown>, opts: { existing?: number } = {}) {
  fake.msgs = msgs
  fake.existing = opts.existing !== undefined
  fake.info = { config: { max_deliver: opts.existing ?? 0 } }
  const errs: Error[] = []
  const c = new Client({} as never, 'cli', 'src', 'EVENTS')
  const got: unknown[] = []
  for await (const d of c.subscribe('evt.pulse.state.>', { durable: 'd', onError: (e) => errs.push(e), ...o })) got.push(d)
  return { got, errs }
}

const noKeys = async () => []

describe('durable state change events', () => {
  it('terms a forged event', async () => {
    const m = msg(forged, 1)
    const { got, errs } = await run([m], { stateKeys: keys })
    expect(got).toEqual([])
    expect(m.calls).toEqual(['term'])
    expect(errs).toHaveLength(1)
    expect(errs[0]).toBeInstanceOf(StateUnverifiedError)
  })
  it('naks a key that cannot be found, with a growing delay', async () => {
    const m = msg(valid, 2)
    const { got, errs } = await run([m], { stateKeysFunc: noKeys })
    expect(got).toEqual([])
    expect(m.calls).toEqual([['nak', 2000]])
    expect(errs[0]).toBeInstanceOf(StateUnverifiedError)
    expect(errs[0]).not.toBeInstanceOf(StateDroppedError)
  })
  it("gives up at the durable's MaxDeliver, below the default bound", async () => {
    const early = msg(valid, 2)
    const last = msg(valid, 3)
    const { got, errs } = await run([early, last], { stateKeysFunc: noKeys })
    // a new durable gets the server default (unlimited): the default bound of 10 applies
    expect(early.calls).toEqual([['nak', 2000]])
    expect(last.calls).toEqual([['nak', 4000]])
    expect(got).toEqual([])
    expect(errs.every((e) => !(e instanceof StateDroppedError))).toBe(true)
    const existingEarly = msg(valid, 2)
    const existingLast = msg(valid, 3)
    const r = await run([existingEarly, existingLast], { stateKeysFunc: noKeys }, { existing: 3 })
    expect(existingEarly.calls).toEqual([['nak', 2000]])
    expect(existingLast.calls).toEqual(['term'])
    expect(r.errs[r.errs.length - 1]).toBeInstanceOf(StateDroppedError)
  })
})
