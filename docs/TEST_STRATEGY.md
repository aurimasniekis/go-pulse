# Pulse — Test Strategy

> Status: established at M0 (2026-10-23).

## 1. Layers

| Code | Layer | Tooling | Runs in |
|---|---|---|---|
| U | Unit | `go test`, vitest | `make test`, `make web-test`, CI |
| I | Integration with an embedded NATS server booted from the generated `nats.conf` (`internal/testutil/natstest`) | `go test -race` | `make test`, CI |
| E | Browser E2E | Playwright against `make dev-up` | `make e2e`, CI e2e workflow |
| C | Static checks | golangci-lint, go vet, govulncheck, gitleaks, tsc | `make check`, CI |
| S | Spike / performance | `cmd/pulse-spike` (M2), recorded in SIZING.md | manual, recorded |
| R | Restore drill | Go test on embedded NATS through the real backup pipeline (`TestRestoreDrill`); S3 path covered by `make test-s3` | `make drill`, release gate |
| X | External verification | `events-wan-lt/scripts/vm-verify.sh`, real Cloudflare | manual, recorded in PROGRESS.md |

## 2. Obligations per area

| Area | Required layers |
|---|---|
| PL-KEY, PL-AUTH | U (generator tables, sealing, wrong key) + I (creds connect, AUTH.ERR, revoke → disconnect, restart persistence) + I (responses limited to requester inboxes; fixed denies hold for responses; JetStream reply subjects refused; responders reconnect when their requesters change) |
| PL-BUS, PL-ENV | U (subject grammar, envelope round trip, conformance vectors) + I (EVENTS ensure, dedupe, replay by time) |
| PL-DB | U/I (pragmas on every connection, migrations, lock contention, prune) |
| PL-EXP | Table-driven I tests for each read mode, cursor tampering, budgets |
| PL-ROLL | I (exactly-once over crash/restart, dimension counts, forecast math U) |
| PL-EDGE | I (AOP with a locally generated CA and client cert, real-IP rules, XFF rewrite, route allowlist) + Docker ACME test against pebble/challtestsrv with a real nats-server (`make test-acme`) + X |
| PL-BAN | U (windows, escalation, never-ban) + I (advisory → ban) + Linux-only nft test (privileged container) + X |
| PL-HOOK | U (GitHub/Stripe doc vectors, HMAC, tolerance) + I (dispatcher retries against httptest, SSRF dialer) |
| PL-OBS | U (route labels, notifier payloads/limits/secrecy, rule validation) + I (alert transitions on SQLite, alert events on NATS, /metrics scrape of a running app) + E (Alerts and System pages) + X (live Telegram/Discord) |
| PL-STATE | U (expression sandbox limits with one test each and a fuzz target, `coverFilters` tables incl. the 256-subject cap, §4.1 semantics and the four value shapes as tables, never-expiring `state` grant scope (incl. `pulse` as first token refused), change-event coalescing, limits from config) + I (embedded NATS: exactly once over crash and restart, backfill and catch-up hand-over with concurrent publishes, TTL, reconfiguration, ticks with a fake clock, `_sys.state` and `evt.pulse.state.changed` publishing after commit incl. re-publish after a crash, change events verify (signature tables incl. rotation; signed and exactly once over restart, crash and key rotation; unverified ones skipped by webhooks, marked in the explorer and tail, counted and alerted; an existing key set gains the key at start), the `evt.pulse.state.>` publish deny for clients, HTTP publish and the request bridge, `_sys.state.` subscribe-only grants, crash injection between a pending event window and a tick, TTL sweep or reset, no catch-up tick before the backlog is drained, a catch-up over the 200 000 cap keeping the newest events; the read matrix (design §6.3: state × no header, invalid token, valid token without grant, with grant × switch) with headers and byte-identical 404s) + S (tick latency and memory at the default limits) + E (States page, `state` token grant, public read) ; actions (ADR-0054): I (each trigger, cooldown, held across restart, exactly-once enqueue over a crash, backfill and backlog not firing, dispatcher order, pause and deleted hooks, webhook HMAC and SSRF guard, alert history and resolution, permissions per target) + E (Actions and History tabs) |
| PL-MCP | U (registration and redirect validation, PKCE, code single use and replay, refresh rotation and reuse, expiry, revocation, wrong audience, approver losing permission, limits: internal/oauth) + I (bearer and OAuth end to end through the public and admin listeners: grant parity with the token API, per-tool grant, paging and size-limit checks, an MCP session with the official client library, audit rows, CSRF and role checks on consent: internal/api TestMCP*) + U vitest (consent form) + X (live ChatGPT/Claude connection) |
| PL-BAK | R (restore drill incl. timestamp preservation: TestRestoreDrill) + I (pipeline on an in-memory store: dedupe, GFS, tamper, wrong identity) + Docker S3 test against SeaweedFS (`make test-s3`) + E (Backups page) |
| PL-UI | U (vitest) + E (Playwright smoke for every page) |
| PL-SDK | U (conformance) + I (interop e2e) |
| PL-OPS | C + image build + container smoke in CI |

## 3. Rules

- Tests generate their own keys, certificates and secrets at runtime. No secret fixtures.
- Integration tests use random ports and temp dirs; no reliance on Docker except where noted (`make e2e`, `make test-nft`, `make test-acme`, `make test-s3`).
- Every bug fix adds a regression test.
- Tests that issue `$SYS.REQ.SERVER.<id>.RELOAD` run a real `nats-server` subprocess built from the version pinned in
  `go.mod` (`natstest.Options{Process: true}`): the embedded server has an internal data race during config reload with
  the full resolver (nats-server 2.15.1, `diffOptions` vs. `DirJWTStore` expiry), which `-race` reports.
- `go test -race` must pass; goroutine leaks in long-running components are checked with `goleak` where feasible.
