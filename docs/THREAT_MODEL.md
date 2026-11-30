# Pulse — Threat Model

> Status: established at M0 (2026-10-23). Update with every security-relevant ADR.
> Scope: the `pulsed` server, NATS as configured by pulsed, the SDKs/CLI, and the reference deployment (one VPS behind Cloudflare).

## 1. Assets

| # | Asset | Where | Why it matters |
|---|---|---|---|
| A1 | Event history | NATS `EVENTS` store, backups | Personal data from every tool, 1–2 years deep. |
| A2 | Operator and account signing keys | `keys.enc` (sealed) | Whoever holds them can mint any credential. |
| A3 | Master key | compose secret (ansible-vault) | Unseals A2. |
| A4 | Client credentials (`.creds`) | Each tool's host | Act as the client within its grants. |
| A5 | HTTP tokens, hook secrets, notifier tokens | SQLite (hashes / sealed values), secret files | Publish/forge events, spam alerts. |
| A6 | pulsed state | SQLite `pulse.db` | Client list, grants, audit, bans. |
| A7 | TLS keys (origin cert, LE cert, internal CA) | data volume, secrets | Impersonate the origin or the NATS endpoint. |
| A8 | Backups and age recipients | S3 | Copy of A1 and A6 (encrypted). |
| A9 | Cloudflare and S3 API tokens | secret files | DNS takeover, firewall bypass, backup deletion. |

## 2. Adversaries

| # | Adversary | Capabilities |
|---|---|---|
| ADV-1 | Internet attacker | Reaches 4222 and Cloudflare-fronted 443 routes; scans; brute-forces tokens and creds. |
| ADV-2 | Non-Cloudflare direct attacker | Sends traffic straight to the origin IP on 443. |
| ADV-3 | Compromised tool | Holds one client's `.creds` or one HTTP token. |
| ADV-4 | Malicious webhook sender | Posts forged or replayed payloads to `/hooks/*`. |
| ADV-5 | Malicious outbound target / DNS | Steers outbound webhooks to internal addresses (SSRF). |
| ADV-6 | Another Cloudflare customer | Points their own zone at the origin IP to bypass WAF rules. |
| ADV-7 | Backup storage provider | Reads or deletes S3 objects. |
| ADV-8 | Local unprivileged process on the VPS | Reaches loopback ports. |

## 3. Threats and controls

| ID | Threat | Adversary | Controls | Requirements | Residual risk |
|---|---|---|---|---|---|
| T-01 | Credential brute force on 4222 | ADV-1 | NATS JWT auth (no passwords), AUTH.ERR → ban detector → nftables drop | PL-AUTH-001, PL-BAN-001..007 | Attacker rotates IPs; bans are a nuisance filter. |
| T-02 | Token brute force on `/api/v1` | ADV-1 | 256-bit tokens, hashed at rest, 401 → ban, per-IP rate limit, CF rate-limit rule | PL-ING-001, PL-ING-007, PL-EDGE-009 | — |
| T-03 | Direct-to-origin traffic bypassing Cloudflare | ADV-2 | nftables allows 443 only from CF ranges; AOP mTLS required (prod refuses to start without the AOP CA) | PL-EDGE-003 | CF range list drift (refreshed daily). |
| T-04 | Another CF customer reaching the origin | ADV-6 | Per-hostname AOP with the module's own CA, not the shared CF CA | PL-EDGE-003, ADR-0009 | — |
| T-05 | Spoofed `CF-Connecting-IP` to evade bans or frame others | ADV-1/2 | Trusted only from CF peers that passed mTLS | PL-EDGE-004 | — |
| T-06 | Spoofed `X-Forwarded-For` on `/ws` (NATS trusts the first XFF) | ADV-1 | Proxy rewrites XFF to a single trusted value | PL-EDGE-005 | — |
| T-07 | Unauthorized dashboard or admin API use | ADV-1/8 | Sign-in for every request (no anonymous mode), per-operation permissions, server-side sessions bound to their listener, session CSRF token + Origin check, strict CSP; public exposure only behind Cloudflare AOP on the dashboard host | PL-ADM-001..004, PL-USR-003/004/011, ADR-0038 | A signed-in user can do what their role allows. |
| T-08 | Compromised tool escalates beyond grants | ADV-3 | Least-privilege scoped signing key, explicit denies, inbox per client | PL-AUTH-003..006, ADR-0025 | Reads all events on granted subjects. |
| T-09 | Compromised tool keeps access after detection | ADV-3 | Revoke removes scoped key + revocation + KICK within 5 s | PL-AUTH-007 | — |
| T-10 | Forged/replayed webhooks | ADV-4 | Per-hook verifiers, constant-time compare, timestamp tolerance, bans | PL-HOOK-002..004 | Shared-secret hooks have no replay protection (documented). |
| T-11 | SSRF via outbound webhooks | ADV-5 | Dialer checks resolved IPs; blocks loopback/private/link-local/CGNAT/metadata; no redirects to blocked IPs | PL-HOOK-008 | DNS rebinding is handled by checking at dial time. |
| T-12 | Durable consumer name squatting | ADV-3 | Durables are created only with names prefixed by the client ID via an explicit `durable` grant; other names are ephemeral | ADR-0007 | A `subscribe` grant allows `CONSUMER.INFO` and `MSG.NEXT` on any consumer of that stream by name, so a client that learns another client's durable name can pull from it (stealing deliveries) and read events outside its own grants if that durable's filter is wider. Durable names start with the owner's client ID (80-bit random ULID, never shown to other clients); `CONSUMER.LIST`/`NAMES` and consumer advisories are not granted. Open: R-05. |
| T-13 | Key theft from the data volume | ADV-8 | `keys.enc` sealed with the master key, which lives only in a compose secret | PL-KEY-001..002 | Root on the host can read both. |
| T-14 | Backup disclosure or deletion | ADV-7, ADV-1 after host compromise | age encryption (+S2) before upload; identity offline; chunk names are keyed HMACs (no content guessing); plaintext `refs.json` holds no names | PL-BAK-002, ADR-0035 | Deletion by the provider, or by an attacker with the server's S3 key (prune deletes): use versioned / object-locked buckets. |
| T-23 | Forged backup objects (age recipients are public) | ADV-7 | Chunk HMAC names, manifest MAC and file SHA-256s keyed from the master key are checked before use; replace restores verify every chunk before deleting the stream | PL-BAK-006, ADR-0035 | Without the master key (lost vault), restores fall back to age-only authenticity. |
| T-15 | Disk exhaustion / ingest flood | ADV-3 | `max_bytes` with discard old, `max_payload` 1 MB, per-IP rate limits, disk forecast alerts | PL-BUS-001, PL-OBS-004 | A granted publisher can push old history out. |
| T-16 | Explorer queries as a DoS vector | ADV-8 | Budgets (50k msgs, 64 MB, 3 s, 4 concurrent), tail session caps | PL-EXP-006..007 | — |
| T-17 | Log/audit leaks of secrets | all | Redaction helpers; audit never stores secrets; notifier tokens/webhook URLs come from files and transport errors are stripped of their URL (ADR-0033) | PL-OBS-001, PL-AUD-003, PL-OBS-006 | A notifier service echoing a token in an error body would be logged (truncated); neither Telegram nor Discord does. |
| T-18 | Cloudflare/DNS token misuse | ADV-1 after host compromise | Scoped tokens (DNS edit only for ACME, list edit only for bans) | PL-EDGE-006, PL-BAN-008 | — |
| T-19 | Ban of the operator or Cloudflare itself | ADV-1 (framing) | Never-ban list incl. CF ranges, private ranges, allowlist | PL-BAN-004 | — |
| T-20 | SQLite corruption or concurrent writers | — | flock, WAL + `synchronous=FULL`, `quick_check`, backups | PL-DB-001..007 | — |
| T-22 | Metrics endpoint reveals topology (stream names, connection counts, certificate expiry) | ADV-8 | Metrics listener on host loopback only; route labels carry no names, IDs or subjects (ADR-0034) | PL-OBS-002 | ADV-8 already has the admin UI (T-07). |
| T-21 | DNS rebinding: a web page resolves its own hostname to 127.0.0.1 and talks to the admin API from the operator's browser | ADV-1 via operator browser | Admin listener accepts only Host 127.0.0.1/localhost/::1 (+ `PULSE_ADMIN_HOSTS`), 421 otherwise; CSRF header on writes; no CORS | PL-ADM-004 | Only while the operator has the SSH tunnel open; host check closes it. |
| T-24 | Credential stuffing and password guessing against dashboard sign-in | ADV-1 | Argon2id, uniform errors with equal work, per-account and per-address throttling, TOTP mandatory for administrators and operators, failed public sign-ins feed bans, per-IP sign-in rate limit, audit | PL-USR-002/005/006 | Viewer and auditor accounts may use passwords alone unless `PULSE_MFA_REQUIRED_ROLES` includes them. |
| T-25 | Stolen session cookie (XSS, malware on the operator's machine) | ADV-1 | HttpOnly `__Host-` cookie, strict CSP, idle/absolute expiry, listener binding, re-authentication for credential-revealing and administrative actions, session list and revocation | PL-USR-004/010 | Within the reauth window a stolen session can do what the role allows. |
| T-26 | Malicious or misconfigured identity provider, forged or replayed ID tokens | ADV-1, ADV-5 | PKCE, state bound to the browser and single use, nonce, iss/aud/azp/time checks, asymmetric algorithms only, JWKS refetch limits, https-only endpoints on the issuer's site, private networks refused unless allowed, identities by (iss, sub) never email, JIT only with restrictions | PL-USR-008/009 | A provider (or its administrator) can sign in any identity linked to it, with the mapped roles. |
| T-27 | Leaked personal access token | ADV-8 | Accepted on the loopback listener; on the public host only when `PULSE_ADMIN_PUBLIC_TOKENS` is on and from the token's own networks (at least /16 or /48, checked against the AOP-verified client address), with refused attempts feeding the ban detector (ADR-0041); role capped by the user's current roles, expiry, MAC at rest, revocation, uses attributed in the audit log | PL-USR-012 | A token plus a shell on the host, or a token with networks plus an address in them, acts as its user's role. |
| T-28 | Locking every administrator out (lost factor, SSO outage, SSO-only misconfiguration) | operator error | Last-administrator guards (manual changes and SSO sync), SSO-only only after a test login with an SSO administrator, break-glass `pulsed admin recover` on the host | PL-USR-003/007/010 | Break-glass needs root on the host and the master key. |
| T-29 | Leaked never-expiring HTTP token (phone or IoT publisher) | ADV-3 | Only narrow tokens may skip expiry: publish grants on literal `evt.<domain>.<entity>` subjects with at least 4 tokens and no `>`, and narrow `state` read grants (ADR-0043, T-36), enforced by the server (ADR-0042); revocation, 401 → ban against guessing, optional source CIDRs, last use time and address, audit log | PL-ING-001, PL-ING-007 | The holder can publish forged events on those subjects until the operator revokes the token; it cannot read events, request or publish elsewhere; with `state` grants it also reads the states they name (T-36). |
| T-30 | A public state discloses personal activity (presence, routines) | ADV-1 | Double opt-in (`PULSE_STATES_PUBLIC` and per state), re-authentication to make a state public, explicit `value` mapping (null by default, lint for whole payloads), timestamps hidden by default, UI warning, audit of visibility changes (ADR-0043) | PL-STATE-008, PL-STATE-010 | Anyone can poll the value and infer transition times; a public count discloses the event rate on its subjects. |
| T-31 | Forged events flip a state others rely on | ADV-3 (e.g. a leaked never-expiring publish token) | Narrow publish grants (ADR-0042), revocation, rules and window `where` can check `source`/`type`, audit | PL-STATE-001, PL-ING-001 | A state is as trustworthy as its least-trusted publisher. |
| T-32 | Crafted payloads make expressions slow or memory-hungry | ADV-3 | 2 KiB source and 256-node limits, VM memory budget, payload parse cap 64 KiB and depth 32, no regular expressions from data, `now` and `repeat` disabled, slow-evaluation metric, fuzz test | PL-STATE-004 | An inefficient definition written by the operator can be slow within those bounds. |
| T-33 | Enumeration and polling floods of `/api/v1/states` | ADV-1 | Identical 404s for missing, protected and switched-off states (also for tokens without a matching `state` grant), a 2 req/s per-IP bucket on top of the listener's, bans for bad tokens, in-memory reads, no names in metric labels | PL-STATE-007, PL-STATE-008 | Names of public states are guessable; their values are public by design. |
| T-34 | A CDN caches a state and serves it to the wrong reader | ADV-1 | `Cache-Control`, `CDN-Cache-Control` and `Cloudflare-CDN-Cache-Control` `no-store`, `Vary: Authorization` | PL-STATE-008 | A Cloudflare rule that overrides origin headers ("cache everything" with an edge TTL) would still cache; the operator guide says so. |
| T-35 | State and window cost: many states, a flood of events or keys inflates memory, tick load, backfill I/O or the cover | ADV-3 (publish token) or a mistaken definition | `PULSE_STATES_MAX` (4096 by default) and `PULSE_STATES_MAX_WINDOWS` (1 024 by default) with a documented worst case (~92 MiB), 4 windows and 8 filters per state, fixed 60 buckets per window regardless of rate, 256-key cap with eviction, ticks only at boundaries where buckets expire, a 256-subject cover cap, one catch-up at a time capped at 200 000 messages / 60 s, memory, lag and tick-latency metrics | PL-STATE-003, PL-STATE-014..016, PL-STATE-018 | A flood can saturate a `distinct` (lower bound, flagged) or skew a count the attacker can publish to anyway (T-31); raising the limits without a memory budget can exhaust pulsed's memory. |
| T-36 | Leaked never-expiring HTTP token with `state` grants reads protected states forever | ADV-3 | Only narrow `state` grants qualify (a literal name, or a pattern without `>` of at least 2 tokens with a literal first token), no `subscribe` or `request`, publish rule unchanged (ADR-0042, ADR-0043); 404 for names outside the grants, revocation, 401 → ban, optional source CIDRs, last use time and address, audit | PL-ING-001, PL-STATE-007 | The holder reads the named states (with a pattern such as `car.*`, also states created later under that prefix) until the operator revokes the token. |
| T-37 | Protected state values disclosed through change events in `EVENTS` | ADV-3 (a client or token whose `subscribe` grants cover `evt.pulse.state.changed.…`, e.g. `evt.>`) | Per-state `change_events` switch (off keeps the value out of `EVENTS`), editor warning on protected states that publish, change subjects carry the name so subscribe grants can be narrowed, events contain only the mapped value, never the source payload; backups are encrypted (T-14) | PL-STATE-017 | With the default (on), every reader of `evt.>` sees every state's value: the `state` grant protects only the HTTP read path. |
| T-38 | Forged state-change events, feedback loops or `EVENTS` growth from change events | ADV-3 | `evt.pulse.state.>` reserved for pulsed: fixed publish deny for every client, 403 on HTTP publish, refused as a grant, hook or state filter subject; the engine skips those subjects; at most one change event per state per second (coalesced), `Nats-Msg-Id` de-duplication, retention horizon and stream-usage alerts | PL-STATE-017, PL-BUS-001 | At the worst case (every state changing every second) change events can push old history out of `EVENTS` sooner; the disk forecast shows it. |

## 4. Out of scope

Host compromise as root, Cloudflare compromise, NATS server vulnerabilities (tracked via releases), physical access.
