// Verification of the Pulse-State-Signature of state change events (the Go SDK's pkg/pulse/statesig and statecheck.go).
//
// pulsed signs the stored change events (evt.pulse.state.changed.<name>) and the core notifications (_sys.state.<name>)
// with an Ed25519 key. The signature travels in the Pulse-State-Signature header as "v1;kid=<key id>;sig=<base64url>" and
// covers
//
//   pulse.state.changed.v1 LF <subject> LF <Nats-Msg-Id> LF hex(sha256(<body>))
//
// so a copy under another subject or state, or with another body or message ID, does not verify. The public keys are listed
// by pulsed at GET /api/v1/state-keys (no token); fetchStateKeys reads them. Uses WebCrypto (node >= 22 and browsers with
// Ed25519). Shared vectors: sdk/conformance/statesig.json.

export const StateSignatureHeader = 'Pulse-State-Signature'
export const StateEventPrefix = 'evt.pulse.state.changed.'
export const StateNotifyPrefix = '_sys.state.'
export const StateReservedPrefix = 'evt.pulse.state.'

const version = 'v1'
const domain = 'pulse.state.changed.v1'
const idHeader = 'Nats-Msg-Id'
const subjectHeader = 'Nats-Subject'

/** A state change message was not delivered because its signature is missing, malformed or does not verify, or because the
 * keys needed to check it could not be obtained (a durable subscription retries the latter). */
export class StateUnverifiedError extends Error {
  override name = 'StateUnverifiedError'
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options)
  }
}

/** Reported once per event when a durable subscription gives up on an event whose keys could not be obtained and terms it
 * (see stateMaxDeliveries): the event is lost to the subscription. */
export class StateDroppedError extends StateUnverifiedError {
  override name = 'StateDroppedError'
}

/** Reported once per subscription when state change events arrive but no keys are configured (stateKeys, stateKeysFunc). */
export class StateKeysMissingError extends Error {
  override name = 'StateKeysMissingError'
}

export type StateSignatureReason = 'unsigned' | 'malformed' | 'unknown_key' | 'bad_signature'

/** verifyStateChange failed; reason says why (the Go SDK's statesig.Err*). */
export class StateSignatureError extends StateUnverifiedError {
  override name = 'StateSignatureError'
  constructor(readonly reason: StateSignatureReason, message: string) {
    super(message)
  }
}

/** A public verification key and its ID. */
export interface StateKey {
  id: string
  public: Uint8Array
}

/** Header values: a record whose values are a string or every value of a repeated header, or nats MsgHdrs. */
export type StateHeaders = { values(k: string): string[] } | Record<string, string | readonly string[] | undefined>

const b32 = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'

function base32NoPad(b: Uint8Array): string {
  let out = ''
  let bits = 0
  let acc = 0
  for (const x of b) {
    acc = (acc << 8) | x
    bits += 8
    while (bits >= 5) {
      out += b32[(acc >>> (bits - 5)) & 31]
      bits -= 5
    }
  }
  if (bits > 0) out += b32[(acc << (5 - bits)) & 31]
  return out
}

function b64urlEncode(b: Uint8Array): string {
  let s = ''
  for (const x of b) s += String.fromCharCode(x)
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

/** Decodes unpadded base64url; undefined for anything else (padding, other alphabets, a dangling bit). */
function b64urlDecode(s: string): Uint8Array | undefined {
  if (!/^[A-Za-z0-9_-]*$/.test(s) || s.length % 4 === 1) return undefined
  const bin = atob(s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (s.length % 4)) % 4))
  const out = Uint8Array.from(bin, (c) => c.charCodeAt(0))
  return b64urlEncode(out) === s ? out : undefined
}

const hex = (b: Uint8Array) => Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
const sha256 = async (b: Uint8Array) => new Uint8Array(await globalThis.crypto.subtle.digest('SHA-256', b as Uint8Array<ArrayBuffer>))

/** The ID of a public key: base32 (no padding) of the first 10 bytes of its SHA-256. */
export async function stateKeyId(pub: Uint8Array): Promise<string> {
  return base32NoPad((await sha256(pub)).subarray(0, 10))
}

/** Decodes a public key as the keys endpoint lists it (public_key: base64url, no padding). */
export async function parseStateKey(s: string): Promise<StateKey> {
  const b = b64urlDecode(s)
  if (!b || b.length !== 32) throw new Error(`pulse: invalid state key ${JSON.stringify(s)}`)
  return { id: await stateKeyId(b), public: b }
}

/** The published encoding of a key (base64url, no padding). */
export const stateKeyString = (k: StateKey): string => b64urlEncode(k.public)

/** Parses the body of GET /api/v1/state-keys ({header, keys: [{id, algorithm, public_key, current}]}). */
export async function parseStateKeys(doc: string | Uint8Array | { keys?: { id?: string; algorithm?: string; public_key: string }[] }): Promise<StateKey[]> {
  const d = typeof doc === 'string' ? JSON.parse(doc) : doc instanceof Uint8Array ? JSON.parse(new TextDecoder().decode(doc)) : doc
  const out: StateKey[] = []
  for (const k of (d as { keys?: { id?: string; algorithm?: string; public_key: string }[] }).keys ?? []) {
    if (k.algorithm && k.algorithm.toLowerCase() !== 'ed25519') throw new Error(`pulse: unsupported state key algorithm ${k.algorithm}`)
    const pk = await parseStateKey(k.public_key)
    if (k.id && k.id !== pk.id) throw new Error(`pulse: state key ${k.id} does not match its public key`)
    out.push(pk)
  }
  return out
}

/** Reads the keys from pulsed's public API (GET <baseUrl>/api/v1/state-keys; no token), with a 10 second timeout. */
export async function fetchStateKeys(baseUrl: string, fetchFn: typeof fetch = globalThis.fetch): Promise<StateKey[]> {
  const r = await fetchFn(baseUrl.replace(/\/+$/, '') + '/api/v1/state-keys', { headers: { Accept: 'application/json' }, signal: AbortSignal.timeout(10_000) })
  if (!r.ok) throw new Error(`pulse: state keys: HTTP ${r.status}`)
  return parseStateKeys(await r.text())
}

/** Whether subject is one pulsed signs or reserves for its state change messages. */
export const isStateSubject = (subject: string): boolean => subject.startsWith(StateReservedPrefix) || subject.startsWith(StateNotifyPrefix)

function values(h: StateHeaders | undefined, name: string): string[] {
  if (!h) return []
  if (typeof (h as { values?: unknown }).values === 'function') return [...(h as { values(k: string): string[] }).values(name)]
  const v = (h as Record<string, string | readonly string[] | undefined>)[name]
  return v === undefined ? [] : typeof v === 'string' ? [v] : [...v]
}

function parseSignature(v: string): { kid: string; sig: Uint8Array } {
  const bad = new StateSignatureError('malformed', 'pulse: malformed state signature header')
  const parts = v.split(';')
  if (parts.length !== 3 || parts[0] !== version || !parts[1]!.startsWith('kid=') || !parts[2]!.startsWith('sig=')) throw bad
  const kid = parts[1]!.slice(4)
  const sig = b64urlDecode(parts[2]!.slice(4))
  if (!kid || !sig || sig.length !== 64) throw bad
  return { kid, sig }
}

/** Checks the signature of a state change message against keys; resolves, or rejects with a StateSignatureError. headers
 * must hold the Nats-Msg-Id and exactly one signature header; a Nats-Subject header, when present, must be a single value
 * equal to subject. */
export async function verifyStateChange(subject: string, headers: StateHeaders | undefined, body: Uint8Array, keys: readonly StateKey[]): Promise<void> {
  const sigs = values(headers, StateSignatureHeader)
  if (sigs.length === 0) throw new StateSignatureError('unsigned', 'pulse: message is not signed')
  if (sigs.length > 1) throw new StateSignatureError('malformed', 'pulse: more than one state signature header')
  const sv = values(headers, subjectHeader)
  if (sv.length > 0 && (sv.length !== 1 || sv[0] !== subject)) throw new StateSignatureError('malformed', 'pulse: Nats-Subject does not match the subject')
  const ids = values(headers, idHeader)
  if (ids.length !== 1 || !ids[0]) throw new StateSignatureError('malformed', 'pulse: message needs exactly one Nats-Msg-Id')
  const { kid, sig } = parseSignature(sigs[0]!)
  const key = keys.find((k) => k.id === kid)
  if (!key) throw new StateSignatureError('unknown_key', `pulse: state change signed with an unknown key ${kid}`)
  const signed = new TextEncoder().encode(`${domain}\n${subject}\n${ids[0]}\n${hex(await sha256(body))}`)
  let ok = false
  if (key.public.length === 32) {
    const k = await globalThis.crypto.subtle.importKey('raw', key.public as Uint8Array<ArrayBuffer>, 'Ed25519', false, ['verify'])
    ok = await globalThis.crypto.subtle.verify('Ed25519', k, sig as Uint8Array<ArrayBuffer>, signed as Uint8Array<ArrayBuffer>)
  }
  if (!ok) throw new StateSignatureError('bad_signature', 'pulse: state signature does not verify')
}

export type StateAction = 'deliver' | 'drop' | 'retry'

const keyRefreshMs = 60_000 // earliest re-fetch after a successful fetch, when a key is unknown
const keyBackoffMs = 10_000 // earliest new attempt after a failed fetch
const defaultMaxDeliveries = 10

export interface StateVerifierOptions {
  keys?: readonly StateKey[]
  keysFunc?: () => Promise<readonly StateKey[]>
  off?: boolean
  maxDeliveries?: number
  now?: () => number
}

/** The verification settings and key cache of one subscription (the Go SDK's stateVerify). */
export class StateVerifier {
  readonly #keys: StateKey[]
  readonly #fetch?: () => Promise<readonly StateKey[]>
  readonly #off: boolean
  readonly #max: number
  readonly #now: () => number
  #fetched: StateKey[] = []
  #last: number | undefined
  #retryAt = 0
  #missingReported = false

  constructor(o: StateVerifierOptions = {}) {
    this.#keys = [...(o.keys ?? [])]
    this.#fetch = o.keysFunc
    this.#off = o.off ?? false
    this.#max = o.maxDeliveries && o.maxDeliveries > 0 ? o.maxDeliveries : defaultMaxDeliveries
    this.#now = o.now ?? Date.now
  }

  /** Whether an event delivered numDelivered times must be termed rather than nak'd again; maxDeliver is the durable's server-side limit. */
  giveUp(numDelivered: number, maxDeliver = 0): boolean {
    let limit = this.#max
    if (maxDeliver > 0 && maxDeliver < limit) limit = maxDeliver
    return numDelivered >= limit
  }

  async #keysFor(refresh: boolean): Promise<{ keys: StateKey[]; err?: unknown }> {
    if (!this.#fetch) return { keys: this.#keys }
    const now = this.#now()
    let due = now >= this.#retryAt
    if (due && this.#last !== undefined) due = refresh && now - this.#last >= keyRefreshMs
    let err: unknown
    if (due) {
      this.#retryAt = now + keyBackoffMs // claim the fetch so a concurrent caller does not repeat it
      try {
        this.#fetched = [...(await Promise.race([this.#fetch(), new Promise<never>((_, rej) => setTimeout(() => rej(new Error('state keys fetch timed out')), 10_000).unref?.())]))]
        this.#last = this.#now()
        this.#retryAt = 0
      } catch (e) {
        this.#retryAt = this.#now() + keyBackoffMs
        err = e
      }
    } else if (this.#last === undefined) err = new Error('pulse: state keys not fetched yet (retrying)')
    return { keys: [...this.#keys, ...this.#fetched], err }
  }

  /** Loads the keys when the subscription starts, so the first events find them. A failure is not fatal. */
  async prefetch(): Promise<void> {
    if (!this.#off && this.#fetch) await this.#keysFor(false)
  }

  /** Classifies one message: the action, and the error to report (drop without one is silent). */
  async check(subject: string, headers: StateHeaders | undefined, data: Uint8Array): Promise<{ action: StateAction; err?: Error }> {
    if (this.#off || !isStateSubject(subject)) return { action: 'deliver' }
    if (this.#keys.length === 0 && !this.#fetch) {
      const first = this.#missingReported
      this.#missingReported = true
      return first
        ? { action: 'drop' }
        : { action: 'drop', err: new StateKeysMissingError('pulse: state change events dropped: no state keys configured (see stateKeys, stateKeysFunc, unverifiedStateChanges)') }
    }
    let { keys, err: fetchErr } = await this.#keysFor(false)
    let err: unknown = await verifyStateChange(subject, headers, data, keys).then(() => undefined, (e) => e)
    if (this.#fetch && err instanceof StateSignatureError && err.reason === 'unknown_key') {
      // Unknown key (possibly rotated): re-fetch, within the bounds of keysFor.
      const r = await this.#keysFor(true)
      keys = r.keys
      fetchErr ??= r.err
      err = await verifyStateChange(subject, headers, data, keys).then(() => undefined, (e) => e)
    }
    if (err === undefined) return { action: 'deliver' }
    const why = err instanceof Error ? err.message : String(err)
    if (this.#fetch && err instanceof StateSignatureError && err.reason === 'unknown_key') {
      const extra = fetchErr ? ` (state keys: ${fetchErr instanceof Error ? fetchErr.message : String(fetchErr)})` : ''
      return { action: 'retry', err: new StateUnverifiedError(`pulse: state change event not verified: ${subject}: ${why}${extra}`, { cause: err }) }
    }
    return { action: 'drop', err: new StateUnverifiedError(`pulse: state change event not verified: ${subject}: ${why}`, { cause: err }) }
  }
}
