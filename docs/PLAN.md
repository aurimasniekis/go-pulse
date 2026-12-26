# Pulse — Implementation Plan

> **Status:** design reference and requirement status. The product contract is `docs/GOAL.md`; when the two disagree,
> GOAL.md wins. Fix this plan and record the change in DECISIONS.md.
> Decisions: `docs/DECISIONS.md` · Threats: `docs/THREAT_MODEL.md` · Tests: `docs/TEST_STRATEGY.md`.
> Status lives in §5 (milestones) and §6 (acceptance checklist). Keep both current. Changes are listed in `CHANGELOG.md`;
> the build-time milestone plans and progress log are in git history (ADR-0039).

Contents: 1 Summary · 2 Architecture · 3 Data model · 4 Key flows · 5 Milestone status · 6 Acceptance checklist · 7 Risks

---

## 1. Summary and assumptions

Pulse is a NATS 2.15 JetStream server plus `pulsed`, a single Go binary that bootstraps NATS (operator mode), serves the
public HTTP edge and the loopback admin dashboard, computes rollups, enforces bans, runs webhooks, backups and alerts. Events
live in JetStream. pulsed's own state lives in SQLite (ADR-0024).

| # | Assumption | Consequence if false |
|---|---|---|
| A-1 | One VPS: 2 vCPU, 2 GB RAM, 50–100 GB disk, Debian 13. | Re-measure sizing (SIZING.md). |
| A-2 | Event volume ≤ ~1M events/day, ≤ 50k distinct subjects. | Rollup dimensions and subject index caps need revisiting. |
| A-3 | Cloudflare free plan in front of `events.example.com`. | More WAF and rate-limit rules become possible (R-03). |
| A-4 | Go 1.27.5 (ADR-0019), Node 24.22, pnpm 10. | Pin bumps go through CI. |
| A-5 | Operators reach the dashboard through `ssh -L 8080:127.0.0.1:8080` or, when enabled, behind Cloudflare with sign-in (ADR-0038). | n/a |

## 2. Architecture

### 2.1 Components and processes (compose project `/srv/pulse`)

| service | command | network / ports | mem_limit |
|---|---|---|---|
| `init` | `pulsed init` (one-shot) | none | 128m |
| `nats` | `nats-server -c /data/nats/nats.conf` | bridge `pulse`; `4222` public; 8222 monitor and 8080 websocket internal | 900m (`GOMEMLIMIT` 600MiB) |
| `pulsed` | `pulsed serve` | `443→8443` public, `127.0.0.1:8080` admin, `127.0.0.1:9464` metrics/health/internal | 448m (300MiB) |
| `banagent` | `pulsed banagent` | host network, `NET_ADMIN`, polls `127.0.0.1:9464/internal/v1/bans` | 48m |
| `alloy` | (deployment repo) | host network, `127.0.0.1:12345` | 192m |

Start order: `init` (completed) → `nats` (healthy) → `pulsed` (healthy) → `banagent`.

### 2.2 Volumes and files

```
/data/pulsed            (pulsed volume, 0700, uid 65532)
  keys.enc              sealed key set (ADR-0017)
  pulse.db[-wal,-shm]   SQLite state (ADR-0024)
  pulsed.lock           flock
  banagent/token        bearer token for the loopback ban endpoint (0600); banagent mounts only this subpath
  tls/ca.crt            internal CA certificate (public)
  (internal user JWTs are minted in memory at start from keys.enc; no internal creds files on disk)
  acme/                 lego account + issued certs
/data/nats              (shared with nats, read-only for nats except jwt/ and js/)
  nats.conf  operator.jwt  tls/server.crt  tls/server.key  jwt/ (resolver dir)  js/ (JetStream store)
/run/secrets/pulse_master_key          compose secret, never on a volume
/run/secrets/cf_origin.{crt,key}, aop_ca.crt, cf_dns_token, s3_*, telegram_*, discord_*  (optional per feature)
```

### 2.3 Go packages

| Package | Responsibility |
|---|---|
| `internal/app` | Wiring for `serve`, version vars, lifecycle (start order, graceful shutdown). |
| `internal/config` | `PULSE_*` env + `*_FILE` secrets, profiles, validation (prod refusals). |
| `internal/logging` | slog JSON setup, redaction helpers. |
| `internal/secretbox` | Sealed key store (XChaCha20-Poly1305 + HKDF), atomic writes. |
| `internal/natsauth` | nkeys/JWT minting, grants → permissions, revocation, `.creds` rendering. |
| `internal/natsconf` | `nats.conf` rendering. |
| `internal/bootstrap` | `pulsed init`: keys, operator JWT, conf, bootstrap cert, internal creds, banagent token. |
| `internal/natsconn` | SYS and APP connections with TLS + creds, reconnect, status. |
| `internal/sysapi` | `$SYS.REQ.*` (VARZ, JSZ, CONNZ, CLAIMS.UPDATE/LOOKUP, RELOAD, KICK), advisories. |
| `internal/store` | SQLite: open, pragmas, flock, migrations, typed repositories, pruning. |
| `internal/streams` | EVENTS ensure, user stream and consumer management. |
| `internal/query`, `internal/tail` | Explorer engine and live tail sessions. |
| `internal/rollup` | Headers-only counting, flush to SQLite, subject index, forecast. |
| `internal/ingest`, `internal/hooks`, `internal/outbound`, `internal/netguard` | Token API, inbound hooks, outbound dispatcher, SSRF-safe dialer. |
| `internal/ban`, `internal/banagent` | Detector, store, CF list sync; nft reconciler. |
| `internal/certs`, `internal/edge` | Origin cert reload, AOP, ACME; listeners, real IP, middleware, ws proxy. |
| `internal/auth` | Admin `Authenticator` seam (`none`, `oidc` stub). |
| `internal/api` | Huma APIs (public + admin), SSE helpers. |
| `internal/audit`, `internal/alerts`, `internal/notify` | Audit log, alert rules, Telegram/Discord. |
| `internal/backup`, `internal/metrics`, `internal/ui` | Backups/restore; Prometheus; embedded UI. |
| `internal/testutil/natstest` | Embedded nats-server booted from the generated `nats.conf`. |
| `pkg/pulse`, `pkg/pulse/envelope` | Go SDK and the shared envelope. |

### 2.4 Listeners

| Listener | Default | Routes | Auth |
|---|---|---|---|
| public | `:8443` (TLS + AOP in prod; plain allowed in dev) | `/api/v1/*`, `/hooks/*`, `/ws`, `/healthz` | HTTP tokens, hook verifiers, NATS JWT over ws |
| admin | `0.0.0.0:8080` in-container, published `127.0.0.1:8080` | UI, `/api/admin/v1/*` | `Authenticator` (`none`) |
| metrics | `0.0.0.0:9464` in-container, published `127.0.0.1:9464` | `/metrics`, `/healthz`, `/readyz`, `/internal/v1/bans` | none / bearer for `/internal` |

### 2.5 Trust boundaries

See GOAL.md §4.3 and THREAT_MODEL.md.

## 3. Data model

### 3.1 NATS

| Object | Account | Notes |
|---|---|---|
| `EVENTS` stream | APP | `evt.>`, ADR-0003. |
| user streams | APP | created in the dashboard, no overlap with `evt.>`/`_sys.>`. |
| `blobs` Object Store | APP | large payloads (PL-BUS-004). |
| `_sys.alert.<rule>` | APP | core publish of alert events (not stored in a stream by default). |
| internal users | SYS: `pulsed-sys`; APP: `pulsed-app` | creds minted by init. |

### 3.2 SQLite schema (migration 0001+; see `internal/store/migrations`)

`meta`, `clients`, `client_grants`, `http_tokens`, `hooks_in`, `hooks_out`, `deliveries`, `bans`, `ban_offences`,
`ban_allowlist`, `audit`, `alert_rules`, `alert_events`, `notifiers`, `settings`, `rollup_1m`, `rollup_1h`, `rollup_1d`,
`rollup_checkpoints`, `subjects`, `backups`. Grants are stored as JSON arrays on their owner (clients, tokens) for simplicity.

## 4. Key flows

### 4.1 Bootstrap (`pulsed init`, idempotent)
1. Load master key. 2. Load or create `keys.enc` (operator, operator signing key, SYS/APP + signing keys, internal user keys,
internal CA, ACME account key). 3. Write `operator.jwt`, render `nats.conf` (SYS preloaded). 4. Issue the bootstrap leaf for 4222
if missing or expiring within 30 days (or keep the ACME cert). 5. Mint internal creds and `banagent.token` if missing.

### 4.2 `pulsed serve` start
Config → flock → SQLite (quick_check, migrate) → keys → connect SYS → push APP account JWT if missing/stale → connect APP →
ensure EVENTS and `blobs` → start rollups, outbound, bans, ACME, backups, alerts → listeners → ready.

### 4.3 Client lifecycle (ADR-0025)
Create: generate a per-client scoped signing key in APP whose scope template carries the client's permissions, generate the user
key, sign a permission-less user JWT with the scoped key, discard the scoped key's seed, push the APP account JWT, return `.creds`
once. Edit grants: rewrite the scope template in the APP JWT and push (no new creds). Rotate: new scoped key + user key, remove the
old scoped key. Revoke: remove the scoped key, add the user key to `revocations`, push, KICK connections.

### 4.4 Rollups
Ordered `HeadersOnly` consumer from checkpoint+1 → in-memory minute buckets → flush every 10 s in one transaction → RAM cache.

## 5. Milestone status

Status values: `planned`, `in-progress`, `implemented`, `tested`, `externally-verified`, `blocked`.

| M | Title | Status | Commit |
|---|---|---|---|
| M0 | Skeleton | tested | 0e5611e |
| M1 | Identity, NATS bootstrap, SQLite | tested | 02717c1 |
| M2 | Envelope, EVENTS, Go SDK, CLI | tested (spike pending user run) | 1e417c0 |
| M3 | API and query engine | tested | 9e15025 |
| M4 | UI core | tested | 4d21daf |
| M5 | Rollups | tested | 07f01fd |
| M6 | Clients and ingress | tested | 2378428 |
| M7 | Webhooks | tested | 26c5b2f |
| M8 | Security and edge TLS | tested (VM/Cloudflare pending) | bb92060 |
| M9 | ACME | tested against pebble (Let's Encrypt/Cloudflare pending) | 3155b52 |
| M10 | Observability | tested (live Telegram/Discord pending) | fc24724 |
| M11 | Backups | tested; gate PL-BAK-007 passed (production S3 pending) | 20db4e6 |
| M12 | Remaining UI | tested | 281a9ba |
| M13 | Python and TS SDKs | tested | e0ee09d |
| M14 | Ansible (events-wan-lt) | tested locally in a Debian 13 container; VM pending | n/a (no commits in that repo) |
| M15 | Terraform + deploy (events-wan-lt) | module tested with mocks; deploy prepared, waits for a release and the VPS | n/a |
| M16 | Dashboard users and SSO | tested (live IdP and Cloudflare-fronted dashboard pending) | see git log |
| M17 | States (v0.1.9; `docs/design/states.md`, ADR-0043, tasks S1–S12) | shipped in v0.1.9: design, ADR and contract (S1); expression sandbox (S2), store (S3), engine with windows and decay ticks (S4, S4W), backfill (S5), read API with `state` grants (S6), admin API and dashboard; tested in CI, not yet verified on a live deployment | — |
| M18 | MCP server 1/2 (v0.2.0; ADR-0049): transport, bearer and OAuth auth, consent, apps page, four read tools | implemented and tested (internal/oauth, internal/api TestMCP*, web vitest); live ChatGPT/Claude connection pending | see git log |
| M19 | MCP server 2/2 (v0.2.0; ADR-0050): twelve tools, three resources, `events:publish`, review follow-ups for the OAuth server | implemented and tested (internal/api TestMCP*, internal/oauth, web vitest); live ChatGPT/Claude connection pending | see git log |

## 6. Acceptance checklist (mapped to requirement IDs)

A box is checked only when the requirement meets the definition of done (GOAL.md §7). Append the evidence after the line,
e.g. `— ✅ tested @ abc1234 (internal/natsauth/perm_test.go)`. Evidence codes: U unit · I integration (embedded NATS) ·
E browser E2E · C CI/static check · S spike/perf · R restore drill · X external verification (VM, Cloudflare, real providers) · D docs.


#### PL-BUS — Streams and subjects

- [ ] `PL-BUS-001` EVENTS stream — M2 — ◐ tested: internal/streams TestEnsureEvents (config, drift correction, grow, shrink refused/confirmed); the confirmation path is not wired into `pulsed serve` or the dashboard (R-06)
- [x] `PL-BUS-002` Subject grammar — M2 — ✅ tested: pkg/pulse/envelope conformance subjects; SDK TestDeduplicationAndValidation
- [x] `PL-BUS-003` Raw publishes accepted — M2 — ✅ tested: pkg/pulse TestRawPublishIsUntyped; envelope decode vector
- [x] `PL-BUS-004` Payload size — M2 — ✅ tested: pkg/pulse TestBlobs (3.2 MB via Object Store, checksum, no access without grant)
- [x] `PL-BUS-005` Extra streams — M4 — ✅ tested: internal/api TestStreamsCRUD; e2e streams create/delete and overlap rejection
- [x] `PL-BUS-006` Consumers — M4 — ✅ tested: internal/api TestStreamsCRUD (list/delete consumer); UI consumers table
- [x] `PL-BUS-007` Replay by time — M2 — ✅ tested: pkg/pulse TestPublishReplaySince; cmd/pulse TestCLIPubSubFlow
- [x] `PL-BUS-008` Internal state isolation — M1 — ✅ tested: state in SQLite (internal/store), nothing internal stored in NATS
- [ ] `PL-BUS-009` Subject cardinality guidance — M2 — ◐ provisional guideline in docs/SIZING.md; to be confirmed by the spike
- [x] `PL-BUS-010` Deleting events — v0.2.3 — ✅ tested: internal/rollup TestPurgeMatchesRebuild, TestPurgeRemovesEmptySubjects, TestPurgeUncountedEvents, TestPurgeCrashRecovery, TestPurgeBusyAndPreview; internal/api TestDeleteEvents; dashboard web DeleteEventsModal.test.tsx, e2e delete-events.spec.ts (shipped in 0.2.3, #74)

#### PL-ENV — Envelope

- [x] `PL-ENV-001` Headers — M2 — ✅ tested: pkg/pulse/envelope conformance encode/decode
- [x] `PL-ENV-002` Shared encoder — M13 — ✅ tested: pkg/pulse/envelope is the single Go encoder; Python and TS pass the same vectors (make sdk-test)
- [x] `PL-ENV-003` Idempotency — M2 — ✅ tested: pkg/pulse TestDeduplicationAndValidation
- [x] `PL-ENV-004` Blob references — M2 — ✅ tested: envelope blob vector; pkg/pulse TestBlobs
- [x] `PL-ENV-005` Documentation — M2 — ✅ documented: docs/ENVELOPE.md

#### PL-KEY — Key management and bootstrap

- [x] `PL-KEY-001` Sealed key store — M1 — ✅ tested: internal/secretbox (round trip, tamper, wrong key), internal/bootstrap keyset
- [x] `PL-KEY-002` Master key handling — M1 — ✅ tested: internal/config (prod file-only, missing key), bootstrap TestInitWrongMasterKeyFailsClosed
- [x] `PL-KEY-003` Idempotent init — M1 — ✅ tested: internal/bootstrap TestInitIdempotent; dev stack `docker compose run init` → "nothing to do"
- [x] `PL-KEY-004` Bootstrap artifacts — M1 — ✅ tested: internal/bootstrap TestInitIdempotent (conf, modes, banagent token), TestBootstrapLeafRenewal
- [x] `PL-KEY-005` Account sync — M1 — ✅ tested: internal/app TestStartReadyShutdown, internal/clients TestAccountsPersistOverRestart
- [x] `PL-KEY-006` Signing keys — M1 — ✅ tested: operator JWT has strict signing key usage; every integration test connects through signing-key-signed accounts/users
- [x] `PL-KEY-007` Key export — M1 — ✅ tested: cmd/pulsed TestInitAndKeysExport (confirmation flag, audit record)

#### PL-AUTH — Tool client identity

- [x] `PL-AUTH-001` Operator mode — M1 — ✅ tested: internal/clients integration tests (embedded server from generated nats.conf)
- [x] `PL-AUTH-002` Client records — M6 — ✅ tested: internal/clients; internal/api TestClientsAndAuditAPI
- [x] `PL-AUTH-003` Least privilege — M2 — ✅ tested: natsauth TestPermissionsNoGrants (sentinel); clients TestCredsConnectAndLeastPrivilege
- [x] `PL-AUTH-004` Credentials once — M6 — ✅ tested: creds returned once by create/rotate (internal/api); seed never stored (clients table has keys only); e2e show-once modal
- [x] `PL-AUTH-005` Grants to permissions — M2 — ✅ tested: natsauth TestPermissionsByAction; pkg/pulse durable/ordered/blobs with real permissions. Reply grants limited to requester inboxes (ADR-0044): natsauth TestReplyGrantTargets, TestOverlaps, TestPermissionsNeverSetResponsePermissions, TestGeneratedJWTsCarryNoResponsePermissions; clients TestResponsesReachRequesterInboxes; api TestIngest (bridge to a client responder)
- [x] `PL-AUTH-006` Explicit denies — M2 — ✅ tested: natsauth TestPermissionsNoGrants; clients least-privilege violations ($JS stream delete, $KV)
- [x] `PL-AUTH-007` Revocation — M6 — ✅ tested: internal/clients TestRevokeDisconnects (< 5 s); API + e2e revoke
- [x] `PL-AUTH-008` Rotation — M6 — ✅ tested: internal/clients TestRotate; API + e2e rotate
- [x] `PL-AUTH-009` Grant edits — M6 — ✅ tested: internal/clients TestGrantEditReconnectsConnectedClient; API version conflict 409; e2e grants edit
- [x] `PL-AUTH-010` Connection view — M6 — ✅ implemented + tested: /clients/{id}/connections (CONNZ by user key), list connection counts; UI table (populated path covered by internal/clients Connections test)
- [x] `PL-AUTH-011` Snippets — M6 — ✅ tested: web/src/lib/snippets.test.ts; e2e creds modal shows snippets
- [x] `PL-AUTH-012` Expiry warnings — M6/M10 — ✅ tested: expires_soon flag in API/UI; `client_expiry` rule (internal/alerts TestClientExpiryAndPrune) fires and publishes `_sys.alert.client_expiry`

#### PL-ADM — Dashboard access

- [x] `PL-ADM-001` Admin listeners — M3/M16 — ✅ tested: internal/api TestUIAndPublic, TestPublicDashboardRouting (own and shared dashboard host)
- [x] `PL-ADM-002` ~~Authenticator seam~~ — withdrawn by ADR-0038 (replaced by PL-USR)
- [x] `PL-ADM-003` Refuse unsafe exposure — M16 — ✅ tested: internal/config TestProdRefusals (non-loopback admin listener, removed PULSE_AUTH_MODE, reauth window, http dashboard URL), TestDashboardSignInSettings
- [x] `PL-ADM-004` Browser hardening — M16 — ✅ tested: internal/api TestAdminGuards (headers, Host allowlist, session CSRF token, cross-site Origin refused), TestPersonalAccessTokens (cross-site login refused)
- [x] `PL-ADM-005` ~~Future OIDC contract~~ — withdrawn by ADR-0038 (implemented as PL-USR-008..010)

#### PL-USR — Dashboard users and sign-in (ADR-0038)

- [x] `PL-USR-001` Bootstrap — M16 — ✅ tested: internal/users TestBootstrapAndMandatoryMFA; cmd/pulsed TestAdminBootstrap (while pulsed holds the lock, refused once an admin exists)
- [x] `PL-USR-002` Local passwords — M16 — ✅ tested: internal/users TestPasswordHashing, TestInvitationsAndResets (minimum length)
- [x] `PL-USR-003` Roles — M16 — ✅ tested: internal/api TestEveryOperationHasARule, TestRolesThroughTheAPI; internal/users TestRolesAndLastAdmin
- [x] `PL-USR-004` Sessions — M16 — ✅ tested: internal/users TestSessions (idle, absolute, listener binding, CSRF, rotation)
- [x] `PL-USR-005` Sign-in hardening — M16 — ✅ tested: internal/users TestLoginFailuresAndThrottle; internal/api TestPublicDashboardRouting (failed public sign-in feeds bans)
- [x] `PL-USR-006` TOTP — M16 — ✅ tested: internal/users TestTOTPVectors (RFC 6238), TestBootstrapAndMandatoryMFA (enrollment, no reuse, recovery codes single use)
- [x] `PL-USR-007` Recovery — M16 — ✅ tested: internal/users TestInvitationsAndResets, TestBreakGlass
- [ ] `PL-USR-008` OIDC — M16 — ◐ tested against an in-process IdP (internal/oidc TestLoginPreprovisioned, TestStateSafety, TestIDTokenValidation, TestJWKSRotation, TestProviderSafety); no live provider yet
- [x] `PL-USR-009` Provisioning and mapping — M16 — ✅ tested: internal/oidc TestJITAndRoleSync, TestNoEmailMerge, TestSyncKeepsLastAdmin, TestLinkInvite
- [x] `PL-USR-010` Step-up and SSO-only — M16 — ✅ tested: internal/oidc TestStepUp, TestSSOOnly; internal/users TestSessions (reauth window)
- [ ] `PL-USR-011` Public dashboard — M16 — ◐ tested: internal/api TestPublicDashboardRouting; Cloudflare and AOP in front not externally verified (events-wan-lt D-014)
- [x] `PL-USR-012` Personal access tokens — M16 — ✅ tested: internal/users TestPersonalAccessTokens; internal/api TestPersonalAccessTokens (loopback, no CSRF needed; public host only when enabled and from the token's networks); internal/users TestPATNetworks

#### PL-EDGE — Public listener and TLS

- [x] `PL-EDGE-001` Public routes only — M3 — ✅ tested: internal/api TestUIAndPublic (route allowlist)
- [x] `PL-EDGE-002` Origin certificate — M8 — ✅ tested: internal/edge TestCertReloader (mtime reload, broken pair keeps the old one); app TLS test
- [x] `PL-EDGE-003` Authenticated Origin Pulls — M8 — ✅ tested: internal/edge TestAuthenticatedOriginPulls (no cert / foreign CA rejected), internal/app TestPublicTLSWithAOPAndAuthErrors; real Cloudflare pending (X)
- [x] `PL-EDGE-004` Real client IP — M8 — ✅ tested: internal/edge TestRealIP (CF peer + verified mTLS only)
- [x] `PL-EDGE-005` WebSocket proxy — M8 — ✅ tested: internal/edge TestWSProxyRewritesForwardedFor; internal/api TestWebSocketProxy (NATS client over /ws)
- [x] `PL-EDGE-006` Raw NATS TLS — M9 — ◐ tested against pebble: internal/acme TestPebbleObtainInstallReload (`make test-acme`: DNS-01 obtain, nats.conf re-render, RELOAD of a real nats-server, served serial for the raw host, internal leaf still served for SNI `nats`, no re-issue when fresh, renewal), TestDue (30 d / lifetime-third window), internal/bootstrap TestACMEPairListedFirst, internal/config TestACME (prod refuses challtestsrv), internal/api TestCertificates; Let's Encrypt + Cloudflare DNS pending (X, M15)
- [x] `PL-EDGE-007` Bootstrap TLS — M1 — ✅ tested: internal/bootstrap TestBootstrapLeafRenewal; internal/clients TestReloadServesNewCert
- [x] `PL-EDGE-008` Cloudflare ranges — M8 — ✅ tested: embedded ranges, FetchCloudflare validation (internal/edge); daily refresh loop wired
- [x] `PL-EDGE-009` Timeouts and limits — M3 — ✅ tested: timeouts, body limits, per-IP token bucket on the real client IP (internal/api)
- [x] `PL-EDGE-010` Dev mode — M3 — ✅ tested: prod refuses plain HTTP and missing AOP (internal/config); dev plain HTTP works

#### PL-BAN — Automatic bans

- [x] `PL-BAN-001` Detection sources — M8 — ✅ tested: AUTH.ERR → detector (internal/app), HTTP 401 → ban (internal/api), webhook failures hook (internal/hooks)
- [x] `PL-BAN-002` Sliding windows — M8 — ✅ tested: internal/ban TestThresholdWindowAndGrouping
- [x] `PL-BAN-003` Escalation — M8 — ✅ tested: internal/ban TestEscalationAndCap (×4, 30-day cap, reset after memory)
- [x] `PL-BAN-004` Never-ban list — M8 — ✅ tested: internal/ban TestNeverBan (loopback, private, Docker, ULA, Cloudflare, config); allowlist in TestManualAllowlistAndPersistence
- [x] `PL-BAN-005` Storage — M8 — ✅ tested: SQLite persistence across restart, manual ban/lift audited (internal/ban, internal/api)
- [x] `PL-BAN-006` HTTP enforcement — M8 — ✅ tested: internal/ban TestMiddlewareAndFeed; internal/api TestSecurityAPIAndEnforcement
- [ ] `PL-BAN-007` nftables enforcement — M8/M14 — ◐ tested: banagent unit tests + real nftables in a privileged container (make test-nft); end to end in the events-wan-lt converge test (Debian 13 container: manual ban → nft set within seconds, lift removes it; found that banagent needs root with only NET_ADMIN/DAC_READ_SEARCH, and that Debian's nftables unit flushes everything on stop); VM pending
- [x] `PL-BAN-008` Cloudflare list (optional) — M8 — ✅ tested: internal/ban TestCloudflareReconcile (fake API: add/remove managed items, unmanaged untouched, idempotent); real Cloudflare pending (X)
- [x] `PL-BAN-009` Security page — M8 — ✅ tested: e2e security.spec.ts (failures, ban, lift, never-ban error, allowlist)

#### PL-ING — HTTP ingress

- [ ] `PL-ING-001` HTTP tokens — M6 — ✅ tested: internal/tokens TestLifecycle/TestExpiryAndValidation (hash, prefix, CIDR, expiry, revoke); never-expiring narrow publish-only tokens (ADR-0042): internal/tokens TestNeverExpires/TestNeverExpiresScope, internal/api TestNeverExpiringToken, internal/store TestMigrationNullableTokenExpiry ; dashboard form (web/src/lib/tokens.test.ts, e2e access.spec.ts) and website docs done ; narrow `state` grants on never-expiring tokens (ADR-0043, PL-STATE-007) implemented and tested (S6): internal/tokens TestNeverExpiresStateScope (every ADR-0042 case in TestNeverExpiresScope unchanged), internal/api TestNeverExpiringStateToken, web/src/lib/tokens.test.ts ; ◐ the token form offering `state` grants (S8) and the website docs (S9) pending
- [x] `PL-ING-002` Publish — M6 — ✅ tested: internal/api TestIngest (envelope headers, idempotency); e2e publish with issued token
- [x] `PL-ING-003` Batch publish — M6 — ✅ tested: internal/api TestIngest batch (payload kinds, all-or-nothing authorization)
- [x] `PL-ING-004` Request bridge — M6 — ✅ tested: internal/api TestIngest request bridge (reply, 503, 403)
- [x] `PL-ING-005` HTTP replay — M6 — ✅ tested: internal/api TestIngest replay (paged, grant subset)
- [x] `PL-ING-006` SSE tail — M6 — ✅ tested: internal/api TestPublicTailAuth (401/403 before stream, event delivery)
- [x] `PL-ING-007` Authorization — M6 — ✅ tested: internal/api TestIngest/TestTokenCIDR (401 + WWW-Authenticate + auth-failure hook, 403) ; state read exception (S6): internal/api TestStateReadMatrix, TestStateReadBans
- [x] `PL-ING-008` Audit — M6 — ✅ tested: token create/revoke audited (internal/tokens), audit API

#### PL-HOOK — Webhooks

- [x] `PL-HOOK-001` Named inbound hooks — M7 — ✅ tested: internal/hooks TestGitHubDeliveryPublishesEvent, TestStripeAndSecretHooks; internal/api TestWebhooksAPI; e2e inbound
- [x] `PL-HOOK-002` Verifiers — M7 — ✅ tested: internal/hooks verify tests (all four verifiers)
- [ ] `PL-HOOK-003` Verifier tests — M7 — ◐ tested: GitHub doc vector (internal/hooks TestGitHubDocVector); Stripe uses documented-scheme vectors (no published fixed vector, ADR-0030); live deliveries not externally verified
- [x] `PL-HOOK-004` Failure handling — M7 — ✅ tested: 401 without detail, failure hook called, Stripe/HMAC tolerance enforced
- [x] `PL-HOOK-005` Outbound hooks — M7 — ✅ tested: internal/outbound TestDeliveryOrderSignatureAndRetry (in order, one in flight)
- [x] `PL-HOOK-006` Retries — M7 — ✅ tested: retry then success; TestDeadLetterThenNext (dead letter, next event proceeds); default schedule asserted
- [x] `PL-HOOK-007` Signing — M7 — ✅ tested: signature recomputed by the receiver in TestDeliveryOrderSignatureAndRetry
- [x] `PL-HOOK-008` SSRF guard — M7 — ✅ tested: internal/netguard (blocklist, dial-time check, allowlist); internal/outbound TestSSRFGuard
- [x] `PL-HOOK-009` Delivery log — M7 — ✅ tested: delivery log entries, excerpts, manual retry (outbound + API); 30-day prune implemented
- [x] `PL-HOOK-010` Pause/resume — M7 — ✅ tested: internal/outbound TestPauseResumeKeepsPosition; e2e pause

#### PL-API — API

- [x] `PL-API-001` Huma v2 on net/http — M3 — ✅ tested: internal/api (Huma v2 on net/http)
- [x] `PL-API-002` Spec export — M3 — ✅ tested: `pulsed openapi`, `make api`, CI drift check (api/, web/src/api)
- [x] `PL-API-003` Errors — M3 — ✅ tested: problem details in internal/api tests; internalErr hides internals
- [x] `PL-API-004` Live data — M3 — ✅ tested: internal/api TestTailSSE (events, resume, keepalive design)
- [x] `PL-API-005` Versioning — M3 — ✅ implemented: /api/v1 and /api/admin/v1 prefixes

#### PL-EXP — Explorer and tail

- [x] `PL-EXP-001` Forward reads — M3 — ✅ tested: internal/query TestQueries (forward single filter via GetBatch)
- [x] `PL-EXP-002` Multi-filter reads — M3 — ✅ tested: internal/query TestQueries (two-subject cases use an ordered consumer)
- [x] `PL-EXP-003` Newest first — M3 — ✅ tested: internal/query TestQueries backward + TestBackwardEndsAt
- [x] `PL-EXP-004` Opaque cursor — M3 — ✅ tested: internal/query TestCursorTampering; internal/api mismatched cursor → 400
- [x] `PL-EXP-005` Server-side filters — M3 — ✅ tested: internal/query TestQueries (type, untyped, header, contains, json path)
- [x] `PL-EXP-006` Budgets — M3 — ✅ tested: internal/query TestBudgetPartialAndResume, TestConcurrencyLimit
- [x] `PL-EXP-007` Live tail — M3 — ✅ tested: internal/api TestTailSSE (session cap, resume); rate-limit notices implemented, not load-tested
- [x] `PL-EXP-008` Message view — M4 — ✅ tested: PayloadView vitest (JSON/text/hex); EventDrawer with copyable `pulse sub … --seq`; e2e explorer render

#### PL-ROLL — Rollups

- [x] `PL-ROLL-001` Headers-only counting — M5 — ✅ tested: internal/rollup TestCountsExactlyOnceAcrossRestart (headers-only, checkpoint resume)
- [x] `PL-ROLL-002` Dimensions — M5 — ✅ tested: internal/rollup (totals, p1–p4 per resolution, types incl. untyped)
- [x] `PL-ROLL-003` Storage — M5 — ✅ tested: internal/rollup restart + TestCrashLosesNothingAndCountsOnce; minute cache
- [x] `PL-ROLL-004` Subject index — M5 — ✅ tested: internal/rollup TestSubjectCapAndTree (cap + overflow), TestSampleKeysAndPrune (JSON keys)
- [x] `PL-ROLL-005` Forecast — M5 — ✅ tested: internal/rollup TestComputeForecast; Overview forecast card (horizon shown after ≥ 1 day)
- [x] `PL-ROLL-006` Overview — M5 — ✅ tested: internal/api TestRollupEndpoints; e2e overview with seeded data
- [x] `PL-ROLL-007` Subject tree — M5 — ✅ tested: internal/rollup TestSubjectCapAndTree; e2e subject tree expand + detail

#### PL-OBS — Observability

- [x] `PL-OBS-001` Logs — M1 — ✅ reviewed: slog JSON; log calls checked for secret fields (NATS URLs redacted, notifier URLs stripped); fixed outbound delivery errors embedding the destination URL (internal/outbound TestDeliveryErrorsDoNotLeakTheURL)
- [x] `PL-OBS-002` Metrics — M10 — ✅ tested: internal/app TestStartReadyShutdown scrapes /metrics (pulsed counters, NATS/JetStream/stream gauges, Go runtime); internal/metrics TestRoute (bounded labels); Alloy scrape of the dev stack reports `up`
- [x] `PL-OBS-003` Health — M1 — ✅ tested: internal/app TestStartReadyShutdown (/healthz, /readyz); dev stack container health
- [x] `PL-OBS-004` Alert rules — M10 — ✅ tested: internal/alerts (cert expiry fire/resolve, for_seconds + reminders, disable, no-data keeps state, threshold above/below on completed buckets, validation, client expiry); `backup_stale` reports no data until M11; e2e alerts.spec (dead-man rule fires, disable, delete)
- [x] `PL-OBS-005` Alert events — M10 — ✅ tested: internal/alerts TestAlertEventPublished (`_sys.alert.cert_expiry` with envelope headers on the APP account); history in SQLite (TestCertExpiryFiresAndResolves)
- [x] `PL-OBS-006` Notifiers — M10 — ◐ tested against fakes: internal/notify (Telegram/Discord payloads, 429 retry, permanent errors, token never in errors, severity floor, rate limit + suppressed count), test button via API (internal/api TestAlertsAPI); live Telegram/Discord delivery pending (X)
- [x] `PL-OBS-007` System page — M9/M10 — ✅ tested: internal/api TestSystemConnectionsAndRuntime, TestCertificates; e2e smoke (server stats, connections, certificates)
- [x] `PL-OBS-008` Alloy — M10 — ✅ verified locally: alloy v1.20.1 in the dev stack scrapes pulsed (`prometheus.scrape.pulsed` target `up`); reference config `deploy/examples/config.alloy` passes `alloy fmt`; VPS run pending (M14)

#### PL-STATE — States (ADR-0043)

- [ ] `PL-STATE-001` Definitions and naming — M17 — planned (S3)
- [ ] `PL-STATE-002` Storage — M17 — planned (S3)
- [ ] `PL-STATE-003` Engine — M17 — ◐ implemented and tested (S4), not reachable until the APIs (S6, S7): internal/states TestCoverFilters/TestCoverFiltersCap*, TestEngineSemantics, TestEngineCrashReplaysIdentically, TestEngineRestartResumes, TestEngineCheckpointAheadAndBehind, TestEngineReconfiguresOnFilterChange, TestEngineCrashAroundTTLAndReset, TestEngineWaitsWhileLagging, TestEngineStops, TestEngineStopsWithNATSDownAndQueuedChangeEvents, TestEngineFailedResetIsRolledBack, TestEngineInitialChangeAppliedAtStart, TestEngineSweepWaitsForUndeliveredEvent, TestEngineReadsUseEngineTimeWhileLagging, TestEngineNoLeaks ; ticks (S4W): TestEngineCrashBeforeTickCommit, TestEngineWindowRestartCatchUp, TestEngineDecayWithBusyUnrelatedSubjects
- [ ] `PL-STATE-004` Expression sandbox — M17 — planned (S2)
- [ ] `PL-STATE-005` Backfill — M17 — ◐ implemented and tested (S5), not reachable until the admin API (S7): internal/states TestBackfillLast (newest per subject, stored metadata), TestBackfillNone, TestBackfillLastTTL, TestBackfillSubjectCap, TestBackfillAdmin, TestBackfillLastExactlyOnce, TestBackfillReplayCounter, TestBackfillReplayExactlyOnce (hand-over under concurrent publishes), TestBackfillCrashResumes (persistent request), TestBackfillRequests, TestEngineCheckpointAheadAndBehind ; internal/store TestMigrationStateBackfills
- [ ] `PL-STATE-006` TTL — M17 — ◐ implemented and tested (S4): internal/states TestEngineTTL (read on the fly, sweeper), TestEngineTTLWithBusyUnrelatedSubjects ; reads (S6) apply the expiry on the fly through Lookup
- [ ] `PL-STATE-007` Protected read — M17 — ◐ implemented and tested (S6), not reachable until the admin API can create states (S7): internal/natsauth TestStateGrant (name grammar with wildcards, generator ignores it), internal/clients TestStateGrantRefusedOnClients, internal/tokens TestNeverExpiresStateScope, internal/api TestStateReadMatrix (byte-identical 404s, 401 only for invalid tokens), TestStateReadDocuments, TestNeverExpiringStateToken, internal/app TestStatesPublicRead (engine snapshot), internal/states TestBackfillReadsOldValue
- [ ] `PL-STATE-008` Public read — M17 — ◐ implemented and tested (S6), not reachable until the admin API can create states (S7): internal/api TestStateReadMatrix (switch off and on), TestStateReadETag (headers, 304), TestStateReadRateLimit (2 req/s burst 10, 429), TestStateReadBans (only 401 feeds bans), TestStateReadDocuments (`public_times`), internal/app TestStatesPublicRead
- [ ] `PL-STATE-009` Change notifications — M17 — ◐ published after commit (S4): internal/states TestEngineNotificationsAfterCommit ; the subscribe-only `_sys.state.>` grant (S6): internal/natsauth TestReservedStateNotify, internal/clients TestReservedStateNotifyGrants, internal/tokens TestTokenStateNotifyGrants, internal/api TestReservedStateNotifySubjects
- [ ] `PL-STATE-010` Admin API, permissions, audit — M17 — ◐ implemented and tested (S7): internal/api TestStatesAdminCRUD, TestStatesAdminLimitsAndPublic, TestStatesAdminPublicNeedsReauth, TestStatesAdminPublicSwitchOff, TestStatesAdminResetWhileBackfilling (409), TestStatesAdminCompileLimits (422: program budget, regex cost, definition budget), TestStatesRoles, TestStatesDryRun, TestStatesDryRunConcurrency (429), TestStatesDryRunReadPartial, TestStatesAdminWindowStatus, TestEveryOperationHasARule ; internal/states TestDefinitionRegexBudget, TestServiceCompiles, TestCompileStopsOnContext, TestDryRun, TestDryRunNoMetric
- [ ] `PL-STATE-011` Dashboard — M17 — planned (S8)
- [ ] `PL-STATE-012` Metrics — M17 — ◐ engine metrics (S4): `pulse_states`, `pulse_state_events_total`, `pulse_state_changes_total`, `pulse_state_eval_errors_total`, `pulse_state_lag_messages`, `pulse_state_change_events_total`, `pulse_state_change_events_coalesced_total` ; windows, ticks and memory (S4W): `pulse_state_ticks_total`, `pulse_state_memory_bytes`, `pulse_state_window_memory_bytes` ; backfill (S5): `pulse_state_backfill_messages_total`, `pulse_state_backfill_seconds`, `pulse_state_backfill_partial_total`, `pulse_state_backfill_failures_total` ; reads (S6): `pulse_state_reads_total{result}` ; admin reads (S7): the dry run counts no `pulse_state_eval_errors_total` (internal/states TestDryRunNoMetric)
- [ ] `PL-STATE-013` Reducers — M17 — ◐ `state` and `trigger == 'event'` (S4): internal/states TestEngineSemantics (clamped counter) ; `trigger == 'tick'` with the reducer guard (S4W): TestWindowExamples (d)
- [ ] `PL-STATE-014` Windows — M17 — ◐ implemented and tested (S4W), not reachable until the APIs (S6, S7): internal/states TestWindowExamples (§4.3 a–d), TestWindowAggregates, TestWindowDistinctOverflow, TestWindowNonFiniteIsAnEvaluationError, TestWindowPartial, TestWindowRestart, TestWindowDefinitionChangeWhilePending, TestEngineWindowCrashReplaysIdentically ; rebuild from the stream (S5): see PL-STATE-016
- [ ] `PL-STATE-015` Decay ticks — M17 — ◐ implemented and tested (S4W): internal/states TestWindowDecayFakeClock (exact boundary, no tick when nothing leaves, clock step back), TestWindowCatchUpTick, TestWindowDisabledStateIsFrozen, TestEngineCrashBeforeTickCommit, TestEngineWindowRestartCatchUp (no tick while lagging, one catch-up tick, equal to a live run), TestEngineDecayWithBusyUnrelatedSubjects ; latency: BenchmarkTickLatency, TestTickLatency in `make test-cost` (1 024 busy windows, p99 < 100 ms, without -race)
- [ ] `PL-STATE-016` Window rebuild — M17 — ◐ implemented and tested (S5): internal/states TestBackfillWindowChangeRebuildsOnlyThatWindow, TestBackfillWindowOnlyChangeExactlyOnce (incl. a crash mid-catch-up), TestBackfillDiscardedHistory, TestBackfillMessageCap, TestBackfillTimeCapFallback, TestBackfillResaveCancels, TestBackfillOneCatchUpAtATime
- [ ] `PL-STATE-017` Change events in EVENTS — M17 — ◐ implemented and tested (S4): internal/states TestEngineNotificationsAfterCommit, TestEngineChangeEventsCoalesced, TestEngineSkipsOwnChangeEvents, TestEngineChangeEventsAfterCrash ; signatures (ADR-0043 amendment): pkg/pulse/statesig TestChangeEventSignature/TestChangeEventSignatureRotation, internal/states TestEngineChangeEventsSignedAcrossKeyRotation, internal/api TestUnverifiedChangeEventsIgnored, internal/bootstrap TestStateSigningKeyUpgrade, internal/app TestStartAddsStateSigningKey, internal/alerts TestStateUnverifiedRule ; reserved subject: internal/natsauth TestReservedStateEvents, internal/clients TestReservedStateEventsDenied/TestReservedStateGrantsRefused/TestReservedLegacyGrantStillPushes, internal/api TestReservedStateSubjects, state filters internal/states TestValidation
- [ ] `PL-STATE-018` Limits — M17 — ◐ window memory at the default limit measured (S4W): internal/states TestWindowMemoryAtDefaultLimits (26.7 MiB at 1 024 windows), estimates in `pulse_state_memory_bytes` and `pulse_state_window_memory_bytes` ; the per-state worst case with expressions at the node cap is open (DECISIONS R-07)
- [ ] `PL-STATE-019` Actions — v0.2.0 — ◐ implemented and tested (ADR-0054): internal/states TestActionValidation, internal/api TestStateActionsAPI, TestStateActionsRoles, TestEveryOperation ; dashboard Actions tab (web/src/lib/stateActions.test.ts, e2e state-actions.spec.ts) ; not yet verified on a live deployment
- [ ] `PL-STATE-020` Action semantics — v0.2.0 — ◐ implemented and tested: internal/states TestActionTriggers, TestActionCooldown, TestActionHeld, TestActionRestart, TestActionCrashExactlyOnce, TestActionBackfillDoesNotFire, TestActionBacklogSkipped
- [ ] `PL-STATE-021` Action delivery — v0.2.0 — ◐ implemented and tested: internal/states TestActionDispatch, TestActionDispatchPausedAndGone, internal/outbound TestDeliverActionSignedAndLogged, TestDeliverActionDeadLetter, TestDeliverActionSSRFGuard, internal/alerts TestRecordStateAlert, internal/api TestStateActionsAPI (end to end with HMAC) ; live notifier delivery not verified (X)
- [ ] `PL-STATE-022` History — v0.2.0 — ◐ implemented and tested: internal/api TestStateHistoryAPI (paging, range, verification, change events off, re-created name) ; dashboard History tab (e2e state-actions.spec.ts)

#### PL-MCP — MCP server (ADR-0049)

- [ ] `PL-MCP-001` Transport — M18 — ◐ implemented and tested: internal/api TestMCPOffByDefault, TestMCPWithHTTPToken (U/I); live apps pending (X)
- [ ] `PL-MCP-002` Bearer identities — M18 — ◐ tested: TestMCPWithHTTPToken (no token, invalid, PAT, revoked; ban feed)
- [ ] `PL-MCP-003` Same grant checks — M18 — ◐ tested: TestMCPWithHTTPToken, TestMCPOAuthFlow (events and states beyond grants, token API agrees)
- [ ] `PL-MCP-004` OAuth for remote apps — M18 — ◐ tested: internal/oauth TestMetadata, TestRegisterValidation, TestAuthorizeValidation, TestPKCEAndCodeChecks, TestWrongAudience; internal/api TestMCPOAuthFlow; live ChatGPT/Claude pending (X)
- [ ] `PL-MCP-005` Consent and grants per app — M18 — ◐ tested: internal/oauth TestConsentRequest, TestDeny; internal/api TestMCPOAuthFlow (CSRF, viewer, scope), TestMCPDeny; web ConsentView.test.tsx, mcp.test.ts
- [ ] `PL-MCP-006` Tokens and revocation — M18 — ◐ tested: internal/oauth TestFlowAndRefreshRotation, TestCodeSingleUseAndReplay, TestExpiry, TestRevocation, TestOperatorLosesPermission, TestPurge
- [ ] `PL-MCP-007` Audit — M18 — ◐ tested: TestMCPWithHTTPToken, TestMCPOAuthFlow, TestMCPRateLimit (mcp.call and oauth.* rows)
- [ ] `PL-MCP-008` Limits and metrics — M18, M19 — ◐ tested: internal/oauth TestRegisterLimits, TestLimiterKeysIPv6ByPrefix, TestOnePrefixCannotExhaustTheCeiling, TestPendingRequestsAreCappedAndPurged, internal/api TestMCPRateLimit
- [ ] `PL-MCP-009` Tool set — M19 — ◐ tested: internal/api TestMCPToolSet, TestMCPSearchEvents, TestMCPGetEvent, TestMCPStateVerify, TestMCPStreamsAndSystem, TestMCPAlerts, TestMCPEndToEnd (official client library); live apps pending (X)
- [ ] `PL-MCP-010` Publishing and scopes — M19 — ◐ tested: internal/api TestMCPPublish, TestMCPToolsOAuthGrants; internal/oauth TestConsentRequest
- [ ] `PL-MCP-011` Tool allowlists — v0.2.0 — ◐ tested: internal/api TestMCPToolAllowlistToken, TestMCPToolAllowlistOAuth, TestMCPToolCatalog; internal/oauth TestToolAllowlist; internal/tokens TestMCPTools; web ConsentView.test.tsx, mcp.test.ts, e2e/mcp.spec.ts
- [ ] `PL-MCP-012` Prompts — v0.2.0 — ◐ tested: internal/api TestMCPPrompts, TestMCPToolAllowlistToken, TestMCPToolAllowlistOAuth; live apps pending (X)
- [ ] `PL-MCP-013` Deleted apps' tokens — v0.2.0 — ◐ tested: internal/oauth TestDeletedAppTokensStayKnown; internal/api TestMCPDeletedAppTokenDoesNotFeedBans

#### PL-BAK — Backups

- [x] `PL-BAK-001` Schedule — M11 — ✅ tested: daily schedule (TestNextRun), "Back up now" (API, e2e backups.spec); dev stack runs nightly
- [x] `PL-BAK-002` Encryption — M11 — ✅ tested: every object is age ciphertext and refs.json holds no names (TestBackupRestoreRoundTrip); identity per request only (TestBackupsAPI)
- [x] `PL-BAK-003` SQLite and small streams — M11 — ✅ tested: pulse.db (VACUUM INTO) and keys.enc restored and opened; KV and object buckets restored (TestBackupRestoreRoundTrip)
- [x] `PL-BAK-004` EVENTS segments — M11 — ✅ tested (as refined by ADR-0035): deduplicated NATSARC1 buckets; unchanged night uploads 0 chunks, +50 events 1 chunk (TestIncrementalDedupe, TestS3BackupRestore)
- [x] `PL-BAK-005` Retention — M11 — ✅ tested: GFS selection (TestKeepSet), prune + chunk GC + catalog marking (TestPruneRemovesUnreferencedChunks)
- [x] `PL-BAK-006` Restore — M11 — ✅ tested: dashboard dry run + restore (e2e backups.spec), CLI list/restore --all/--files dry runs against the dev stack, replace safety and tamper rejection (TestTamperAndWrongIdentity); new-server procedure documented, not yet rehearsed on a VM (X)
- [x] `PL-BAK-007` Timestamp preservation gate — M11 — ✅ gate passed: internal/backup TestRestoreDrill (sequences, timestamps, payloads, durable ack floor and DeliverByStartTime replay identical after server-snapshot and pulsed-backup restores, latest and older backup)
- [x] `PL-BAK-008` Catalog — M11 — ✅ tested: catalog with size, duration, status, verification (TestBackupsAPI, e2e)
- [x] `PL-BAK-009` S3 compatibility — M11 — ◐ tested against SeaweedFS 4.48 with path-style (make test-s3); production provider pending (X)

#### PL-DB — pulsed state database

- [x] `PL-DB-001` Driver and durability — M1 — ✅ tested: internal/store TestPragmasOnEveryConnection
- [x] `PL-DB-002` Migrations — M1 — ✅ tested: internal/store TestMigrationsAndReopen, TestRefuseNewerSchema
- [x] `PL-DB-003` Single owner — M1 — ✅ tested: internal/store TestExclusiveLock; internal/app second Start refused
- [ ] `PL-DB-004` No network I/O in transactions — M1 — ◐ implemented: clients service prepares keys before Write and pushes after commit; no analyzer enforces it yet
- [x] `PL-DB-005` Retention — M1/M10 — ✅ tested: revocations, rollups (8 d / 400 d), audit (400 d), delivery log (30 d), expired bans and offences (30 d), alert history (90 d, internal/alerts TestClientExpiryAndPrune)
- [ ] `PL-DB-006` Permissions and placement — M1 — ◐ partial: 0700/0600 modes tested (TestDatabaseFileMode); Linux network-FS refusal implemented, untested
- [x] `PL-DB-007` Integrity — M1 — ✅ tested: internal/store TestCorruptDatabaseRefused

#### PL-UI — Dashboard

- [x] `PL-UI-001` Stack — M0 — ✅ implemented: Vite 8 + Mantine 8 + TanStack Router/Query/Virtual + ECharts, embedded with go:embed; typecheck, vitest and Playwright in CI
- [ ] `PL-UI-002` Look — M0 — ◐ implemented: theme (radius scale 4–12 px, 6 px default per ADR-0047; compact inputs, Inter/JetBrains Mono, indigo, light/dark), checked by screenshots; no visual regression test
- [x] `PL-UI-003` Shell — M4 — ✅ tested: e2e shell (status indicator, theme toggle, Cmd-K navigation); collapsible sidebar
- [x] `PL-UI-004` Pages — M12 — ✅ tested: all 15 pages exist and render without errors (e2e pages.spec); functional e2e for every page with actions (smoke, data, access, webhooks, security, alerts, backups, kv)
- [x] `PL-UI-005` Typed API — M4 — ✅ tested: web/src/api/client.ts (openapi-fetch + generated types), typecheck in CI
- [ ] `PL-UI-006` Charts — M4 — ◐ implemented: ECharts (SVG) themed from Mantine tokens per color scheme, palette validated with the dataviz validator (light/dark); no visual regression test
- [x] `PL-UI-007` Large lists — M4 — ✅ implemented: VirtualTable (@tanstack/react-virtual) for explorer/tail; e2e renders it
- [x] `PL-UI-008` Secret display — M4 — ✅ tested: SecretModal (copy/download, dropped from state on close); e2e checks the secret disappears
- [x] `PL-UI-009` Tests — M12 — ✅ tested: vitest (22 tests) and Playwright smoke of every page (pages.spec) plus 19 flow tests against the dev stack
- [x] `PL-UI-010` Missing UI — M0/M12 — ✅ tested: internal/api TestUIHandler (notice when not built, SPA fallback, asset caching, API paths 404)

#### PL-SDK — SDKs and CLI

- [x] `PL-SDK-001` Go SDK — M2 — ✅ tested: pkg/pulse integration tests (publish, since, durable + redelivery, Handle[T], blobs); Request untested
- [x] `PL-SDK-002` Python SDK — M13 — ✅ tested: sdk/python conformance (pytest), interop (internal/sdktest TestInterop/python)
- [x] `PL-SDK-003` TS SDK — M13 — ✅ tested: sdk/ts conformance (vitest), interop over tls:// and ws:// (TestInterop/ts-node, ts-ws), real browser over /ws (e2e sdk-browser.spec)
- [x] `PL-SDK-004` Conformance — M13 — ✅ tested: Go, Python and TS pass sdk/conformance/vectors.json
- [x] `PL-SDK-005` Interop e2e — M13 — ✅ tested: make test-sdk-interop (Go publishes 6 envelope shapes incl. a blob; Python/TS replay identically, resume durables, publish events + blobs Go reads); browser via /ws in e2e
- [x] `PL-SDK-006` CLI — M2/M13 — ✅ tested: `context`, `pub`, `sub --since/--seq/--new/--durable/--json`, `tail`, `req` (cmd/pulse); `streams`, `clients ls|create|rotate|revoke`, `backup ls|run|restore` via the admin API (cmd/pulse TestClientsCreateAndAdminErrors; exercised against the dev stack)
- [x] `PL-SDK-007` Inbox prefix — M2/M13 — ✅ tested: pkg/pulse (inbox prefix from creds tag; client permissions only allow _INBOX_<id>); Python and TS derive it from the creds and run within the scoped grants in TestInterop
- [x] `PL-SDK-008` Outbox adapter — ADR-0057 — ✅ tested: pkg/pulse/pulseoutbox against an in-process nats-server (mapping, permanent and temporary errors, redaction, Connect and ctx, Close/Connected, Switch); not yet tagged or used against a live deployment

#### PL-OPS — Packaging and operations

- [x] `PL-OPS-001` Image — M0 — ✅ tested (local): `make image` builds distroless static-debian13, digests pinned, user 65532:65532; CI image job implemented, not yet run on GitHub
- [x] `PL-OPS-002` Commands — M0 — ✅ tested: version, healthcheck, init, serve, keys export, openapi, backup (cmd/pulsed tests); banagent unit + nft container tests and end to end in the events-wan-lt converge test
- [x] `PL-OPS-003` Configuration — M1 — ✅ tested: internal/config tests; docs/operator/configuration.md
- [ ] `PL-OPS-004` Profiles — M1 — ◐ partial: prod refusals for admin exposure, plain master key, missing key, plain-HTTP public listener and missing AOP CA tested (internal/config); dev master key detection not applicable (prod requires *_FILE)
- [x] `PL-OPS-005` Dev stack — M1/M11 — ✅ verified locally: deploy/compose.dev.yaml runs init → nats → pulsed with Alloy and SeaweedFS (all healthy, e2e runs against it); pebble runs in `make test-acme` instead (ADR-0032)
- [ ] `PL-OPS-006` Reference prod compose — M1 — ◐ implemented: deploy/examples/compose.yaml; banagent service depends on M8
- [x] `PL-OPS-007` CI — M0 — ✅ externally verified: ci and e2e workflows green on GitHub (runs 40085344249, 40085344245 for 6af1b65, 2026-10-24); the first run found two local-only gaps (ADR-0037 progress note)
- [x] `PL-OPS-008` Release — M0 — ✅ externally verified: .github/workflows/release.yaml published v0.1.0 and v0.1.1 to Docker Hub and GHCR (same digest, provenance attestations verify with `gh attestation verify`, anonymous pulls work); v0.1.1 runs on events.wan.lt
- [ ] `PL-OPS-009` Memory budget — M2 — ◐ limits configured (deploy/examples, deploy/compose.dev.yaml); measurement pending the operator-triggered spike (docs/SIZING.md)
- [x] `PL-OPS-010` Graceful shutdown — M1 — ✅ tested: listeners drain, rollups flush, outbound dispatchers stop, NATS drains; internal/app TestStartReadyShutdown asserts shutdown within PULSE_SHUTDOWN_TIMEOUT
- [x] `PL-OPS-011` Versioning — M0 — ✅ tested: cmd/pulsed/main_test.go TestVersionJSON; docs/VERSIONING.md

#### PL-AUD — Audit

- [x] `PL-AUD-001` Audit stream — M6 — ✅ tested: audit rows for client, token, stream, consumer, event publish and key export actions
- [x] `PL-AUD-002` Audit page — M12 — ✅ tested: action/actor/target/result and time-range filters (presets + custom) in the URL, paging (e2e kv.spec audit test, access.spec)
- [x] `PL-AUD-003` No secrets — M6 — ✅ tested: TestClientsAndAuditAPI asserts no seed in audit output; details carry names/grants/keys only

#### PL-TST — Testing

- [x] `PL-TST-001` Embedded server tests — M1 — ✅ tested: internal/testutil/natstest
- [x] `PL-TST-002` Race — M1 — ✅ tested: `make test` (-race) green
- [x] `PL-TST-003` Bootstrap tests — M1 — ✅ tested: internal/clients (creds connect, AUTH.ERR host, revoke → disconnect < 5 s, restart persistence, RELOAD new cert)
- [x] `PL-TST-004` Query tests — M3 — ✅ tested: internal/query (72 table-driven subtests)
- [x] `PL-TST-005` E2E — M4 — ✅ tested: web/e2e/smoke.spec.ts (6 tests) vs `make dev-up`; .github/workflows/e2e.yaml (not yet run on GitHub)
- [ ] `PL-TST-006` Gate spike — M2 — ◐ tooling ready: cmd/pulse-spike, scripts/spike.sh, `make spike`; not run — the user triggers it
- [x] `PL-TST-007` Restore drill — M11 — ✅ gate passed: `make drill` (TestRestoreDrill)

#### PL-DOC — Documentation

- [x] `PL-DOC-001` Operator docs — M12 — ✅ docs/operator: deployment, configuration, keys, TLS, firewall, bans, backups (+ ../BACKUPS.md restore), upgrades, SSO, troubleshooting
- [x] `PL-DOC-002` API docs — M3 — ✅ documented: docs/API.md
- [x] `PL-DOC-003` Envelope docs — M2 — ✅ documented: docs/ENVELOPE.md
- [ ] `PL-DOC-004` Sizing — M2 — ◐ docs/SIZING.md procedure + budget; results pending the spike run
- [x] `PL-DOC-005` Backups — M11 — ✅ docs/BACKUPS.md (format, layout, restore and DR procedure)

## 7. Risks

| # | Risk | Check | Fallback |
|---|---|---|---|
| K-1 | NATS memory with a large file store and many subjects on 2 GB. | M2 spike (PL-TST-006): tooling ready (`make spike`), run is operator-triggered. | Subject cardinality guideline; lower `max_bytes`; bigger VPS. |
| K-2 | Restored segments lose `Nats-Time-Stamp`. | M11 drill (PL-BAK-007). | Full snapshots only (ADR). |
| K-3 | Docker + nftables interplay, real client IP on IPv6. | M14 on the test VM. | nats with `network_mode: host`. |
| K-4 | CF free-plan limits (custom rules, one rate-limit rule with a 10 s period, one IP list). | M15 module design. | R-03. |
| K-5 | `cloudflare_api_token` needs a parent token with API Tokens: Edit. | M15 docs. | Create tokens manually. |
| K-6 | Vite 8 (rolldown) with the TanStack router plugin and the Mantine PostCSS preset. | M0 build. | Code-based routes. |
| K-7 | Huma SSE's per-message write deadline. | Cleared at M3: the deadline is set per write, keepalives every 20 s; tail SSE tested. | Plain `http.Flusher` handler outside Huma, documented in the spec. |
| K-8 | Installing SDKs from git (pnpm `github:…#path:/sdk/ts`, pip `#subdirectory=`). | M13. | Publish to a private registry. |
| K-9 | SQLite single writer under bursty admin + rollup + delivery-log writes. | M5/M7 load tests. | Batch delivery-log writes. |
