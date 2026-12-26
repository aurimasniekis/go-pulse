# Pulse — Architectural Decisions

> ADR log plus open review items. Format per ADR: **Status · Context · Decision · Alternatives · Consequences**.
> Statuses: `accepted`, `proposed`, `superseded by ADR-NNNN`, `withdrawn`. ADR numbers are never reused.
> A decision that weakens a GOAL.md security requirement must be labeled **security-relevant change** and needs operator review.

## 1. Decision log

### ADR-0001 — Product shape: `go-pulse`, `pulsed` server, `pulse` CLI, two repositories
- **Status:** accepted (M0, 2026-10-23)
- **Context:** All personal tools need one secure, durable pub/sub. The product must be reusable and versioned separately from
  the one VPS that runs it.
- **Decision:** Module `github.com/aurimasniekis/go-pulse` holds the product: `pulsed` (server, init, banagent), `pulse` (CLI),
  the embedded React UI, the Go/Python/TS SDKs, the Dockerfile, CI and the release workflow to `ghcr.io/aurimasniekis/pulsed`
  (public since ADR-0037). Env prefix `PULSE_`. The deployment repo `events-wan-lt` holds Ansible, the prod compose with pinned image digests,
  the Alloy config, the vault, inventories, the Terraform Cloudflare module and runbooks. The interface between them is the
  image tag/digest, `docs/operator/configuration.md` and `deploy/examples/compose.yaml`.
- **Alternatives:** one repo for product and infra (mixes secrets/inventories with product code); hosted brokers (cost, lock-in,
  no control over retention).
- **Consequences:** The deployment repo pins digests and renders compose from the documented contract. Contract changes need a
  CHANGELOG entry and a minor/major version bump.

### ADR-0002 — NATS 2.15 JetStream is the only store
- **Status:** superseded by ADR-0024 (user decision during M0, 2026-10-23)
- **Context:** The system must stay small on a 2 vCPU / 2 GB VPS. A second database doubles backups, migrations and memory.
- **Decision:** NATS 2.15.1 (official image) with JetStream holds events (`EVENTS`), internal state (KV buckets in the PULSE
  account), the audit/alert log (`SYSLOG` stream), outbound delivery logs and blobs (Object Store). Charts come from rollups
  that pulsed writes into KV. No SQLite, no Postgres.
- **Alternatives:** SQLite for metadata (extra backup path, migrations, file locking in containers); Postgres (memory);
  Kafka/Redpanda (memory, operations).
- **Consequences:** Queries that a SQL store would answer (top subjects, time series) need purpose-built rollups and an index.
  KV CAS gives optimistic concurrency. Schema evolution is handled by versioned JSON records and a `meta` bucket.

### ADR-0003 — EVENTS stream configuration
- **Status:** accepted
- **Decision:** `EVENTS` on `evt.>`: file storage, `max_age` 0 (forever), `max_msgs` −1, `max_bytes` = configured value
  (deployment computes 60% of the data disk), `discard: old`, `compression: s2`, `duplicate_window: 2m`, `allow_direct: true`,
  1 replica, `max_msg_size` 1 MiB, `max_consumers` 256 (set at creation only; NATS cannot change it later — this is the
  plan's "default_max_consumers 256", which is a stream setting, not a server option). Extra user streams are created from the dashboard and may not overlap `evt.>` or `_sys.>`.
- **Alternatives:** `max_age` of 2 years (would drop history even with free disk); `discard: new` (stops ingest when full).
- **Consequences:** History is bounded by disk, not time. The retention horizon (ADR-0021) tells the operator how many days fit.
  Lowering `max_bytes` deletes old data and therefore needs explicit confirmation.

### ADR-0004 — Subject grammar `evt.<domain>.<entity>.<action>[.<key>]`
- **Status:** accepted
- **Decision:** ≥ 4 tokens, each `[a-z0-9_-]+`, lowercase. Gateway, SDK and CLI validate before publish. Raw `nats pub` is not
  validated by NATS and is accepted; non-conforming subjects are flagged in the UI.
- **Consequences:** Prefix rollups at depths 1–4 are meaningful (`evt.domain`, `evt.domain.entity`, …).

### ADR-0005 — CloudEvents-lite envelope in NATS headers
- **Status:** accepted
- **Decision:** Headers `Nats-Msg-Id` (ULID), `ce-type`, `ce-source`, `ce-time`, `content-type`. The payload is opaque and up to
  1 MB; larger blobs go to the `blobs` Object Store and the event carries a reference (`pulse-blob`). Events without `ce-type`
  are "untyped". `ce-specversion` is implied. ULIDs make IDs sortable and usable as idempotency keys.
- **Alternatives:** structured-mode CloudEvents JSON (forces JSON payloads, costs bytes per event); protobuf (tooling).
- **Consequences:** Rollups can count types from headers alone (`HeadersOnly` consumers).

### ADR-0006 — JWT operator mode, full resolver, accounts SYS/APP
- **Status:** accepted
- **Decision:** pulsed is the operator. Keys: operator + operator signing key; SYS and APP accounts each with a signing key.
  `nats.conf` preloads only SYS; APP is pushed by pulsed with `$SYS.REQ.CLAIMS.UPDATE` (full resolver, `allow_delete`).
  APP holds all tool clients, `EVENTS`, user streams and the `blobs` Object Store. pulsed holds one internal user in SYS and one
  in APP. (The planned PULSE account was dropped by ADR-0024 because pulsed's state moved to SQLite.)
  User JWTs for tool clients default to a 365-day expiry. Revocation uses the account JWT's `revocations` map.
- **Alternatives:** static `accounts {}` config with nkeys (reload to change, no revocation without reload); auth callout (more
  moving parts; a pulsed outage blocks all logins).
- **Consequences:** NATS keeps authenticating even when pulsed is down. pulsed must re-push accounts after key changes.

### ADR-0007 — Least-privilege grants and the permission generator
- **Status:** accepted
- **Decision:** New clients get no permissions besides their inbox. Grants are `{action, subject}`; the generator
  (`internal/natsauth`) derives pub/sub allow lists, a per-client inbox `_INBOX_<id>.>`, filter-scoped
  `$JS.API.CONSUMER.CREATE.<stream>.*.<filter>`, consumer info/next/ack subjects, and fixed denies (stream admin,
  unfiltered `$JS.API.DIRECT.GET.<stream>`, `$JS.API.STREAM.MSG.GET.>`, `$KV.>`, `$SYS.>`, and `$O.>` unless a `blobs` grant exists).
  NATS validates that a consumer's filter matches the filter token in the create subject, which makes the scoping sound.
  **NATS treats an empty allow list as "allow everything not denied"**, so a client without publish grants gets a single
  sentinel allow entry (`_pulse.no_publish_grants`) that matches nothing useful (found and tested at M1). Subscribe permissions
  always contain the client's inbox, so they are never empty.
- **Consequences:** Durable consumer names cannot be namespaced by token wildcards; see THREAT_MODEL.md T-12.

### ADR-0008 — Dashboard auth `none` behind an Authenticator seam, loopback only — **security-relevant**
- **Status:** superseded by ADR-0038 (the loopback-only bind and the published-loopback check remain); **operator review: accepted by the operator in planning**
- **Context:** Central SSO does not exist yet. The dashboard can mint credentials and must not be reachable.
- **Decision:** `auth.mode=none` now, with an `Authenticator` interface; an `oidc` stub refuses to start. Admin UI and
  `/api/admin/v1` bind only to host loopback (`127.0.0.1:8080` published on the host loopback) and are reached through
  `ssh -L 8080:127.0.0.1:8080`. In the prod profile pulsed refuses `PULSE_ADMIN_PUBLIC=true` with auth none, and refuses a
  non-loopback admin address with auth none. When OIDC lands, `PULSE_ADMIN_PUBLIC=true` mounts the admin group on the public
  listener with a session cookie and a CSRF header.
- **Consequences:** Any local user/process on the VPS that can reach 127.0.0.1:8080 is an admin. The VPS is single-user.
  Within Docker, the admin listener binds `0.0.0.0:8080` inside the container network namespace and compose publishes it as
  `127.0.0.1:8080` only; pulsed checks the bind host in prod via `PULSE_ADMIN_PUBLISHED_LOOPBACK=true`, documented in the contract.

### ADR-0009 — No reverse proxy: pulsed terminates TLS with a CF Origin CA cert and AOP mTLS
- **Status:** accepted
- **Decision:** pulsed serves `:8443` (published as 443) with the Cloudflare Origin CA certificate and requires client certs
  chaining to the **module's own** AOP CA (per-hostname AOP with `tls_self_signed_cert` in Terraform), not Cloudflare's shared
  AOP CA, so other Cloudflare customers cannot reach the origin. The firewall allows 443 only from Cloudflare ranges. Public
  routes: `/api/v1/*`, `/hooks/*`, `/ws`, `/healthz`.
- **Alternatives:** Caddy/Traefik in front (another process, memory, config); Cloudflare Tunnel (cloudflared memory, and
  raw NATS still needs a direct port).
- **Consequences:** pulsed implements certificate reloading and the trusted-IP logic itself.

### ADR-0010 — Hostnames and raw NATS TLS via Let's Encrypt DNS-01
- **Status:** accepted
- **Decision:** `events.example.com` is proxied (orange cloud). `r.events.example.com` is DNS-only (grey cloud) for raw NATS on 4222 with a
  Let's Encrypt certificate that pulsed obtains itself with lego and the Cloudflare DNS-01 provider (scoped token:
  Zone.DNS edit on the zone). Until then, 4222 serves a bootstrap leaf from the internal CA. Renewal is 30 days before expiry.
  After writing files atomically, pulsed sends `$SYS.REQ.SERVER.<id>.RELOAD` and checks the served certificate serial.
- **Consequences:** Clients use system roots for `r.events.example.com`. During bootstrap, clients must trust the internal CA
  (`pulsed` exposes it in the UI).

### ADR-0011 — fail2ban-style bans in pulsed, enforced in nftables, HTTP and optionally Cloudflare
- **Status:** accepted
- **Decision:** Sources: NATS `CLIENT.AUTH.ERR` advisories, HTTP 401 on token routes, bad webhook signatures. Sliding window
  (default 5 in 10 min → 1 h), ×4 escalation up to 30 days. Bans in SQLite with an expiry (ADR-0024).
  Enforcement: HTTP middleware, `pulsed banagent` (host network, `NET_ADMIN`, polling pulsed's loopback
  `GET /internal/v1/bans` on the metrics listener with a bearer token from `banagent.token`) reconciling `pulse_ban_v4/v6` sets in the
  Ansible-owned `inet pulse_edge` table at `prerouting priority raw` (before Docker DNAT), and optionally a Cloudflare IP list
  for bans ≥ 1 h. Ansible's `nftables.conf` uses `destroy table inet pulse_edge`, never `flush ruleset`, so Docker's rules survive
  `systemctl restart nftables`. Host fail2ban handles SSH.
- **Consequences:** banagent needs `NET_ADMIN` and host networking; it does nothing else and holds only a read-only token for the
  ban list. If pulsed is down, banagent keeps the current set (element timeouts still expire bans).

### ADR-0012 — HTTP ingress: tokens, hooks, bridge, replay, SSE, outbound webhooks
- **Status:** accepted
- **Decision:** Public HTTP is for tools that cannot speak NATS. HTTP tokens are scoped by the same grant model as clients
  and stored hashed. Inbound hooks use pluggable verifiers (GitHub, Stripe, HMAC, shared secret). Outbound hooks are durable
  JetStream consumers with exponential backoff, HMAC signing and an SSRF-safe dialer; delivery logs live in SQLite (30 days).
- **Consequences:** The public listener's handlers are small and auditable; they publish into JetStream immediately.

### ADR-0013 — Huma v2 on net/http, OpenAPI 3.1 → openapi-typescript + openapi-fetch
- **Status:** accepted
- **Decision:** Two Huma APIs (public and admin) on separate `http.ServeMux`es. `pulsed openapi` emits both specs.
  The UI generates types with `openapi-typescript` and calls the API with `openapi-fetch`. Live data uses SSE.
  Huma SSE applies a per-message write deadline; long streams send keepalives well inside it.
- **Consequences:** CI regenerates `web/src/api/schema.d.ts` and fails on drift.

### ADR-0014 — UI: Mantine v8, React 19.3, Vite 8, TanStack, ECharts
- **Status:** accepted
- **Decision:** Mantine **v8** (8.3.x) as agreed in planning, although v9 exists, to keep the agreed stack and avoid a
  major-version migration during the build. TanStack Router (file routes via the Vite plugin), Query, Store, Table (v8, the stable
  API) and Virtual, with devtools in dev only. ECharts themed from Mantine CSS variables. Dense observability look:
  radius 4px, compact rows, Inter + JetBrains Mono (self-hosted via fontsource), grays + indigo, collapsible sidebar,
  Cmd-K (Mantine Spotlight), light/dark. Embedded with `//go:embed all:dist`; Vite `outDir: '../internal/ui/dist'`.
- **Consequences:** A later Mantine v9 upgrade is a separate ADR.

### ADR-0015 — Observability: slog, loopback metrics, Alloy without remote_write, alerts as events
- **Status:** accepted
- **Decision:** slog JSON. Prometheus `/metrics`, `/healthz`, `/readyz` on `127.0.0.1:9464` (separate listener). Alloy
  scrapes pulsed and `prometheus.exporter.unix`; no remote_write yet. Alerts are published as `_sys.alert.*` events and sent
  to Telegram and Discord.

### ADR-0016 — Backups: segments + snapshots, age, S3, GFS
- **Status:** accepted; restore drill gate pending (M11)
- **Decision:** Nightly. SQLite: online `VACUUM INTO` snapshot. Small streams and user KV/Object buckets: full snapshots via the JetStream snapshot API. `EVENTS`: append-only daily
  segments in the NATSARC1 format (read with batch direct get) plus a weekly full snapshot. age encryption, minio-go upload,
  GFS 7/4/12. If the drill shows that segment restore cannot preserve `Nats-Time-Stamp`, fall back to full snapshots only and
  record a superseding ADR.

### ADR-0017 — Sealed key store with XChaCha20-Poly1305 under the master key
- **Status:** accepted
- **Decision:** `keys.enc` = magic `PULSEKS1` ‖ version ‖ 24-byte nonce ‖ AEAD(JSON key set). The AEAD key is
  HKDF-SHA256(master key, salt = random 32 bytes stored in the header, info = `pulse keystore v1`). The header is AAD.
  `golang.org/x/crypto/chacha20poly1305` and the standard library `crypto/hkdf` only. The master key is a compose secret from ansible-vault and never
  stored on the data volume. Writes are atomic (temp file + fsync + rename) with mode 0600.
- **Alternatives:** age for the key store (fine, but a symmetric AEAD with a fixed header is simpler to reason about here).

### ADR-0018 — Runtime image: distroless static-debian13 nonroot
- **Status:** accepted
- **Decision:** `gcr.io/distroless/static-debian13:nonroot` pinned by digest, UID 65532, binary built with `CGO_ENABLED=0`.
  Healthcheck via `pulsed healthcheck` (no shell). Multi-arch amd64/arm64, cross-compiled without QEMU.

### ADR-0019 — Go 1.27.x with GOTOOLCHAIN=local in CI
- **Status:** accepted; amended at M0 (security fix)
- **Decision:** The plan named Go 1.27.2. At M0, govulncheck reported GO-2026-6809 (crypto/x509 distrust of compromised
  intermediates) in 1.27.2, fixed in 1.27.3, so `go.mod` declares `go 1.27.3`, the build image is `golang:1.27.3-trixie` and CI
  installs 1.27.3 with `GOTOOLCHAIN=local`. Amended again for GO-2026-6859 (`net/http`, fixed in 1.27.4): `go.mod`, the build image and CI now use 1.27.4. Amended for the 1.27.5 patch release: `go.mod`, the build image (digest-pinned), CI, release and the scripts now use 1.27.5. Later patch releases are adopted the same way when govulncheck requires it.

### ADR-0020 — Rollups via headers-only ordered consumers, stored in SQLite
- **Status:** accepted (storage amended by ADR-0024)
- **Decision:** One ordered `HeadersOnly` consumer per stream, resumed from a checkpoint row. Minute aggregates (totals,
  prefix depths 1–4, `ce-type`) flush every 10 s: one SQLite transaction upserts `rollup_1m`, `rollup_1h`, `rollup_1d`, the
  subject index and the checkpoint together. `rollup_1m` is pruned after 8 days. The last 48 h of minute buckets are cached in RAM.
- **Consequences:** Exactly-once counting (the checkpoint and the counts commit atomically), bounded memory, no payload reads.
- **Amendment (M5):** To bound row counts, each resolution keeps a subset of prefix depths: `rollup_1m` total, p1, p2,
  type (pruned after 8 days); `rollup_1h` total, p1–p3, type (pruned after 400 days); `rollup_1d` all dimensions including
  p4 (kept). Throughput charts switch to a coarser resolution when a deeper prefix is requested. Subject JSON keys are
  sampled from each subject's last message (direct get), at most 50 subjects per minute, so payload reads stay bounded.
  The minute cache is rebuilt from `rollup_1m` at start and fed by the consumers.

### ADR-0021 — Retention horizon and disk forecast from rollups
- **Status:** accepted
- **Decision:** horizon (days) = `max_bytes` ÷ average daily bytes over the last 30 days (or available days). Forecast date =
  now + (`max_bytes` − current bytes) ÷ average daily bytes, shown only while the stream is below `max_bytes`.

### ADR-0022 — Explorer engine
- **Status:** accepted
- **Decision:** Forward single-filter reads use batch direct get (`orbit.go/jetstreamext.GetBatch`) by sequence or start
  time. Multi-filter reads use an ordered consumer. Newest-first paging walks backward in sequence windows. Cursor =
  base64url(JSON{stream, dir, seq, filter hash}). Filters on headers, type and payload run in pulsed under budgets
  (50k msgs, 64 MB, 3 s, 4 concurrent queries).

### ADR-0023 — pulsed's own NATS connections use TLS with the internal CA plus system roots
- **Status:** accepted; the ACME sentence is amended by ADR-0032
- **Context:** 4222 requires TLS for every client. pulsed reaches NATS over the compose network as `nats`.
- **Decision:** The bootstrap leaf has SANs `nats`, `localhost`, `127.0.0.1` and the raw hostname. pulsed verifies with a pool
  of system roots + the internal CA and `ServerName = PULSE_NATS_TLS_NAME` (default `nats`). ~~After ACME replaces the leaf,
  pulsed sets the server name to the raw hostname automatically.~~ (ADR-0032: ACME adds a certificate, it does not replace
  the leaf.) No `InsecureSkipVerify` anywhere.

### ADR-0024 — pulsed state in SQLite; JetStream holds events only — supersedes ADR-0002
- **Status:** accepted (user decision during M0, 2026-10-23)
- **Context:** The user decided that the dashboard's database is SQLite, not JetStream KV. Relational queries (audit filters,
  delivery logs, top-N rollups, subject tree) are natural in SQL, and the operator can inspect one file.
- **Decision:** All pulsed-owned state lives in one SQLite database at `<PULSE_DATA_DIR>/pulse.db`: clients, grants, HTTP tokens,
  inbound/outbound hooks, the delivery log, bans/offences/allowlist, audit, alert rules and history, notifiers, settings,
  rollups, the subject index, rollup checkpoints and the backup catalog. JetStream keeps `EVENTS`, user streams and the `blobs`
  Object Store. Driver `modernc.org/sqlite` (pure Go, keeps `CGO_ENABLED=0` and distroless), WAL, `synchronous=FULL`, one writer
  connection plus `query_only` readers, embedded forward-only migrations (no ORM, hand-written queries with `database/sql`),
  an exclusive `flock` per data directory, `quick_check` at start, and no network I/O inside write transactions.
  Consequences for other decisions:
  - The PULSE account is dropped (ADR-0006): nothing internal is stored in NATS any more.
  - banagent reads bans from pulsed's loopback endpoint with a bearer token instead of watching KV (ADR-0011).
  - Rollup counts and checkpoints commit in one transaction (ADR-0020).
  - Backups add an online `VACUUM INTO` snapshot of the database (ADR-0016). Restore of the database happens offline
    (`pulsed restore`) or via a staged swap applied at the next start.
  - Audit records go to an `audit` table; alerts are still published as `_sys.alert.*` events in APP.
- **Alternatives:** JetStream KV for everything (ADR-0002, superseded); `mattn/go-sqlite3` (CGO, breaks distroless static);
  sqlc code generation (extra tooling for a small schema; may be adopted later).
- **Consequences:** pulsed is stateful on its own volume. The SQLite file and the NATS store must be backed up together for a
  consistent restore. SQLite is single-writer; pulsed batches high-frequency writes (rollups every 10 s).

### ADR-0025 — One scoped signing key per client carries its permissions
- **Status:** accepted (M0)
- **Context:** pulsed must not store client seeds (PL-AUTH-004), yet grant edits must not force operators to redistribute `.creds`.
- **Decision:** Each client gets its own scoped signing key in the APP account. The scope (`UserScope` template with role =
  client ID) holds the generated permissions. The user JWT is signed by that scoped key and carries no permissions itself. The
  scoped key's seed is discarded after signing. Grant edits rewrite the scope and re-push the APP account JWT. Revocation removes
  the scoped key (which invalidates every JWT it signed) and also adds the user key to `revocations`, then KICKs connections.
- **Alternatives:** permissions inside the user JWT (every grant edit needs new creds); auth callout (pulsed outage blocks logins).
- **Consequences:** The APP account JWT grows by roughly 0.5–2 KB per client; fine for hundreds of clients. Pushes are serialized
  in pulsed. Verified at M1 (`internal/clients/integration_test.go`): a scope change makes the server drop that client's
  live connections; auto-reconnecting clients come back with the new permissions and the same creds. User JWTs signed by a
  scoped key must carry a zero-valued permissions/limits section (jwt `HasEmptyPermissions`), not `NewUserClaims` defaults.

### ADR-0026 — API type generation runs in a separate tool package with TypeScript 5
- **Status:** accepted (M3)
- **Context:** The UI uses TypeScript 7 (native compiler). `openapi-typescript` 7.13 needs the TypeScript 5 compiler JS API,
  which TypeScript 7 no longer ships; pnpm overrides and packageExtensions cannot change peer resolution.
- **Decision:** `web/tools/apigen` is a separate pnpm package (own lockfile) pinning `openapi-typescript` 7.13.0 and
  `typescript` 5.9.3. `pnpm gen:api` / `make api` run it. The app keeps TypeScript 7. It is excluded from the Docker context.

### ADR-0027 — Admin listener Host allowlist (DNS-rebinding guard) — **security-relevant (strengthening)**
- **Status:** accepted (M3)
- **Decision:** The admin handler answers only requests whose `Host` is `127.0.0.1`, `localhost`, `::1` or listed in
  `PULSE_ADMIN_HOSTS`; others get 421. With auth none, loopback binding alone does not stop a malicious page that rebinds
  its DNS name to 127.0.0.1 while the operator's SSH tunnel is open (THREAT_MODEL T-21).

### ADR-0028 — Public listener in the prod profile requires TLS
- **Status:** accepted (M3)
- **Decision:** In prod, a non-empty `PULSE_PUBLIC_ADDR` requires `PULSE_ORIGIN_CERT_FILE`/`PULSE_ORIGIN_KEY_FILE`
  (PL-EDGE-010); `PULSE_PUBLIC_ADDR=off` disables the listener. M3 loads the certificate once; mtime reload and AOP mTLS
  arrive in M8.

### ADR-0029 — Webhook secrets sealed with the master key; delivery semantics
- **Status:** accepted (M7)
- **Decision:** Inbound verification and outbound signing need plaintext secrets, so they are stored sealed with the
  master key (secretbox, same scheme as the key store) instead of hashed. Outbound hooks deliver at least once, one event
  at a time in stream order (`MaxAckPending 1`), starting at events published after creation; failures back off from 1 s
  to 1 h over 12 attempts and then become dead letters (`Term`) so later events are not blocked forever. Manual retry
  re-delivers a logged event once without moving the consumer. The delivery log lives in SQLite for 30 days.
- **Consequences:** A copy of `pulse.db` without the master key reveals no webhook secrets. A permanently failing
  endpoint delays later events by about 2.3 hours per event until it recovers or the hook is paused.

### ADR-0030 — Verifier test vectors
- **Status:** accepted (M7)
- **Decision:** The GitHub verifier is tested against the vector in GitHub's "Validating webhook deliveries" docs (secret
  "It's a Secret to Everybody", payload "Hello, World!"). Stripe documents the scheme but publishes no fixed
  secret/payload vector, so Stripe tests use vectors computed exactly as documented (multiple `v1`, ignored `v0`,
  tolerance). Interoperability with live GitHub and Stripe deliveries is "externally verified" only after a real delivery.

### ADR-0031 — Ban semantics and enforcement plumbing — **security-relevant (strengthening)**
- **Status:** accepted (M8)
- **Decision:**
  - Ban key: IPv4 /32, IPv6 /64 (one host controls a /64); manual bans may name any CIDR.
  - Offence memory runs 30 days from the *end* of the last ban, so a 30-day ban does not reset its own escalation.
  - Failure windows and the "recent failures" list are in memory (bounded); bans, offences and the allowlist are in SQLite.
  - banagent long-polls `GET /internal/v1/bans` on the metrics listener with a bearer token from `banagent.token`
    and applies interval-set elements with timeouts through netlink (`github.com/google/nftables`).
  - The prod profile refuses a public listener without the AOP CA (in addition to the origin certificate).
  - The real IP is taken from `CF-Connecting-IP` only for Cloudflare peers that passed AOP.
  - The Cloudflare IP-list sync manages only items whose comment starts with `pulse:`.
- **Consequences:**
  - A pulsed restart forgets partial failure windows. That is accepted: an attacker gets at most `threshold − 1` extra attempts per restart.
  - Restarting nftables empties the sets until the next banagent poll (≤ 5 minutes, usually immediate).

### ADR-0032 — ACME certificate served next to the internal leaf, selected by SNI — amends ADR-0010, ADR-0023
- **Status:** accepted (M9)
- **Context:** ADR-0023 planned to replace the bootstrap leaf with the Let's Encrypt certificate and switch pulsed's
  server name to the raw hostname. That couples pulsed's own connection to public DNS and to the Let's Encrypt chain, and
  a failed renewal would also break pulsed.
- **Decision:**
  - `nats.conf` lists both pairs in `tls { certs: [...] }`: the ACME pair (`tls/acme.crt|key`) first, then the internal
    leaf. NATS (Go `crypto/tls`) picks the first certificate whose names match the client's SNI and falls back to the first
    entry. Tools on `r.events.example.com` get Let's Encrypt; pulsed keeps SNI `nats` and the internal CA.
  - pulsed runs lego with the account key from `keys.enc` (resolve by key, else register). It uses DNS-01 only:
    Cloudflare with a scoped token, or pebble's challtestsrv in dev and tests. The prod profile refuses challtestsrv.
  - Renewal starts at `min(30 days, lifetime / 3)` before expiry. For 90-day certificates that is 30 days; for the
    shorter Let's Encrypt profiles (45 and 6 days) it avoids renewing on every check. pulsed checks 10 s after start and
    then every 12 h, and retries after 1 h on failure.
  - Order of operations: write the key, then the certificate, both atomically. Re-render `nats.conf` (`bootstrap.Init`,
    idempotent), send `$SYS.REQ.SERVER.<id>.RELOAD`, then verify. Verification connects to the client port, reads INFO,
    upgrades to TLS with SNI = raw host and checks the served serial against the system roots plus the issuer
    certificates from the obtained bundle. It does not authenticate.
  - Status (serial, issuer, expiry, last attempt/success/error, verified) is in memory and shown on the System page with
    every other certificate (`GET /system/certificates`).
- **Consequences:**
  - A failed renewal leaves the old certificate served and pulsed's own connection unaffected.
  - Status history is lost on restart. The file on disk is the source of truth for serial and expiry; the M10 alert rule
    reads expiry from it.
  - The dev compose stack does not run pebble. ACME needs a non-localhost raw hostname. The pebble profile is the
    integration test `make test-acme` (Docker), which drives a real nats-server subprocess through obtain → install →
    reload → verify and renewal.

### ADR-0033 — Alert engine: rules and state in SQLite, events on core NATS, file-based notifiers
- **Status:** accepted (M10)
- **Decision:**
  - Rules live in `alert_rules`. The built-ins are seeded with defaults; operator changes survive re-seeding. Custom rules
    are `threshold` rules on rollups.
  - Live state is one `alert_state` row per (rule, key) that holds now: `pending` until `for_seconds` passes, then
    `firing`. Transitions go to `alert_history`, which is kept 90 days (PL-DB-005).
  - Every rule is evaluated each `PULSE_ALERT_INTERVAL` (1 min). A rule that errors or has no data (e.g. backups before
    M11) keeps its current state. It is never treated as "resolved".
  - Disabling a rule clears its state and records "rule disabled" as resolved, without notifying.
  - Built-ins add `nats_down` (pulsed lost NATS for 60 s) to the PL-OBS-004 list. Notifications still go out over HTTP
    in that case; the event publish fails and is logged.
  - Alert events are published on core NATS in the APP account as `_sys.alert.<rule>`, not stored in a stream. Live
    subscribers get them; the history is in SQLite.
  - Notifiers (Telegram, Discord) are configured from files, not the UI, so tokens never pass through the API or the
    database.
    - Each notifier has a severity floor, a token-bucket rate limit and an async queue of 100; overflow is counted as
      suppressed.
    - Up to 3 attempts on 429/5xx/network errors, honouring `Retry-After` ≤ 30 s.
    - Transport errors are stripped of their URL, because the URL carries the secret.
  - Reminders re-notify every `PULSE_ALERT_REPEAT` (24 h) while firing. They are not written to the history.
- **Consequences:** Alert events are lost while no tool subscribes. Tools that must not miss alerts read
  `GET /alerts/history`, or a future persistent `_sys` stream (open question).

### ADR-0034 — Metrics: one pulsed registry, scrape-time NATS gauges, bounded labels; Alloy pinned
- **Status:** accepted (M10)
- **Decision:**
  - pulsed uses its own Prometheus registry, not the global one, with the Go and process collectors.
  - Counters are incremented by the feature packages. Gauges (VARZ, JSZ, stream info, bans, tail sessions, firing
    alerts, certificate expiry) are read at scrape time; NATS data is cached for 5 s.
  - HTTP metrics label the route by its first static path segment only (`/api/v1/publish`, `/hooks`, `ui`), never by
    names or IDs.
  - Alloy `v1.20.1` is pinned by digest. It was the newest release at least two weeks old when M10 landed; 1.21.x was
    days old.
  - The reference config scrapes pulsed on host loopback and the host through `prometheus.exporter.unix` with `/proc`,
    `/sys` and `/` mounted read-only. `forward_to = []` and a commented `remote_write` keep everything local (PL-OBS-008).
- **Consequences:** Without remote_write the scrapes only feed Alloy's own UI (target health). Shipping metrics is a
  one-block change.

### ADR-0035 — Backups: deduplicated NATSARC1 snapshots for every stream; the timestamp gate passes — refines PL-BAK-004
- **Status:** accepted (M11). Gate PL-BAK-007 / RG-4 passed: `internal/backup` `TestRestoreDrill`.
- **Findings:**
  - NATS 2.15's snapshot API produces NATSARC1 (S2: `state.json`, `consumers/*`, message records with sequence and
    timestamp, sentinel). Its restore stores each record with its archived sequence and timestamp (`StoreRawMsg`).
  - Republishing events cannot do that: every publish is stamped "now". The drill shows 0/15 timestamps kept.
  - So timestamps survive only if restores go through the restore API.
- **Decision:**
  - pulsed snapshots every APP stream nightly through the API and parses the records. Message records go into buckets
    anchored to sequence windows of 1024, split at 16 MiB. Each bucket is stored once under its HMAC name, S2 + age.
    The state and consumer records are inlined in the encrypted manifest.
  - Restore rebuilds the archive (magic, state, consumers, buckets, sentinel) and streams it into the restore API.
  - The daily upload is only the new records (the append-only daily segments of PL-BAK-004). Every backup is still a
    complete snapshot, so the weekly full snapshot is unnecessary and dropped.
  - `pulse.db` (`VACUUM INTO`) and `keys.enc` are whole-file objects. The master key is not backed up.
  - Integrity: chunk HMAC names and the manifest MAC (keyed from the master key), file SHA-256s, and age. A
    `--replace` restore checks every chunk before it deletes the stream.
  - Retention: GFS 7/4/12 over complete backups (`refs.json`), then garbage-collect unreferenced chunks.
  - The catalog is in SQLite; the object store is the source of truth, listable from a new server.
  - Restores run in the background (one lock with backup and prune). The age identity is accepted per request and
    never stored. Files are restored offline with the CLI (`--files`, guarded by the data-directory lock).
- **Consequences:**
  - The server reads and sends each stream in full every night (S2 over loopback). Fine at the planned size
    (tens of GB); revisit if a stream grows far beyond that.
  - A snapshot after a mid-window delete re-uploads that window.

### ADR-0036 — Python and TypeScript SDKs stay inside a scoped client's grants
- **Status:** accepted (M13)
- **Context:** Scoped clients may only create consumers through the filtered create subject
  (`$JS.API.CONSUMER.CREATE.<stream>.<name>.<filter>`), pull with `MSG.NEXT`, and direct-get by subject (ADR-0025).
  Library conveniences that use other subjects would fail with permission violations.
- **Decision:**
  - **Python** (nats-py 2.x): consumers are created by name with one `filter_subject`, so nats-py uses the filtered
    create subject, then read with pull fetches. The ordered replay is pulsed's own loop: ack-none, memory storage,
    `inactive_threshold` 5 min. It watches consumer sequence continuity and recreates from the last stream
    sequence + 1 after a gap or a lost consumer.
  - **TS** (@nats-io v3.4.0): ordered consumers get `filter_subjects` as a string (not an array), which keeps the
    filtered create subject. Durables are added with `name` + `durable_name`. The TCP transport is imported
    dynamically, so the esbuild browser bundle stays free of node modules. `ws://` / `wss://` use `wsconnect` in
    browsers and node ≥ 22.
  - **Blobs**: the NATS Object Store protocol (meta with `Nats-Rollup: sub`, padded base64url names, 128 KiB chunks,
    `SHA-256=` digest) is implemented directly over the granted subjects. It is wire-compatible with Go's
    `jetstream.ObjectStore`, which the interop test proves in both directions.
  - **Durables**: all SDKs bind to an existing durable and create it only when missing. Re-subscribing with another
    start position no longer fails with "deliver policy can not be updated"; this fixed a bug the interop test found
    in the Go SDK. Leaving a loop is at-least-once: unsettled and prefetched messages are redelivered after `ack_wait`.
  - **Times** are integer nanoseconds in both SDKs (Python `int`, TS `bigint`), because `ce-time` and stream
    timestamps carry nanoseconds that `datetime` / `Date` would round.
  - The TS SDK builds with TypeScript 5.9.3, so `prepare` works for consumers on the current stable compiler; the
    dashboard uses TypeScript 7.
- **Consequences:** SDK behaviour around consumers is pulsed's code, not the libraries'. Library upgrades are checked
  by `make test-sdk-interop` (CI job `sdk`).

### ADR-0037 — Apache-2.0 license, public repository and documentation website — resolves R-01
- **Status:** accepted (2026-10-24, operator decision)
- **Context:** R-01 left the license open and the repository private. The operator asked for the repository to be public
  with a README, guides and a website like hallpass's.
- **Decision:**
  - License: Apache License 2.0 (`LICENSE`, `NOTICE`), the same as hallpass. The Python and TypeScript SDK packages
    declare `Apache-2.0`.
  - `github.com/aurimasniekis/go-pulse` is public. The image `ghcr.io/aurimasniekis/pulsed` is public once the first
    release is pushed; the deployment repository may still log in to GHCR, which is harmless.
  - The documentation website is built from `site/` (VitePress) and deployed to GitHub Pages by
    `.github/workflows/pages.yaml`. `docs/` stays the source of truth for contracts (GOAL, PLAN, DECISIONS, threat
    model, configuration contract); the website explains them for readers. Screenshots come from a throwaway stack
    with fictional data (`make screenshots`).
  - Example hostnames in the repository are `events.example.com` / `r.events.example.com`; the real deployment's
    names live only in the deployment repository.
- **Consequences:** Security reports go through GitHub private vulnerability reporting (`SECURITY.md`). Pushes to
  `main` run CI on GitHub, so PL-OPS-006..008 can be verified there.

### ADR-0038 — Dashboard users, TOTP and OIDC single sign-on, ported from hallpass — supersedes ADR-0008 — **security-relevant change (strengthening)**
- **Status:** accepted (2026-10-24, operator request: "implement same user/oidc … how hallpass is now doing")
- **Context:** The dashboard had no sign-in (`auth none`) and was reachable only through an SSH tunnel. The operator wants it on
  Cloudflare as well, with simple local users and OIDC, the way hallpass does it. Resolves R-02.
- **Decision:**
  - `internal/users` ports hallpass's operator auth: local accounts (Argon2id), TOTP with recovery codes, invitations, password
    links, server-side sessions with per-session CSRF tokens, recent-authentication checks, login throttling, `pulsed admin
    bootstrap|recover`. `internal/oidc` ports its SSO: PKCE, ID-token validation, (iss, sub) identities, JIT provisioning,
    group → role mappings, step-up, test logins and SSO-only enforcement. `internal/rbac` is the permission matrix. Rules in
    GOAL PL-USR-001..012. State lives in SQLite (migration 0008); secrets are sealed or MACed with keys derived from the master key.
  - **Roles** (operator choice: "four roles like hallpass"): administrator (everything), operator (runs the bus: clients, tokens,
    webhooks, streams, KV, bans, alerts, backups run; no users, SSO or restores), auditor (read everything including the audit
    log and users), viewer (dashboards and events). TOTP is mandatory for password accounts with the administrator or operator role.
  - **Every** admin operation is mapped to one permission in `internal/api/permissions.go`; a Huma middleware enforces it, plus
    the session's CSRF token on mutations and recent authentication where marked (credentials shown once, deletes, restores,
    user and SSO administration). `TestEveryOperationHasARule` fails on an unmapped or stale operation. There is no anonymous mode:
    `PULSE_AUTH_MODE` is refused at start.
  - **Exposure** (operator choice: configurable): the loopback admin listener stays. With `PULSE_ADMIN_PUBLIC=true` the dashboard is
    also served on the public listener (Cloudflare, AOP mTLS) on `PULSE_ADMIN_PUBLIC_HOST`: a separate hostname serves only the
    dashboard (and the API hostname then only the API), or the API hostname serves the dashboard for every non-API path. Sessions
    are bound to the listener that created them; cookies are `__Host-` and `Secure` on https. Failed public sign-ins feed the ban
    detector. SSO runs on one origin, `PULSE_ADMIN_URL` (the redirect URI is `<PULSE_ADMIN_URL>/auth/oidc/callback`).
  - **CLI** access uses personal access tokens (`pulse_pat_…`), accepted only on the loopback listener (a leaked token is
    useless without SSH), capped at request time by the user's current manual roles, and treated as recently authenticated
    because creating one needs a fresh sign-in with MFA.
  - Admin routes now have a fixed list of metric route labels: the admin API is reachable without a session on the public
    listener, so arbitrary path segments must not create label values.
- **Alternatives:** keep auth none behind Cloudflare Access (a second identity system, no roles or audit identities);
  OIDC only (no way in without an IdP, no break-glass).
- **Consequences:** The first administrator needs `pulsed admin bootstrap` after deploying. Dashboard sessions expire (idle
  30 min); sensitive actions ask for re-authentication every 5 minutes. The e2e suite signs in through the API in a global
  setup. `pulse` admin commands and `pulsed backup run` need a personal access token.

### ADR-0039 — User-facing docs stand alone; build-time planning material trimmed

- **Status:** accepted (operator request, 2026-10-24). Not security-relevant: no requirement, guarantee or default
  changes.
- **Decision:** the README, website, operator docs, deploy file comments and user-visible strings (errors, CLI help,
  OpenAPI descriptions, UI text) no longer cite requirement, ADR, review-item or milestone IDs or link to the planning
  documents; each reference is dropped or replaced by the explanation it pointed to. The README links to the website
  instead of the repository's docs folders and drops its status note; known limitations live on the website's security
  page. PLAN.md drops the per-milestone work-package plans (§5.1), the progress log (§5.3) and the commit workflow
  (§8, AGENTS.md is the source); the milestone status table is now §5. `docs/README.md` indexes the reference docs and
  lists the planning documents separately as internal.
- **Consequences:** code comments keep their IDs for traceability. GOAL.md, DECISIONS.md, THREAT_MODEL.md,
  TEST_STRATEGY.md, the status table and the acceptance checklist stay; the removed text remains in git history.

### ADR-0040 — Terraform provider in its own repository; admin API additions for declarative management

- **Status:** accepted (operator request, 2026-10-24). Not security-relevant: no requirement, guarantee or default
  changes; the new operations sit behind the existing permissions (ADR-0038).
- **Decision:** a Terraform provider (`aurimasniekis/terraform-provider-pulse`, terraform-plugin-framework, modelled on
  terraform-provider-porch) manages clients, HTTP tokens, streams, consumers, KV and object buckets, webhooks, alert
  rules, allowlist entries and bans, dashboard users, SSO providers and mappings and sign-in settings through the admin
  API. It authenticates with an administrator personal access token, so it works only on the loopback admin listener
  (on the server or through an SSH tunnel), like the CLI. Its acceptance tests run a real `pulsed` built from a pinned
  Pulse commit.
- The admin API gains what declarative management needs: `DELETE /clients/{id}` and `DELETE /tokens/{id}` remove a
  revoked (or, for tokens, expired) record so its name can be used again (the client's revocation stays in
  `client_revocations`); `GET`/`PUT /streams/{name}/consumers/{consumer}` read and create or update a durable pull
  consumer (refusing internal consumers and KV/object backing streams, and filters outside the stream's subjects);
  `GET`/`PUT /kv/{bucket}/config` and `/objects/{bucket}/config` read and update a bucket, whose DTOs now include
  `description` and `max_bytes`.
- **Consequences:** PATs stay loopback-only; running Terraform from CI therefore needs an SSH tunnel to the host.
  Allowing PATs on the public dashboard would be a separate, security-relevant decision (taken in ADR-0041).

### ADR-0041 — Network-restricted personal access tokens on the public dashboard host — **security-relevant change**

- **Status:** accepted (operator decision, 2026-10-26, choosing this over a separate mTLS automation listener and over
  keeping SSH-only access). Weakens PL-USR-012 ("accepted only on the loopback admin listener") for tokens that opt in.
- **Context:** Terraform runs in Atlantis, which cannot hold an SSH key to the host. Clients were created by an Ansible
  workaround that minted a one-day token on the host and called the loopback API.
- **Decision:**
  - A personal access token may name up to 16 source networks (`cidrs`), each at least /16 (IPv4) or /48 (IPv6), set
    at creation (Account page, `POST /account/tokens`, `pulsed admin token --cidr`) and shown in token lists. Stored in
    `user_tokens.cidrs` (migration 0009); existing tokens have none.
  - `PULSE_ADMIN_PUBLIC_TOKENS=true` (default false; needs `PULSE_ADMIN_PUBLIC`) makes the public dashboard host accept
    a token when the client address is inside one of its networks. The address is the edge's real client IP:
    `CF-Connecting-IP` only on AOP-verified connections from Cloudflare ranges (ADR-0031). Tokens without networks, and
    every token while the option is off, get 401 there as before.
  - A refused token on the public host is reported to the ban detector (source `admin_token`), like failed public
    sign-ins. Bearer requests skip CSRF and Origin checks as on loopback (they are not ambient credentials).
  - Everything else is unchanged: one role capped by the user's current manual roles, expiry at most 366 days, keyed
    MAC at rest, revocation, uses attributed in the audit log, a token cannot create tokens.
- **Alternatives:** an mTLS automation listener (client certificates from the internal CA on a new directly exposed
  port: stronger, but a new firewall opening, certificate issuance and rotation, and more provider configuration);
  keep loopback only (gives CI an SSH key to the host, a wider credential than an operator-role token).
- **Consequences:** a leaked token with networks is usable by anyone who can send traffic from those networks (e.g.
  other hosts behind the same NAT). Mitigations: narrow networks, the operator role for automation, short lifetimes
  where possible, revocation, the audit log and the ban detector. A changed egress address needs a new token: networks
  cannot be edited.

### ADR-0042 — Never-expiring narrow publish-only HTTP tokens — **security-relevant change**

- **Status:** accepted (operator decision, 2026-11-30, option A of the never-expiring-token question). Weakens PL-ING-001
  ("bearer tokens with grants, expiry and optional source CIDRs") for tokens that opt in and stay inside a narrow scope.
  Extended by ADR-0043: narrow `state` read grants also qualify.
- **Context:** phone and IoT publishers (e.g. iOS Shortcuts automations, small sensors) hold an HTTP token in a place that
  is awkward to update: every rotation means editing each device or automation by hand. With a mandatory expiry (at most
  3650 days) such tokens either expire unnoticed, silently dropping events, or are created with the maximum lifetime
  anyway.
- **Decision:**
  - `POST /tokens` accepts `never_expires: true`, exclusive with `expires_in_days` (both set: 422). The token is stored
    with a NULL `expires_at` (migration 0010 rebuilds `http_tokens` to make the column nullable; existing tokens keep
    their expiry) and stays active until it is revoked. Responses carry `never_expires: true` and omit `expires_at`;
    such a token cannot be deleted until it is revoked.
  - Qualifying scope, enforced by the server (`tokens.CheckNeverExpiresScope`), 422 otherwise: at least one grant;
    only `publish` grants (no `subscribe` or `request`); every subject has no `>`, at least 4 tokens, and starts with
    the literal tokens `evt.<domain>.<entity>`, so `*` is allowed only from the 4th token on. `evt.car.driving.*` and
    `evt.car.driving.started` qualify; `evt.>`, `evt.car.>`, `evt.*.*.*`, `evt.car.driving` and subjects outside
    `evt` (e.g. `_sys.alert.…`) do not. Source CIDRs stay optional.
  - HTTP token grants cannot be changed after creation (there is no update operation), so a never-expiring token cannot
    be broadened later; any future update operation must re-check the scope.
  - The `token.create` audit entry records `never_expires`.
  - Defaults are unchanged: without the flag a token expires after 365 days (at most 3650).
- **Alternatives:** keep mandatory expiry with the 3650-day maximum (the same practical exposure, but tokens still
  expire silently); allow never-expiring tokens with any grants (a leaked token could read events or publish anywhere
  forever); automatic rotation (the devices in question cannot fetch a new secret).
- **Consequences:** a leaked never-expiring token lets its holder publish forged events on its few subjects until the
  operator notices and revokes it; it cannot read events, send requests or publish elsewhere. Mitigations: publish-only
  grants on narrow subjects, revocation (immediate on the next request), the 401 ban detector against guessing, optional
  source CIDRs, last-use time and address on the token, and the audit log. Consumers of those subjects should treat
  them as coming from a device-class publisher. Documented in THREAT_MODEL T-29.

### ADR-0043 — States: event-derived values with protected and public HTTP reads — **security-relevant change**

- **Status:** accepted (operator decision, 2026-11-30, on the design in `docs/design/states.md`: the recommended
  defaults for its open questions, except the three changes A, B and C below). Weakens PL-ING-007 (every public API
  route needs a token) for public state reads, and ADR-0042 / PL-ING-001 (never-expiring tokens are publish-only) for
  narrow `state` read grants; makes state values readable from `EVENTS`.
- **Context:** the operator wants to answer questions like "am I driving right now?" or "how many spaces are active?"
  with one plain HTTP `GET`, from widgets, Shortcuts and scripts, either for anyone or for token holders. Nothing in
  Pulse serves a last value over HTTP: replay is oldest first, `$KV.>` is denied to clients and tokens, and the values
  wanted are derived (counters, aggregates over the last X minutes) rather than stored events.
- **Decision:**
  - A **state** is a named value (`car.driving`; 1–4 tokens of `[a-z0-9_-]+`, `pulse.` reserved) that pulsed derives
    from events matching 1–8 filters under `evt.>`, with sandboxed expr-lang rules (`set`, `clear`, `value`) over the
    event, the previous value (reducers) and up to 4 sliding windows of 60 buckets each (count, sum, min, max, avg,
    distinct over 1 min … 7 d) that decay at bucket boundaries without new events. TTL, backfill (`last`, `replay`,
    `none`) and window rebuilds keep it consistent.
  - Definitions, values, window buckets and the engine checkpoint live in **SQLite** (migration 0011, ADR-0024 holds).
    One ordered consumer on `EVENTS` evaluates every state; values and checkpoint commit in one transaction, so
    evaluation is exactly once and deterministic over crashes and restarts.
  - **Reads:** `GET /api/v1/states/{name}` and `…/{name}/value` on the public listener, answered from memory.
    *Protected* states need an HTTP token with a new grant action **`state`**, whose subject is one state name or a
    pattern with NATS wildcards, like publish grants (**operator decision A**); a valid token without a matching grant
    gets 404, like a request without an `Authorization` header (an invalid token gets 401 and feeds bans; the full matrix is in the design §6.3). *Public* states are readable **without a token**, only while the server runs with
    `PULSE_STATES_PUBLIC=true` (default false) and the state is marked public (re-authentication to set); misses are
    identical 404s, a dedicated 2 req/s per-IP limit applies, and responses are `no-store` for every cache.
    `state` grants are valid on HTTP tokens only and do not change NATS permissions.
  - **Never-expiring tokens** (ADR-0042) may also carry narrow `state` grants (**operator decision A**): a literal
    state name, or a pattern without `>` of at least 2 tokens whose first token is literal and not `pulse` (`car.*`). The publish rule
    is unchanged (literal `evt.<domain>.<entity>` prefix, at least 4 tokens, no `>`); `subscribe`, `request` and
    every other action still disqualify the token. A token with only narrow `state` grants qualifies.
  - **Change announcements:** each commit that changes a state publishes it once, with its latest value, on core NATS as `_sys.state.<name>`
    (`pulse.state.changed.v1`, not stored; `_sys.state.>` becomes grantable for `subscribe`), and, for states with
    `change_events` on (the default), **also stored in `EVENTS`** as `evt.pulse.state.changed.<name>` with the same
    versioned type and document (**operator decision B**), at most once per state per second (coalesced to the latest
    value), with `Nats-Msg-Id` `state-<id>-<revision>` and a re-publish of the latest value after a crash. Ordinary
    `subscribe` grants, hooks, replay and backups see them. `evt.pulse.state.>` is reserved for pulsed: fixed publish
    deny for every client, 403 on HTTP publish **and on the request bridge**, `publish`/`request`/`reply` refused as a grant (and any grant other than `subscribe` under `_sys.state.`), and refused as a hook or state filter subject; the engine skips it,
    so there is no feedback loop.
  - **Limits:** `PULSE_STATES_MAX` states, **4096 by default** (1 … 16 384, **operator decision C**), and
    `PULSE_STATES_MAX_WINDOWS` windows in total, 1 024 by default, with 8 filters, 4 KiB values and 4 windows per
    state, 256 distinct keys per window, expression limits (2 KiB source, 256 nodes, a VM memory budget, `now` and
    `repeat` disabled, literal regular expressions only, 64 KiB payload parse cap). Worst case at the defaults about
    92 MiB (64 MiB values and programs, 28 MiB windows; with the separate program budget of R-07, about 124 MiB), inside the pulsed memory budget; reported as metrics.
  - Admin API (`states.read`/`states.write`), dashboard page, Terraform resource; every definition change is audited
    with its full expressions.
- **What it weakens and what holds:** PL-ING-007 gains an exception for public state reads. PL-ING-001 / ADR-0042 gain
  `state` read grants on never-expiring tokens: a leaked one now also discloses the states it names, forever until
  revoked (still no events, requests or wide publishing). Protected state values become readable by `EVENTS` readers
  whose grants cover `evt.pulse.state.changed.<name>`, unless the state turns `change_events` off. G-1 holds: NATS
  permissions change only by the opt-in `_sys.state` subscribe grant and the new `evt.pulse.state.>` publish deny. G-5
  and G-6 hold (the routes sit behind AOP and the real-IP rules). "No anonymous dashboard" is unaffected.
- **Alternatives:** protected reads only (the operator wants public reads); a separate hostname or a Cloudflare Worker
  for public states (more infrastructure, same exposure); a KV bucket through the WebSocket proxy (weakens the `$KV.>`
  deny for every client); expiring tokens only for state readers (the devices in question cannot rotate); change
  notifications on core NATS only (the operator wants stored, replayable changes); a fixed limit of 100 states (too low
  for the operator's use).
- **Consequences:** a public state discloses its value and its transition times to anyone and is as trustworthy as its
  publishers; a public count also discloses the event rate on its subjects. Change events add up to
  `PULSE_STATES_MAX` events per second to `EVENTS` in the worst case. Requirements PL-STATE-001..018 in GOAL,
  threats T-30..T-38 in THREAT_MODEL (T-29 updated), obligations in TEST_STRATEGY, tasks S1–S12 in the design.
  The public read path does not ship before its read-matrix tests pass (S6). v0.1.9's release notes call out this
  change, including that existing `evt.>` subscribers, durables and outbound hooks start receiving
  `evt.pulse.state.changed.*` (up to 86 400 events per day per busy state); Go SDK subscribers receive them only
  once they configure the signing keys (see the amendment below), other readers at once. The change events are accepted at the
  default because a state value derives only from `evt.>` events plus time (T-37). Ticks, TTL sweeps and resets
  flush the pending window with its checkpoint and wait until the engine is caught up, so exactly-once holds. The
  `_sys.alert.` grant gap (every action allowed) is pre-existing; it is closed by making `_sys.alert.>` subscribe-only (see CHANGELOG, 0.1.9).
- **Amendment (2026-11-30) — change events are signed — security-relevant change (strengthening):**
  - Change events and `_sys.state` notifications are signed by pulsed with an Ed25519 key kept in the key set
    (`keys.enc`: created by `init`, added to an existing install at its next start, encrypted at rest and in backups
    like the other keys). Header `Pulse-State-Signature: v1;kid=<id>;sig=<base64url>` over
    `pulse.state.changed.v1`, the subject, the `Nats-Msg-Id` and the SHA-256 of the body, so a message only counts as
    a state change when it verifies, not because of its subject. The document carries the name and revision; readers
    keep the highest revision per state. Re-publishes after a restart or crash carry the same valid signature and stay
    de-duplicated; the start-up check counts a stored event as published only when it verifies.
  - Readers verify: pulsed's outbound webhooks skip state change events that fail verification; the explorer and the
    tail return `verified` for these subjects; pulsed watches `evt.pulse.state.>` and `_sys.state.>` and counts
    failures (`pulse_state_events_unverified_total{via}`, built-in alert `state_unverified`); the Go SDK gains
    `pulse.VerifyStateChange`, and Python/TypeScript helpers follow.
  - **The Go SDK verifies by default on every `Subscribe`** (typed handlers included), for `evt.pulse.state.>` and
    `_sys.state.>`, on the message's own subject and headers. Keys come from `pulse.StateKeys` (pinned, the
    recommended source for a remote client) or `pulse.StateKeysFunc` (e.g. `pulse.FetchStateKeys`, which reads
    the public keys endpoint of ADR-0045; prefetched at `Subscribe`, 10 s timeout, re-fetched only for an unknown key, at
    most once a minute). With no keys configured these events are dropped silently and `pulse.ErrStateKeysMissing`
    is reported once to `OnError`; so an existing SDK subscriber on `evt.>` starts receiving state change events
    only once keys are configured. `pulse.UnverifiedStateChanges()` opts out (inspection tools). A durable
    subscription terms an event that definitely fails (unsigned, malformed, bad signature). With `StateKeysFunc` it naks
    one it cannot judge yet (unknown key, keys not fetchable) for redelivery with backoff; with a static `StateKeys` list
    an unknown key is terminated and reported on every event, so pin the new key before pulsed rotates (rotation keeps
    the old keys listed). An ordered subscription drops and reports both.
    A public keys endpoint for remote clients is ADR-0045.
  - **The nak is bounded on every durable (2026-12-01).** A nak'd message stays ack-pending, and the server's
    MaxAckPending (1000) caps those per consumer: with a lasting key fetch failure, a mixed `evt.>` durable would stop
    delivering ordinary events too (confirmed with a backlog of 1100). So a durable subscription (whatever its filter) terms a state change event it cannot judge after `pulse.StateMaxDeliveries` deliveries
    (message metadata `NumDelivered`; default 10, about 8.5 minutes with the 1 s, 2 s, 4 s ... redelivery delay,
    enough for the one-minute key refresh and a pulsed restart), or at `MaxDeliver` when that is lower,
    read from the bound durable's server-side config after binding, not from the Subscribe options (the server would
    stop redelivering there silently). The bound is not limited to mixed filters: the filter a caller asks for may
    differ from the bound durable's real one, and an unbounded state-only durable can be parked for good by events it
    cannot verify. For a long key outage, raise it with `StateMaxDeliveries`. Each retry is reported as `ErrStateUnverified`; the term is reported exactly once, as the new
    `pulse.ErrStateDropped` (which wraps `ErrStateUnverified`), so `errors.Is` tells loss from retry. A terminated
    event is lost to that durable; to replay, read it again with a new durable (`Since`/`FromSeq`) once the key
    source works. This trades a possible loss after a long outage against a stalled consumer; it does not weaken
    verification, since an event is never delivered unverified.
  - Public keys: `GET /api/admin/v1/states/keys` under a new `states.read` permission (every role, as planned for the
    States admin API). Rotation keeps earlier public keys listed so history keeps verifying.
  - The reserved-subject publish deny and the grant, hook and filter refusals stay; nothing is relaxed.

### ADR-0044 — Response permissions name the requesters' inboxes; nats-server v2.15.3 — **security-relevant change (strengthening)**

- **Status:** accepted (operator, 2026-11-30).
- **Context:** a `reply` grant turned on NATS dynamic response permissions (`allow_responses`, `Resp` in the scope
  template). They let a responder publish to any reply subject it was handed, and the server evaluates them
  separately from the client's publish allow and deny lists.
- **Decision:**
  - Generated permissions never set response permissions. A client with `reply` grants may publish to `_INBOX_<id>.>`
    for each active client whose `publish` or `request` grants overlap a subject it serves, and to the request bridge's
    inbox (`_INBOX__bridge.>`). Every fixed deny (PL-AUTH-006) applies to every publish, responses included.
  - The HTTP request bridge uses its own NATS connection and a random reply subject per request.
  - nats-server is updated to v2.15.3, which refuses reserved JetStream subjects as reply subjects.
- **What it weakens and what holds:** nothing is weakened. G-1 now also holds for responses. A responder reconnects
  when the set of clients allowed to request from it changes (the PL-AUTH-009 mechanism).
- **Alternatives:**
  - keep response permissions and add denies: rejected, does not constrain response permissions;
  - a dotted inbox layout so one wildcard covers every inbox: breaks PL-SDK-007 for every SDK;
  - a separate account for clients: large; revisit later.
- **Consequences:**
  - GOAL PL-AUTH-005 gains "reply grants: requester inboxes".
  - TEST_STRATEGY PL-AUTH obligations gain the response-scope tests.
  - Release notes: responders answer only clients that hold a matching `request`/`publish` grant and use their Pulse
    inbox prefix.

### ADR-0045 — Public state signing keys endpoint — **security-relevant change**

- **Status:** accepted (operator approved it in the PR review). Adds an exception to PL-ING-007
  (every public API route needs a token), next to the public state reads of ADR-0043.
- **Context:** the keys that verify state change events were only at `GET /api/admin/v1/states/keys`, on the loopback
  admin listener behind an admin API token with `states.read`, a permission that also exposes every state value. A
  remote SDK client (which verifies by default since ADR-0043's amendment) had no way to fetch them.
- **Decision:** `GET /api/v1/state-keys` on the public listener, **without authentication**. It returns the same
  document as the admin route: `header` and `keys[]` with `id`, `algorithm` (Ed25519), `public_key` and `current`
  (the current key first, retired keys listed after it so history keeps verifying). Only public key material is ever
  in the response type. The existing public-listener protections apply (AOP, real-IP rules, bans, per-IP rate limit,
  `no-store`). `pulse.FetchStateKeys` reads it and no longer takes a token (its signature changes; it is unreleased).
- **Why no token:** the keys are public by nature; a token (any valid one) would add no confidentiality, would force
  every verifier to hold a credential it needs for nothing else, and a missing or bad token would feed the ban
  detector for a harmless read. A token-gated variant would not make the verification more trustworthy.
- **What it weakens and what holds:** anyone can learn the key ids and public keys, which they could not verify as
  coming from pulsed anyway; this discloses nothing secret and does not let anyone forge a signature. G-1 is
  unchanged. Trust in fetched keys is only as good as the TLS connection to the host, so pinning with
  `pulse.StateKeys` remains the safest source (ADR-0043 amendment).
- **Always on:** the endpoint is not gated by `PULSE_STATES_PUBLIC`; that switch guards state values only. S6 (the
  public state reads, `GET /api/v1/states/{name}`) must keep `/api/v1/state-keys` outside the read matrix. The route is
  `/state-keys`, not under `/states/`, because `keys` is a valid state name and must not collide with
  `GET /api/v1/states/{name}`. A garbage `Authorization` header is ignored: it gets 200 and does not feed the ban detector.
- **Alternatives:** any valid token (credential for nothing); a new read-only token grant (more surface, same data);
  keeping the admin route only (SDK clients cannot use it).
- **Consequences:** admin route unchanged. OpenAPI (public) regenerated; CHANGELOG, API and SDK docs updated.

### ADR-0046 — The tick latency gate measures twice before it fails

Status: accepted (proposed by the implementor; the operator confirms the bound handling before merge).

`TestTickLatency` (`make test-cost`) failed in CI on shared runners although main is unchanged: p99 218 ms and 186 ms
over 300 ticks, the test taking 31 s instead of about 12 s, and a re-run passed. Locally the median is about 28 ms, p99
about 41 ms (one maximum near 290 ms). At least four ticks over 100 ms in one run is sustained slowness of the runner,
not an outlier, so more samples or a different percentile cannot absorb it. The wall clock on a shared runner cannot be
made stable.

Options weighed: CPU time instead of wall time (misses the SQLite commit and fsync, which the bound of §5.7.5 covers);
a looser CI tail (relaxes the bound for good, and a 2x slowdown at p99 41 ms to 82 ms would then pass); a non-blocking
trend job (catches nothing); retrying once.

Decision: keep the bounds of §5.7.5 (p99 < 100 ms) and the median bound (< 50 ms) unchanged, and let the gate measure up
to twice, each on a fresh engine; it fails only if both attempts break a bound. A real regression shows in every
attempt (a 2x slowdown puts the median over the bound), a noisy neighbour rarely does twice in a row. The test
always logs median, p99 and max of every attempt (make test-cost runs with -v, so CI shows them on green runs too).

Measured margin (local, injected 2x slowdown; baseline median 28.7 ms, p99 37.9 ms): attempt 1's median was 51.9 ms,
3.8% over the 50 ms bound, so the injection measured 1.81x, and the median bound corresponds to 50 / 28.7 = 1.74x of the
local baseline. So a slowdown up to about 1.74x passes the median bound on attempt 1 and the gate stays green; the p99
bound (100 ms, 2.6x the baseline p99) does not catch it either. The median bound is
provisional: revisit it once the CI medians are visible in the green logs, and move it to the CI baseline if the runners
are slower than this machine. This is not a relaxation of a security requirement.
Cost: a failing gate takes up to twice as long.
Refined by ADR-0048: the gate's database is on a memory filesystem and its median is judged against a reference
operation run on the same machine.

### ADR-0047 — v0.2.0 dashboard design system: tokens, field order, status tones, drawer-vs-route, Settings split

Status: accepted (operator approved the mock-ups on 2026-12-10). Refines ADR-0014; not a security-relevant change.

- **Tokens.** Colours live in `web/src/theme/tokens.ts` and reach Mantine through `cssVariablesResolver`. Dark follows the
  sibling projects' ladder (canvas, sidebar, surface, hover, elevated); light is a matching ladder. Accent is indigo; four
  status tones (ok, warn, danger, info) replace the former seven ad-hoc hues. Font sizes 12/13/14/16/20, radii 4/6/8/10/12,
  action icons 28 px, sentence-case badges. `theme/contrast.test.ts` checks every text token against its surfaces (WCAG AA,
  4.5:1), including text over its own tint. Deviation from the mock-up: the light "ok" text is #036648 (the mock-up's
  #047857 is 4.4:1 on its own tint over the canvas); the filled solid stays #047857.
- **Field order.** The theme sets `inputWrapperOrder` to label, input, description, error, so helper text sits under the
  box and inputs in a row line up. A monospace field uses `className="mono"` on the field (the wrapper rule makes only the
  input mono); `ff="monospace"` stays valid on plain text but not on inputs.
- **Status colour.** Components name a tone (`ok`, `warn`, `danger`, `info`, `gray`), never a hue; `statusColor()` in
  `web/src/lib/status.ts` maps status words to tones.
- **Drawer or route.** A detail view is a *drawer* when it is a read-mostly peek at a row of a list the user keeps in view
  (a delivery log, a KV entry, a subject, a backup, a state). It is a *route* when the entity has its own sections or tabs,
  its own destructive or credential actions, or is something people link to (a client, a user, a stream). Forms that create
  or edit are modals. A drawer is never nested in another drawer; if it needs to grow tabs it becomes a route.
- **Settings split.** Settings has three tabs: *Preferences* (stored in this browser only: time zone, colour scheme),
  *Server configuration* (read-only effective configuration of pulsed) and *Single sign-on* (server, administrators).
  `/settings?tab=server` and `?tab=sso` select the latter two.

### ADR-0048 — The tick latency gate measures the engine on a memory filesystem, against a reference operation

Status: accepted (proposed by the implementor in the CI de-flake work; refines ADR-0046). Not a security-relevant change:
production code and its durability settings are unchanged.

ADR-0046's two attempts did not stop `TestTickLatency` failing on CI: run 48609403373 failed both attempts (median 36 ms,
p99 213 ms and 144 ms, max 242 ms), as did 46704815304 (median 36 ms, p99 139 ms and 151 ms). Green runs show medians of
23–30 ms and p99 of 26–42 ms. The failing runs' medians rose only about 20%, yet each attempt took twice as long, so the
extra time sat in a few very slow operations, not in the engine's work.

Splitting each tick at the start of its commit showed where the time goes. On the reference node's disk a tick is 24 ms
median: 1.8 ms of in-memory work (pruning 1 024 windows, evaluating 256 values) and 22 ms of commit, almost all of it
the device flush that `synchronous=FULL` waits for. The commit also held the whole tail (max 146 ms, work max 5 ms). On
tmpfs the same commit takes 9 ms and the tick 11 ms (p99 13 ms). A runner's disk that stalls for 100–300 ms puts those
stalls into the tick's p99, and a second attempt on the same disk stalls again. The gate was measuring the runner's
disk, not the engine.

Decision: the gate's database lives on a memory filesystem (`/dev/shm`, checked to be tmpfs; on other systems it falls back
to disk and says so in the log). Every SQLite statement, page write and fsync call still runs. Only the device's flush
latency is left out, and that is a property of the host's storage, not of the code. Two checks keep the gate from going
blind where the flush used to show a regression:

- **One commit per tick.** `tickLatencies` counts the commits of each tick (the engine's `commit:*` crash points) and
  fails on anything but one. A change that splits a tick into several transactions (several durable syncs in
  production) fails at once, whatever the disk. It is a count, so noise cannot affect it.
- **The median is judged against the machine, not in milliseconds.** The first attempt at this ADR moved the median
  bound to the tmpfs baseline (20 ms, then 25 ms). CI then showed that runners differ by 1.7× in speed: tick medians of
  15.3, 16.7 and 25.9 ms, each with a tight tail (p99 17, 21 and 31 ms; run 48640790422 attempt 2 failed 25 ms on a
  runner that was uniformly slower, not noisy). An absolute median bound cannot tell a slow runner from a regression.
  ADR-0046's 50 ms on disk had the same flaw, and did not catch an engine slowdown either: the in-memory work it was
  meant to guard was 2 ms of a 24 ms tick. So before each tick the gate now runs a reference operation (`tickRef`): in
  one transaction on its own tmpfs database, the same SQL shape as a tick's commit (prune and append a bucket in 1 024
  windows' rows, rewrite 256 values) plus JSON encoding of 256 values, with no engine code. The bound is on the ratio of
  the medians: tick ÷ reference < 4. On the reference node the ratio is 2.47–2.50 idle, 2.27–2.30 with the CPU
  shared 2× and 2.74–2.84 at 3×, while the medians themselves range from 11 to 31 ms. Injected CPU work in the engine's
  tick: about 1.7× (median 19.3 ms) gives 4.25 idle (fails) and 3.84 under 2× sharing (passes, just under). 2× (22.6 ms)
  gives 5.0 idle and 4.5 under 2× sharing (both fail). The p99 bound stays §5.7.5's absolute 100 ms (CI p99 on tmpfs:
  17–31 ms).

The gate keeps ADR-0046's two attempts. It still logs median, p99 and max of every attempt, now with the part before
the commit, the reference median and the ratio, so CI shows them on green runs too. The ratio bound of 4 is provisional:
revisit it if CI ratios turn out to differ from the reference node's. Cost: about 9 s per attempt on the reference node
(it was 12–28 s on disk).

### ADR-0049 — MCP server: streamable HTTP on the public listener, bearer tokens and OAuth for remote apps

Status: accepted (operator request for v0.2.0, 2026-12-10). **Security-relevant change**: it adds a new credential type
(OAuth access and refresh tokens for MCP apps), a new unauthenticated surface on the public listener (OAuth metadata,
registration, authorization and token endpoints) and an operator consent flow. It does not relax any existing
requirement: every MCP read passes the same grant checks as the token API. New requirements PL-MCP-001..008.

**Transport.** pulsed serves the Model Context Protocol (go-sdk, the library the sibling projects use) at
`/api/v1/mcp` on the public listener, as stateless streamable HTTP with JSON responses: every POST carries its own
credential, so there is no session to steal or pin to a replica. Off by default (`PULSE_MCP`), it needs the public
listener. The SDK's localhost DNS-rebinding guard is disabled because it rejects non-loopback Host headers behind the
edge; it is redundant here because every request needs a bearer credential in a header (a browser page cannot attach
one cross-origin without the token) and CORS answers `*` without credentials. The listener's route allowlist, per-IP
limit (20 req/s), AOP and ban feed apply unchanged.

**Identities and grants (least privilege).** An MCP caller is one of:

- an existing HTTP token (`Authorization: Bearer pulse_<prefix>_<secret>`), authenticated by the same code as the token
  API (hash lookup, expiry, revocation, source networks), with that token's grants;
- an OAuth connection: a registered app that an operator approved. The connection carries the natsauth grants the
  operator typed on the consent page, nothing else. Scopes are coarse requests (`events:read` → `subscribe` grants,
  `states:read` → `state` grants); a grant whose action no requested scope covers is refused, as are durable names,
  streams other than `EVENTS` and reserved subjects (the same validation as client grants), at most 32 grants. The scope
  table is the extension point for MCP 2/2; a new scope must map to an existing grant action and its checks.

Personal access tokens (dashboard credentials) are refused, so an MCP app never acts with an operator's dashboard rights.
Tools call the same functions as the HTTP API: `checkGrant` for `subscribe` on reads of events (403 text "no subscribe
grant") and `stateReads.resolve` for states (the same "not found" for missing and ungranted states). MCP 1/2 ships four
read-only tools: `whoami`, `list_states`, `read_state`, `read_events` (at most 50 events a call, cursor paging).

**OAuth 2.1 (authorization server inside pulsed).** Ported from go-playhead's design and kept to what remote MCP apps use:

- metadata: RFC 9728 protected-resource metadata at `/.well-known/oauth-protected-resource/api/v1/mcp` (and without the
  path), RFC 8414 server metadata; a 401 from the MCP endpoint names the resource metadata in `WWW-Authenticate`;
- RFC 7591 dynamic registration of public clients only (`token_endpoint_auth_method=none`, no secrets); redirect URIs
  must be `https`, or `http` on a loopback address; no custom schemes, fragments, credentials or non-ASCII; at most 5.
  Client ID metadata documents are not supported (deferred). `PULSE_MCP_OAUTH_REGISTRATION=false` closes new
  registrations (amended by ADR-0050: existing apps keep working);
- authorization code with PKCE `S256` only (no `plain`), exact string match of the redirect URI against the registered
  list, RFC 8707 `resource` (must be the MCP endpoint, else `invalid_target`), RFC 9207 `iss` on the redirect.
  Errors before the redirect URI is validated render a page on pulsed and never redirect;
- consent in the dashboard (`PULSE_ADMIN_URL` + `/connect`): the operator must be signed in (password or SSO, sign-in
  returns to the page), mutations carry the session's CSRF token and pass the same-origin check, approving needs
  `clients.write` and recent authentication; denying needs only a session. The page shows the app's self-asserted name
  as unverified and where it returns to;
- tokens: opaque 256-bit values (`pulse_oat_` access, `pulse_ort_` refresh), stored as SHA-256 only. The access token is
  bound to the MCP resource: the token API and the admin API do not accept it.

**Lifetimes.** Authorization request 10 min; code 1 min, single use (a second use revokes the connection, RFC 9700);
access token 1 h; refresh token 30 d, rotated on every use (reuse of a spent refresh token revokes the connection);
connection 90 d, after which the operator approves again. No token outlives its connection. Unused registrations beyond
100 make room by dropping the oldest unconnected ones; an hourly purge deletes expired rows.

**Revocation.** The app can revoke (RFC 7009, any token of the connection ends the connection). The operator can
disconnect a connection or delete an app on the MCP apps page (`clients.write`); both take effect on the next request.
A connection also stops working when the approving user is disabled or loses `clients.write`.

**Audit.** Every tool call writes `mcp.call` (target: tool; actor `token:<name>` or `app:<connection>`; result
`ok`/`denied`/`error`; details: via, tool, token or app, the subject or state asked for, the error), including
rate-limited and refused calls. OAuth writes `oauth.register`, `oauth.approve`, `oauth.deny`, `oauth.connect`,
`oauth.revoke` and `oauth.client.delete`. No token, code or verifier is ever logged.

**Rate limits.** Registration 10/h per address and 100/h overall; authorize 30/min per address; token 1/s (burst 30) per
address; revoke 30/min; tool calls 2/s (burst 60) per identity; plus the listener's 20 req/s per address. Invalid MCP
bearer tokens answer 401 `invalid_token` and feed the ban detector like the token API (`http_token`); a request with no token gets a 401
challenge without a ban feed, which MCP clients need for discovery.

**Deferred to MCP 2/2:** the full tool set (and write tools, which will need new scopes and their own review), client ID
metadata documents, per-app tool allowlists. The tool set and the review follow-ups are ADR-0050.

### ADR-0050 — MCP tools for events, publishing, streams, system and alerts; follow-ups to ADR-0049

Status: accepted (operator request for v0.2.0, 2026-12-10). **Security-relevant change**: it adds the first MCP tool that
writes (publishing), a new OAuth scope, and tightens the OAuth authorization server. It relaxes nothing: every tool
passes the checks of the HTTP API and no new credential type or grant action exists. Requirements PL-MCP-009 and
PL-MCP-010; PL-MCP-002, -004, -006 and -008 are refined.

**Tool set (twelve).** The four of ADR-0049 stay. New: `search_events`, `get_event`, `publish_event`, `list_streams`,
`stream_stats`, `system_info`, `list_alerts`, `alert_history`. `read_state` takes `verify`. Each tool is registered through
`addTool` (rate limit, metrics, `mcp.call` audit), calls the HTTP API's own functions (`checkGrant`, `stateReads.resolve`,
the query engine, `publishOne`, the overview and alert services) and has no grant action of its own. What each needs:

| Tool | Needs | Notes |
|---|---|---|
| `search_events` | `subscribe` grant covering the subject | The Explorer's engine: `since` / `until` (stream time, inclusive both ways), newest first by default, `type`, `contains`, `json_path` / `json_value`, cursor paging. 1–50 events a page (default 20); each payload is cut at 1 KiB and marked `data_truncated`; the raw headers are not returned. State change events carry `verified` (pulsed's Ed25519 signature checked against the state keys). |
| `get_event` | `subscribe` grant covering the event's subject | By sequence in `EVENTS`, payload cut at `max_bytes` (default 16 KiB, at most 64 KiB). The grant is checked after the read, and a missing event and one outside the grants give the same "event not found" (as states do), so sequence numbers do not reveal what exists. |
| `publish_event` | `publish` grant covering the subject | The token API's checks: reserved subjects (state changes, alerts, state notifications) are refused whatever the grants. Payload at most 64 KiB, `id` is the idempotency key (`Nats-Msg-Id`), source defaults to `mcp:<name>`. Not read-only, not destructive. `events:publish` is the scope; no connection holds it unless the app asked for it by name **and** the operator typed publish grants. |
| `read_state` `verify` | `state` grant; also a `subscribe` grant on `evt.pulse.state.changed.<name>` for the change | Returns the latest change event with `verified`; without the second grant only the state, with the reason. |
| `list_streams` | any `subscribe` grant | Only streams the grants name (`EVENTS` for apps), with totals. |
| `stream_stats` | `subscribe` grant on the stream | The Overview's KPIs: totals, events in the last hour and day, disk forecast. The subject, prefix and type rankings are left out: they would name subjects the grants do not cover. Totals are for the whole stream: a subscribe grant on a stream already lets the holder read its info with NATS `$JS.API.STREAM.INFO` (the same totals), so the tool shows nothing the grant does not. The subject index's cap is not returned (a setting, PL-MCP-010). |
| `system_info` | any identity | Version, readiness, uptime. No profile, Go version, addresses, certificates, CA or settings. |
| `list_alerts`, `alert_history` | `subscribe` grant covering `_sys.alert.>` | The subject pulsed publishes alert notifications on, which operators can already grant. Rules (without `last_error`, which can quote configuration), what fires, history (1–50 a page, `before_id` paging). Notifier settings are not returned. 503 "alert engine is not running" when it is off. |

The grant model is unchanged on purpose: dashboard permissions (`dashboard.read`, `system.read`) belong to operators, and an MCP
identity has none. Where the HTTP API has no grant-based equivalent (streams, alerts) a `subscribe` grant on the data the tool
describes stands in, and anything broader than that (settings, connection details, subject rankings) is not offered.
Not offered at all: stream, consumer, state, hook, alert-rule or client management, KV and object stores, the request
bridge, and anything that needs an operator's session.

**Scopes.** `events:read` (`subscribe`), `states:read` (`state`), new `events:publish` (`publish`). An authorization request
that names no known scope is offered the two read scopes only; publishing has to be asked for. The consent page already
lists scopes and takes grants per action; approval still refuses grants the app did not ask for, reserved subjects and more
than 32 grants. The MCP apps page lists the tools and what each needs.

**Context limits.** Pages are at most 50 events of at most 1 KiB of payload; one event is at most 64 KiB; list_states 200;
list_alerts 100 rules; alert_history 50. Cursors and `next` values are opaque; anything beyond the limits is a 422 naming it.

**Follow-ups to ADR-0049 (security review of PR 50).**

1. *Ban feed.* An OAuth access token that no row matches (malformed, never issued, purged) still feeds the ban detector like
   any bad bearer token. Revoking a connection keeps its token rows, and expired ones are purged a day after they expire, so a known token is never mistaken for a guess. A token that is known but expired, replaced by a refresh or revoked answers 401 `invalid_token`
   without a feed: a well-behaved app meets that every hour. (`oauth.ErrUnknownToken` vs `ErrInvalidToken`.) A refresh keeps the
   previous access token valid for 60 seconds (`oauth.RefreshGrace`) or until its own expiry, so calls in flight do not fail. Reuse
   of a spent refresh token still ends the connection and every token at once.
2. *Limiters.* The token, authorize, register and revoke limiters key IPv6 callers by /64, since one subscriber holds the whole
   prefix; each caller's bucket is checked before the shared ceiling, so a refused request never spends the ceiling and one
   prefix can use at most its own burst of it (30, then 1 a second against the ceiling's 10 a second).
3. *Pending requests.* Each app has at most 20 open authorization requests (429 `temporarily_unavailable` beyond), and expired
   undecided requests are deleted on every insert, not only by the hourly purge.
4. *Registration switch.* `PULSE_MCP_OAUTH_REGISTRATION=false` stops new registrations and removes the registration endpoint
   from the metadata; apps that registered earlier keep their connections, refresh, and can ask for approval again. To cut an
   app off, disconnect or delete it. This replaces the sentence in ADR-0049 that said it also stops existing apps' tokens.
5. *Refresh details.* A refresh needs `client_id` (every client is public), and its `scope`, when sent, must equal the
   connection's scope (order does not matter): this server does not narrow a connection's scope, and a request for anything else
   is `invalid_scope` rather than an answer that claims more than was asked.

**Resources.** The sibling projects (go-playhead, go-orbit) serve read-only MCP resources and no prompts; Pulse follows: `pulse://whoami`,
`pulse://states` (what `list_states` returns) and `pulse://guide` (static text). A read takes the same identity, per-identity rate
limit and audit record (`mcp.call`, tool `resource:<name>`) as a tool call and returns only what the matching tool would.

**Deferred.** Prompts, per-app tool allowlists, client ID metadata documents, and a `system`-style grant action that would let
an operator hand out stream or settings access to an app.

### ADR-0051 — A catch-up's hand-over runs the decay tick that is already due

Status: accepted (implementor, v0.2.0 hardening). Not a security-relevant change: no access rule changes, and no
window claims more history than before.

A catch-up that rebuilds windows sets their `complete_from` to the start of its read, engine time − range when it
started (§5.7.4). A value it re-derives (`replay`, `last` with a range) is last evaluated at the newest replayed
event's stream time. When a bucket boundary falls between that event and engine time, the window at the event's time
reaches back before `complete_from`, so the committed and announced value read `window.x.partial == true`; the
live engine's decay tick for the end of `partial` (§5.7.3) corrected it shortly after, as a second revision and a
second change event. Counts were right; the flag was transiently wrong (seen as a ~2% flake of
`TestBackfillEnableRebuildsWindows` under `-race`, made tolerant by PR #41).

Decision: when windows were rebuilt and the value was re-derived, the hand-over drops what left the windows by engine
time and, if something left or `partial` ended, evaluates `value` once as a decay tick at the latest such boundary,
exactly as `ticks` would, before it commits. The window-only case already re-evaluated at engine time (§5.7.4
*Window-only changes re-evaluate once*) and is unchanged.

Rejected: anchoring `complete_from` to what the value was evaluated against instead. The window at the last
replayed event's time genuinely covers time before the read started (for an old last event, arbitrarily far
before), so `partial` there is honest. Making it false would mean reading further back than the range or claiming
completeness for time that was never read.

Why this never claims completeness for time that was not replayed: `complete_from` and `partialAt` are untouched.
The tick reads the window at a boundary at or after the end of `partial`, where the window's lowest bucket starts at
or after `complete_from`; every event stored from `complete_from` up to the hand-over checkpoint H was read by the
catch-up, and everything after H goes through the live engine. The result is the value the live tick would have
produced (the window content at the latest boundary equals the content at engine time, §5.7.3), committed in the
hand-over's transaction instead of after it. Like the existing window-only re-evaluation, the tick time is engine
time without the sweep's consumer check (§5.5); while the engine lags, engine time is the newest processed stream
time, so no undelivered event can precede it.

Test: `TestBackfillHandOverRederivedValueAtEngineTime` moves the test clock 25 s past the events (10 s buckets), so
the old behaviour fails on every run (revision 2 or `[10,true]`); `TestBackfillEnableRebuildsWindows` asserts
`[n,false]` at once again.

### ADR-0052 — Saved Explorer views per user, in SQLite; a capped, audited event export

Status: accepted (implementor, v0.2.0). Not a security-relevant change: no access rule is relaxed, and the export
reads only what `GET /events` already returns to the same permission (`events.read`).

**Saved views.** Explorer views were kept in the browser (`localStorage`). They are now rows of `explorer_views`
(migration 0017) owned by the signed-in dashboard user: `id`, `user_id` (cascade on user delete), `name` (unique per
user, case-insensitive), the filter set as JSON (`stream`, `subject[]`, `dir`, `start_seq`, `to_seq`,
`start_time`, `end_time`, `type`, `header[]`, `contains`, `json_path`, `json_value`) and the relative range
`preset` (`24h`: opening the view recomputes the start, as before). `GET/POST /explorer/views`,
`PUT/DELETE /explorer/views/{id}` need `events.read`; every query filters on the caller's `user_id`, so another
user's view answers 404, never 403 (no existence leak). A view is validated with the same rules as `GET /events`
(header `key=value`, `json_path` with `json_value`, start not after end), so a saved view always opens. At most 50
views per user (422 beyond), a duplicate name answers 409. Views hold filters, not events, and are not audited.
Views left in a browser are offered for a one-time import (they are POSTed one by one, then removed locally); the tail
page's browser views are unchanged.

**Export.** `GET /events/export?format=ndjson|csv&max=N` plus the Explorer's filters streams the matching events,
paging the same query engine under its own budgets (50k messages, 64 MB, 3 s per page), and adds hard limits per
export: `max` events (default 10,000, at most 50,000), 1,000,000 scanned messages, 64 MiB of body and 60 s. At most
two exports run at once (429 otherwise). The first page is read before the response starts, so a bad request or a
busy engine answers with a status. A stopped export ends with a marker, because headers are gone by then and a
browser cannot read trailers: a final `{"_pulse_export":{"truncated":true,"reason","exported","last_seq","max"}}`
line (NDJSON) or `# truncated: reason=… exported=… last_seq=… max=…` line (CSV). A complete export has none. The
dashboard reads it and says why it stopped and where to continue (`last_seq`, with `start_seq` in the scan
direction). CSV (`seq, stream_time, subject, type, id, source, content_type, size, encoding, data`) prefixes cells that
start with `= + - @` or a control character with a quote, so a spreadsheet does not run payload text as a formula.
Every write to the client has a deadline (15 s, never past the time cap plus one write timeout), so a client that stops
reading is dropped after a failed write, ends the export with reason `write`, and gives its slot back. The byte cap is
checked after every event, not every page. Every export is audited as `events.export` (target: stream; format, events, scanned messages, bytes, whether and why
it stopped, and which filters were set, with payload filters reduced to a flag).

Rejected: an unbounded export (a stream can hold terabytes and a client can stall the engine), a cursor in the marker
(a stop mid-page has no cursor; `last_seq` resumes exactly), and HTTP trailers (invisible to `fetch`).

### ADR-0053 — Replaying stored events to an outbound webhook

Status: accepted (implementor, v0.2.0). **security-relevant change**: a new permission, `webhooks.replay`, lets an
administrator send stored event payloads to a hook's URL. It adds no new destination (only an existing hook's URL,
after the SSRF guard) and no new reader (administrators already read every event).

**What it does.** `POST /hooks/outbound/{id}/replays` starts a job that reads stored EVENTS matching a filter and
time range, **oldest first**, and POSTs each to the hook through the normal delivery path: the hook's current URL,
headers and secret (reloaded per event), the same `Pulse-Signature` (signed at send time, so a receiver's replay
window works), the SSRF-safe client and the delivery log. Only EVENTS are replayed (what a hook consumes). The hook is
never rewound: its consumer, its position and its pending count are untouched, and live deliveries continue beside
the job.

**Semantics.**
- *Filter.* The Explorer's: subjects, type, headers, payload substring, JSON path, stream-time range, sequence
  bounds. With no subjects the hook's own filter applies; with subjects, events outside the hook's filter are
  skipped and counted, so a hook never receives what it could not receive live. Undecodable events and state change
  events (`evt.pulse.state.>`) that fail signature verification are skipped and counted too.
- *Marking.* Each request carries `Pulse-Replay: true` and `Pulse-Replay-Job: <id>` (not covered by the signature,
  like every Pulse header but the signed body) and `Pulse-Delivery-Attempt`; each delivery-log row carries the job's
  `replay_job` (`deliveries.replay_id`), with the normal outcomes `delivered`, `retry`, `dead`. Receivers de-duplicate on
  `Pulse-Event-Id` as for any at-least-once delivery.
- *Retries.* Up to 3 attempts per event, waiting the hook's first backoff delays (1 s, 2 s); after the last, the
  event is `dead` for this job and the job goes on. 10 events in a row that no attempt delivered end the job as
  `failed`, so a wrong URL costs ten events, not the whole cap. The 12-attempt schedule and the dead-letter alert
  belong to live delivery.
- *Bounds.* `max_events` (default 1,000, at most 10,000; counts events sent or failed), `rate` (default 10, at most 50
  per second), 1,000,000 scanned messages and one hour per job; one running job per hook and two overall (409). The
  job reads through its own query engine (two parallel reads, the Explorer's budgets per page). A job that stops at the
  cap while more events match ends `completed` with reason `max_events`.
- *Control.* Jobs are rows in `replay_jobs` with live counters (scanned, sent, failed, skipped) saved at least every
  500 ms, read with `GET /hooks/replays/{job}` or `GET /hooks/outbound/{id}/replays` (`webhooks.read`).
  `POST /hooks/replays/{job}/cancel` stops one (events sent stay sent). Pausing or deleting the hook, a restart or
  shutdown also ends the job (a restart marks leftovers `failed`: "interrupted by a restart"). A paused hook refuses a
  new job (409). Deleting the hook deletes its jobs and log.
- *Access and audit.* `webhooks.replay` is held by administrators only (operators can read job progress). Not behind
  step-up: the destination is an already configured hook. Audited: `hook_out.replay` (job, cap, rate, which
  filters were set, never payload filter text), `hook_out.replay.cancel` and `hook_out.replay.end` (state, reason,
  counts).

Rejected: rewinding the hook's consumer (it would resend everything after the point to a hook that may be paused or
dead, and reorder against live events); a new `replay` delivery outcome (it needs a table rebuild and hides whether the
event arrived); an arbitrary URL for a replay (it would bypass the hook's secret and review).

Threat: an administrator, or a stolen administrator session, can copy event payloads to a hook URL. Mitigated by the
role, the per-job caps, the audit trail and the SSRF guard; the same session could already read and export them.

### ADR-0054 — State actions: webhooks and alerts on state changes through a transactional outbox; state history from change events — **security-relevant change**

- **Status:** accepted (operator decision, 2026-12-11: ideas 2 and 4 for v0.2.0; the design below is the recommended one).
  Adds a new way for state values to leave pulsed: to an outbound webhook endpoint and to the alert notifiers
  (Telegram, Discord). Nothing existing is relaxed.
- **Context:** the operator wants "home.door.front open for more than 10 minutes" to reach a phone or another service
  without a separate consumer that re-implements the state rules. Outbound hooks (ADR-0029) and alerts (ADR-0033)
  already deliver with retries, HMAC signatures, an SSRF-safe client, a delivery log, notifier rate limits and an alert
  history; the engine already commits values exactly once over crashes (ADR-0043).
- **Decision — trigger model:**
  - An **action** belongs to one state and is configured separately from its definition (table `state_actions`, at
    most 16 per state), so adding or changing an action never re-derives the value, bumps the definition's version or
    changes the Terraform resource. Deleting the state deletes its actions and their queued deliveries.
  - Triggers: `set` (cleared → set), `clear` (set → cleared), `change` (every committed change of `active` or the value,
    i.e. every revision) and `held` (the state has been set, with the same value, for `held_seconds`, 10 s … 7 d; it
    fires once per revision). An optional **condition** is a sandboxed expr-lang expression (the states sandbox and
    its limits, new kind `condition`, bool) over `state` (the new value: `active`, `value`, `since`), `prev` (the value
    before the change), `trigger` and `cause`. It is evaluated once, when the trigger matches; an error counts against
    the action and nothing fires.
  - A **target** is either an existing outbound hook (`webhook`, by ID) or the alert notifiers (`alert`, with a
    severity). A state that should do both gets two actions.
  - Causes that fire: `event`, `tick` (window decay), `ttl` and `reset` (an operator's reset is a real change now).
    Never `backfill`: a backfill, a catch-up hand-over or a re-derivation after a definition change never fires an
    action, and a `held` action does not arm for a revision a backfill installed.
  - An action fires only for changes made after it was created or last enabled (`armed_at`).
- **Decision — crash recovery, restarts and backfill:**
  - **Exactly-once enqueue, at-least-once delivery.** When an action fires, the engine writes a row to
    `state_action_outbox` in the same SQLite transaction as the values and the checkpoint. A crash before the commit
    loses the row together with the values; the engine replays the same events from the checkpoint and enqueues the
    same firing once. A dispatcher goroutine delivers the outbox and deletes a row only after its delivery succeeded
    or gave up, so a crash during a delivery delivers it again: receivers de-duplicate on `Pulse-Event-Id`
    (`act-<action>-<revision>`, with `-held` or `-resolved` appended for those), which is stable across retries and
    restarts.
  - **Historical changes never fire.** `set`, `clear` and `change` fire only when the change's engine time is at most
    5 minutes (`ActionMaxAge`) before the wall clock at the commit. A backlog processed after downtime (the engine
    lagging behind `EVENTS`) therefore records those firings as **skipped** instead of sending an hour-old "door
    opened"; a crash replay of an uncommitted window (seconds old) still fires, since nothing of it was sent.
  - **`held` timers are derived, not stored.** The engine's TTL sweep (every second while caught up, behind the sweep
    horizon check of §5.5) checks each `held` action against the committed value: set, `max(since, changed_at) +
    held_seconds` passed, and a revision newer than `held_rev` (the last revision the action fired for, committed with
    the outbox row). Nothing else is kept, so a hold survives a restart: if it is still in force at the first sweep
    after the start, it fires once, late; if the state changed meanwhile, it does not. `held` reports a condition
    that is true now, so it is not subject to the 5-minute age rule.
- **Decision — rate limiting and flapping:** each action has a `cooldown_seconds` (0 … 86 400, default 0): a firing
  within the cooldown of the previous one is recorded as **suppressed** and not sent. The outbox holds at most 10 000
  webhook rows and, as a separate budget, 1 000 alert rows, so a paused hook that fills its own budget cannot make
  alert actions drop; a firing that finds it full is **dropped**: it is counted in the action's `dropped` counter (shown in the
  Actions tab) and in `pulse_state_actions_total{outcome="dropped"}`, **not** in `fired`, and it starts no cooldown and
  marks no alert as firing. A **resolution is exempt from the cap only when its firing was queued** (now or earlier): there is at most one
  per queued firing alert, so resolutions are bounded by the number of actions, and an alert that did fire cannot stay
  firing forever because the queue was full. A firing dropped in a batch drops that batch's resolution of it too (no
  orphan resolutions), and drops are undone newest first so the cooldown clock ends where it started. Alert
  actions also pass through the notifiers' own token buckets and severity floors (ADR-0033). Counters per action (fired,
  suppressed, skipped, dropped, errors) and `pulse_state_actions_total{outcome}` show what happened.
- **Decision — dispatcher fairness:** a round of the dispatcher looks at the oldest rows of every (target, hook) group,
  not the oldest rows overall, so a paused or backing-off hook, however many rows it holds, cannot starve another hook or
  the alerts. Order is kept per group. A round that delivered nothing sleeps until the earliest `next_at` of the groups
  it could try instead of looping. An action whose outbound hook was deleted is listed as broken (`hook_missing`, "hook
  deleted" in the dashboard); its deliveries are dropped as `gone`, once each.
- **Decision — delivery:**
  - `webhook`: the outbound service delivers the action document through the hook's guarded HTTP client (the SSRF
    guard and `PULSE_OUTBOUND_ALLOW` apply unchanged), with the hook's URL, headers and secret (`Pulse-Signature` HMAC),
    the hook's backoff (12 attempts, 1 s … 1 h) and a dead letter after the last attempt. Every attempt goes into the
    hook's delivery log with sequence 0 and subject `evt.pulse.state.action.<state>` (never stored in a stream; the
    manual retry of a logged delivery refuses these). Deliveries of one hook keep their order; a paused hook holds its
    action deliveries; an action whose hook was deleted drops its queued deliveries as dead.
  - `alert`: the dispatcher writes an `alert_history` row (rule `state_action:<action>`, key the state's name) and
    deletes the outbox row in one transaction, then publishes `_sys.alert.state_action:<action>` and hands the message to
    the notifiers, as built-in alerts do: the history is exactly once, a notification is best effort (in-memory queue).
    An alert action with trigger `set` or `held` stays **firing** until the state's next change, which records
    `resolved` (without a cooldown or condition).
  - Document `pulse.state.action.v1`: the action (ID, name, trigger), the state (name, `active`, value, `since`,
    `changed_at`, revision, cause, the triggering event's sequence), the previous `active` and value, `held_seconds` and
    the firing time. It never carries the source event's payload, subject or ID.
- **Decision — state history:** the state detail page shows a timeline of the state's past values read from its
  change events in `EVENTS` (`evt.pulse.state.changed.<name>`), newest first, paged, with a time range, through the
  explorer's query engine and budgets (`GET /states/{id}/history`; needs `states.read` and `events.read`). Each entry
  says whether its signature verifies; unverified ones are marked, not hidden. With `change_events` off the response
  says so and the page explains that there is no history to show. Change events are coalesced (at most one per second
  per state), so the timeline can miss intermediate values; it is not a second store.
- **Security review:**
  - Reading actions needs `states.read`. Creating, changing or deleting one needs `states.write` **and** the
    target's write permission: `webhooks.write` for a webhook action, `alerts.write` for an alert action. A
    `states.write` holder alone cannot send state values to an endpoint. Every change is audited with the full
    condition (`state.action.create`, `.update`, `.delete`).
  - **Protected states:** an action sends the value of a protected state to the hook's endpoint, or to the chat
    providers behind the notifiers. Turning `include_value` off (default on) sends the document without `value` and
    `previous.value`, and alert summaries without the value. A `webhooks.write` holder could already route
    `evt.pulse.state.changed.<name>` (the same values) to any endpoint the SSRF guard allows, so webhook actions add no
    new reader; alert actions add the chat providers, which the operator configured from files. Public states change
    nothing here.
  - The webhook payload is signed by the hook's secret like every delivery; the condition runs in the expression
    sandbox with its cost budget and deadline; an action cannot name a URL, only an existing hook.
- **Alternatives:** actions inside the state definition (couples deliveries to re-derivation and the definition
  version); outbound hooks filtered on `evt.pulse.state.changed.<name>` (already possible, but coalesced, no
  `held`, no condition, no alerts, and they replay history after a hook is created with an earlier start); publishing
  action events into `EVENTS` for hooks to pick up (stores another copy of protected values and needs a hook per
  action); firing in the commit's goroutine (blocks the engine on HTTP); exactly-once delivery (impossible over HTTP;
  receivers de-duplicate on the event ID).
- **Consequences:** a `held` firing is at most about one sweep interval (1 s) late while pulsed runs, and late by the
  downtime after a restart. After more than 5 minutes of downtime, `set`/`clear`/`change` firings from the backlog are
  skipped, and a hold that ended during the downtime never fires. A failing hook delays its later action deliveries as
  it delays events (ADR-0029). Requirements PL-STATE-019..022, threat T-46, migration 0018.

### ADR-0055 — MCP tool allowlists per app and token, prompts, and tombstones for a deleted app's tokens

Status: accepted (operator request for v0.2.0, 2026-12-11; the follow-ups deferred by ADR-0049 and ADR-0050).
**Security-relevant change (strengthening)**: an operator can narrow what an MCP identity may do, and a deleted app's
tokens stop feeding the ban detector. Nothing is relaxed: no scope, grant action or credential type is added, and every
tool still runs the HTTP API's grant checks. New requirements PL-MCP-011..013.

**Tool allowlists.** Each OAuth app (`oauth_clients.tools`) and each HTTP token (`http_tokens.mcp_tools`) has an optional
list of MCP tool names; `NULL` means every tool, so existing apps and tokens behave as before. The list only narrows:

- `tools/list` hides the tools outside the list (a receiving middleware on the SDK server filters the result per identity);
- every `tools/call` checks the list in `addTool`, after the rate limit and before the tool runs, whether or not the app saw
  the tool listed. A refused call answers a tool error ("this connection may not use the tool …"), is audited as
  `mcp.call` with result `denied` and counts as `denied` in `pulse_mcp_tool_calls_total`;
- resources follow their tool (`pulse://whoami` → `whoami`, `pulse://states` → `list_states`; `pulse://guide` is static
  text and always offered), both in `resources/list` and on `resources/read`;
- `whoami` reports the list when there is one, so a model knows why a tool is missing.

The list is read with the credential on every request (the endpoint is stateless), so a change applies from the
identity's next call. It is per app rather than per connection: a reconnection after the 90-day connection lifetime
keeps the operator's restriction instead of silently widening it. The consent page shows the app's current list (every
tool for a new app) and can change it with the approval (`tools` on `/mcp/requests/approve`; absent keeps it). The MCP
apps page edits it for apps (`PUT /mcp/apps/{id}/tools`) and for active HTTP tokens (`PUT /mcp/tokens/{id}/tools`); both
need `clients.write`, take `{all: true}` or `{all: false, tools: [...]}` (at least one known tool name; unknown names are
422), and are audited (`oauth.client.tools`, `token.mcp_tools`, with the previous and the new list; `oauth.approve` records
the list in force). A token's list changes nothing on the token API. The server's tool catalog
(`mcpToolCatalog`, kept equal to the registered tools by a test) is what the dashboard offers and what names are checked
against.

**Prompts.** Three prompt templates: `summarize_events` (subject, optional since and until; uses `search_events`),
`state_changes_today` (state name, optional since, default midnight UTC; uses `read_state` and `search_events`) and
`explain_alert` (optional rule; uses `list_alerts` and `alert_history`). A prompt returns text only and grants nothing:
whatever the model does next is a tool call with its own checks. An identity sees a prompt only if its allowlist covers
every tool the prompt uses, and `prompts/get` refuses it otherwise. A get takes the per-identity rate limit and is
audited like a tool call (`mcp.call`, tool `prompt:<name>`, target the subject, state or rule). Arguments are plain text
of at most 256 bytes without control characters or backticks; times are RFC 3339. The sibling projects serve no prompts
(ADR-0050); Pulse now does, because the operator asked for them.

**Tombstones for a deleted app's tokens.** Deleting an app cascades to its connections and token rows, so its tokens
became values no row matches, and a deleted app that kept calling fed the ban detector as if it were guessing tokens
(ADR-0050 follow-up 1 kept revoked connections' rows for this reason, but deletion removed them). `DeleteClient` now
copies the SHA-256 of each of the app's tokens into `oauth_token_tombstones` with the token's own expiry in the same
transaction. `Authenticate` checks the tombstones when no token row matches and answers `ErrInvalidToken` (401
`invalid_token`, no ban feed), exactly as for a revoked connection. The hourly purge deletes a tombstone a day after its
token would have expired, the same retention as token rows, so the table is bounded by the tokens the app held (at
most 31 days for a refresh token). A refresh with a deleted app's refresh token is `invalid_grant` as before (the token
endpoint never feeds the ban detector). The `oauth.client.delete` audit record counts the tombstoned tokens. Deleting an
HTTP token is unchanged: only revoked or expired tokens can be deleted, and their later use feeds the detector as on the
token API (ADR-0031).

### ADR-0056 — Deleting events by subject filter, with exactly-once rollup and subject index corrections

Status: accepted (implementor, v0.2.3; operator request). **Security-relevant change**: a new permission,
`events.delete`, lets an administrator delete stored events from `EVENTS`. Clients keep no purge right (the NATS
grants are unchanged); the only path is the admin API, behind the administrator role, a recent sign-in with the second
factor, a typed confirmation and the audit log. New requirement PL-BUS-010.

**API.** `POST /events/delete?confirm=<filter>` with `{filter, before?, keep?, all_events?}` deletes the events of
`EVENTS` matching `filter` (NATS wildcards; the first token must be `evt`), either all of them, those stored before
`before`, or all but the newest `keep` of each subject (`before` and `keep` exclude each other). `confirm` repeats
the filter, as the other destructive calls repeat a name. A filter with only wildcards after `evt` (`evt.>`,
`evt.*.>`, …) matches every event and also needs `all_events: true`. `POST /events/delete/preview` takes the same body
and answers what would be deleted without reading a message: per-subject counts from the stream info's subject filter,
`keep` from those counts, and a time cutoff by mapping the time to a sequence (a short-lived consumer started at that
time) and subtracting the matching events at or after it (another consumer's `num_pending`). With a cutoff, only the
total is exact; subjects list their stored events. The preview needs `events.delete` but no recent sign-in. Both run
synchronously; the deletion continues if the client disconnects. Audit: `events.delete` with the filter as target and
`before`, `keep`, `deleted`, `subjects_removed`, `batches`, `complete` and the error when one stopped it. A
`events.delete.start` record (actor, filter, `before`/`keep`, `all_events`, previewed count) is written before the first
batch, so a crash or shutdown mid-deletion still leaves who asked for what.

**Why correct the rollups at all.** The rollups (ADR-0020) count what arrived, and retention (`max_bytes`) already drops
old events without touching them, so the charts keep showing traffic that is no longer stored. A deliberate deletion is
different: the operator wants the data gone, including from the subject tree and the per-subject counts. Corrected
rollups equal what a fresh count of the remaining events would give, for the deleted events (events dropped by retention
earlier stay counted, as before).

**Mechanism.** One deletion at a time (`ErrPurgeBusy`, 409); it also takes the backup service's lock, so it never
overlaps a backup, prune or restore (409 either way): a backup reads sequence windows that a filtered purge changes, and a
restore with `replace` recreates the stream.

1. *Freeze the counted range.* The stream's rollup worker is stopped after its final flush and kept stopped (the
   minute's stream sync skips a paused stream) until the deletion ends. Its checkpoint C is then fixed: events up to C
   are counted, later ones are not, and none of the later ones that the deletion removes will ever be counted.
2. *Plan.* The stream's last sequence L bounds the deletion (events published meanwhile are never touched); with
   `before` the bound is the first sequence stored at or after that time. `keep` becomes a per-subject quota (stored
   − keep) taken from the oldest events.
3. *Scan in batches.* One headers-only ordered consumer reads the matching events oldest first (the rollup worker's own
   read, so sizes and types are measured identically). A batch ends at 5,000 deleted events or 50,000 distinct rollup
   rows to correct, which bounds memory and each transaction. For each deleted event the batch records an idempotent
   purge request — subject (the filter, or the exact subject for `keep`) and an exclusive sequence bound just past the
   event — and, only when its sequence is ≤ C, its decrements: every rollup row it was counted in (minute, hour and day;
   total, type and prefix depths, as the worker counts) and its subject's messages and bytes.
4. *Journal, purge, correct.* The batch is written to `event_purge_batches` (one row per stream) in its own
   transaction. Then the purge requests run (`$JS.API.STREAM.PURGE` with `filter` and `seq`). Then, outside any
   transaction (no network I/O in write transactions, ADR-0024), a message get (GetMsg, by subject) finds the oldest event left of each
   corrected subject. Finally one transaction decrements the rollup rows (a row that reaches zero is deleted), deletes
   the subject index rows of subjects with no event left and lowers the others' counts and sets their `first_seen` to
   the oldest remaining event, and deletes the journal row. The in-memory minute cache is lowered after the commit.
5. *Resume.* The worker restarts from C and counts the remaining events after C.

**Crash safety.** A purge request deletes matching events below its bound, so repeating it is a no-op. The corrections
commit in the same transaction that deletes the journal row, so they apply once. A crash before the journal row
commits changes nothing. A crash after it, before or after the purge, leaves the row: at the next start, the worker
first finishes it (repeats the purges, looks up what is left, applies the corrections, deletes the row; audited as
`events.delete.recover` by `system`) and only then counts again from C. Since nothing counts between the journal write
and the recovery, an event deleted after C is never counted and an event up to C is decremented exactly once. A
deletion that fails or crashes stops after the batch in flight; earlier batches are complete, later ones never started,
so running the same request again finishes it. A scan that ends early (the server stops answering while events to
delete are still pending, or a `keep` quota is unmet) returns `ErrPurgeIncomplete` (504, audit result `error`,
`complete: false`) after correcting the batches already deleted; the same request finishes it. If a recovery cannot finish (NATS unreachable), the worker does not
start and the minute's sync retries it; the charts lag but do not go wrong. Tests (`internal/rollup`) compare the
corrected tables with a fresh count of the remaining events after a deletion by filter, by wildcard, with a cutoff,
with `keep`, with events the worker had not counted yet, and after a simulated crash at each point.

**What else derives from EVENTS.**
- *States* keep their values and windows: they are computed results, and a deleted event can no longer be read to
  undo it. A later backfill or reset reads only what is left. State history (ADR-0054) reads change events from EVENTS, so
  deleting `evt.pulse.state.>` events deletes that history.
- *Consumers* (outbound hooks, clients' durables): JetStream adjusts their pending counts; an event deleted before a
  consumer delivered it is never delivered. Replays (ADR-0053) and the Explorer read what is stored; the Explorer keeps
  no cache (its cursors carry sequences, which still work).
- *Backups*: older backups keep the deleted events until retention prunes them. A filtered purge removes events inside
  sequence windows, so those windows' chunks are uploaded again at the next backup.
- *Subject JSON keys* of a removed subject go with its index row; a surviving subject keeps its sample until the next one.
- *Rollups of events dropped by retention earlier* stay counted (unchanged behaviour); the subject index keeps a row
  while any event of the subject is stored.

**Limits.** `keep` is computed when the deletion is planned: if retention removes old events during a long deletion, fewer than N may remain of a subject. The subject index is capped (PL-ROLL-004) and `subject_overflow.dropped` is not decremented, so "equals a fresh count" holds within the index cap. The rollup worker of EVENTS is stopped during a deletion, so the live charts and the subject tree lag until it
ends and the worker catches up; a deletion of millions of events reads their headers once (about the cost of a rollup
catch-up) and issues one purge request per batch, or one per subject per batch with `keep`. With a time cutoff, events
are compared by stream time, as JetStream stores it.

Rejected: rebuilding the rollups of the affected subjects or time range afterwards (needs a rebuild mechanism pulsed does
not have, and rows mix subjects at the prefix and total dimensions, so a partial rebuild still needs the per-event
decrements); one purge without a journal (a crash between the purge and the correction loses the information needed to
correct); NATS `keep` with a wildcard filter (it keeps the newest N across the whole filter, not per subject); allowing
operators (`streams.write`) to delete events (history is the bus's record; administrators only, like restores).

Threat: an administrator, or a stolen administrator session with a fresh second factor, can destroy event history.
Mitigated by the role, step-up with MFA, the typed confirmation, the `all_events` guard, the audit record and backups
(deleted events stay in earlier backups).

### ADR-0057 — `pulseoutbox`, an outbox adapter in a nested Go module

Status: accepted (implementor, 2026-12-26; another project's request). New requirement PL-SDK-008.

`pkg/pulse/pulseoutbox` makes a `pulse.Client` a `natsoutbox.Conn` (github.com/aurimasniekis/go-x). It is a module of its
own because natsoutbox would raise the versions of nats-server and other modules in the root `go.mod`, which `pulsed`
is built from. It requires a released go-pulse, has no `replace` directive or `go.work`, and is tagged
`pkg/pulse/pulseoutbox/vX.Y.Z`, apart from the `v*` server releases. Root `./...` skips it, so the Makefile and CI run
lint, vet, race tests and govulncheck in it too; `make build` now describes the version from `v*` tags only.

**Mapping.** The package documentation is the reference. The choices it makes: a payload that is valid JSON is
`application/json` unless a `content-type` header says otherwise; a `ce-time` header that is not RFC 3339 is a
permanent error rather than silently replaced by the publish time; an empty message ID is a permanent error, as a
random one would defeat de-duplication; `Nats-Msg-Id` and `ce-type` headers are ignored; `pulse-blob*` headers are a
permanent error, as an outbox message carries no checked blob reference.

**Secrets.** Errors whose text holds credentials are replaced by a redacted stand-in that answers `errors.Is` but has
no `Unwrap` or `As`. A connect error for a URL with user info keeps none of the original text, because URL parse and
dial errors quote parts of a password that no pattern recognizes.

## 2. Open review items

| ID | Item | Default until decided |
|---|---|---|
| R-01 | ~~License for the repository.~~ Resolved by ADR-0037: Apache-2.0. | — |
| R-02 | ~~Central SSO provider and claims mapping.~~ Resolved by ADR-0038: any OIDC provider, configured in the dashboard. | — |
| R-03 | Cloudflare plan upgrade (more WAF rules, rate-limit periods, IP lists). | Free plan limits (see events-wan-lt). |
| R-04 | Off-site copy of age identities. | Operator keeps identities offline. |
| R-05 | Scope `subscribe` grants' `CONSUMER.INFO`/`MSG.NEXT`/`$JS.ACK` to consumers the client created (today `.<stream>.*`), e.g. client-prefixed ephemeral names in their own token. Found while writing the security page (THREAT_MODEL T-12). | Guessing another client's durable needs its 80-bit random client ID. |
| R-06 | A confirmation path for shrinking `EVENTS` (PL-BUS-001). `pulsed serve` always refuses a lower `PULSE_EVENTS_MAX_BYTES` and the dashboard cannot edit managed streams. | Keep the current size; shrink only with the nats CLI as the APP account, after a backup. |
| R-07 | States memory worst case (PL-STATE-018, docs/design/states.md §5.5): compiled expressions measured about 97 KiB each at the 256-node cap (1.6–9 KiB for typical ones), so a state whose up to 15 expressions are all near the cap holds far more than the assumed ≤ ~16 KiB, and 4 096 such states would not fit the pulsed budget (PL-OPS-009). Found in S4W. | **Resolved (operator decision, 2026-11-30): a configurable global budget.** `PULSE_STATES_MAX_PROGRAM_BYTES` (default 64 MiB, 1 MiB … 4 GiB) bounds the estimated size of all compiled expressions; `Service.Create`/`Update` check it in the transaction that checks `PULSE_STATES_MAX` and refuse with 422 naming the setting. The estimate is deterministic, not a heap measurement: 512 B + 640 B per AST node + 3 B per string-literal byte (fitted: 3.5 KiB for 7 nodes, 37 KiB for 71, 99 KiB for 179, 118 KiB for 241; a literal-heavy source is not over-counted by its length), plus for each `matches` pattern an upper bound of the compiled regexp derived from its `regexp/syntax` program, not fitted: 1.5 KiB + 16 B per pattern byte + 40 B per instruction slot + 4 B per rune of the class tables (each backing array once, at its capacity, so a case-folded literal is not summed per instruction) + 112 B per distinct backing array of at most 2 runes (a single rune or small class is a slice of the Rune0 array inside its syntax.Regexp, which the program keeps alive whole: `a.a.…`, `(?i)k.…`, `a\b…` held 1.5× the earlier bound), and for a pattern anchored at the start 96 B per instruction + 14 B per rune of the one-pass copy, bounded by summing for every instruction the rune sets of the consuming instructions reachable from it without consuming input (sound for any alternation structure: the one-pass merge refuses overlapping sets and Go's rewrite only shortens those paths). Hard limits at definition time, checked before expr-lang compiles any pattern (its type checker compiles patterns before the patcher runs): 1 000 instructions per pattern and 2^19 runes of tables, one-pass copies included, per expression; from them one expression is estimated at most `expr.MaxEstimateBytes` ≈ 18.6 MiB. Three review rounds of PR 29 beat the fitted regex terms (instruction count, then class tables, then one-pass copies: 52 × `^(?i)[\pL\pN\pS]{990}$` estimated 3.5 MiB, heap 509 MiB, now refused; `(?i)k`×600 over-counted at 2 MB, now 39 KB for 28 KB held); tests check the estimate is at least the measured heap for adversarial patterns (`expr.EstimateBytes`, stored per state in `states.program_bytes`, no source-keyed cache). Lowering the budget deletes nothing, it blocks creating states and updates that grow expressions, and warns at start. `pulse_state_memory_bytes` uses the same estimate. Not a relaxation of any security requirement. |
