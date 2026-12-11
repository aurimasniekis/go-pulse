# Configuration contract

> This file is the contract between the pulse image and a deployment.
> Every variable is `PULSE_*`. Secrets use a `*_FILE` variant pointing at a compose secret; in the prod profile the plain
> variable is refused for secrets.
> Reference topology: [`deploy/examples/compose.yaml`](../../deploy/examples/compose.yaml).

## Commands

| Command | Purpose |
|---|---|
| `pulsed init` | One-shot, idempotent: keys (`keys.enc`), `operator.jwt`, `nats.conf`, bootstrap TLS leaf for 4222, banagent token. |
| `pulsed serve` | The server. |
| `pulsed healthcheck` | Container HEALTHCHECK: GET `PULSE_HEALTHCHECK_URL`, exit 0 when ready. |
| `pulsed keys export --yes-i-understand` | Print the decrypted key set (pulsed must be stopped; audited). |
| `pulsed version [--json]` | Build info. |
| `pulsed banagent` | nftables ban mirror (see [firewall.md](firewall.md)). |
| `pulsed openapi [--out-dir]` | Print or write the OpenAPI specs. |
| `pulsed admin bootstrap\|recover\|token` | First administrator, break-glass recovery, automation tokens ([users.md](users.md); audited). |
| `pulsed backup keygen\|list\|run\|restore` | Backups ([../BACKUPS.md](../BACKUPS.md)). |

## Core

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_PROFILE` | `prod` | `dev` or `prod`. Prod refuses insecure settings, as noted on this page. |
| `PULSE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`. JSON logs on stdout. |
| `PULSE_DATA_DIR` | `/data/pulsed` | pulsed volume: `keys.enc`, `pulse.db`, `pulsed.lock`, `tls/ca.crt`, `banagent/token`, `tmp/` (backup staging). |
| `PULSE_NATS_DIR` | `/data/nats` | Volume shared with nats (mounted at the same path in both): `nats.conf`, `operator.jwt`, `tls/`, `jwt/`, `js/`. |
| `PULSE_MASTER_KEY_FILE` | — (required) | 32-byte master key, hex or base64. Never on a volume. `PULSE_MASTER_KEY` is accepted in dev only. |
| `PULSE_SHUTDOWN_TIMEOUT` | `20s` | Graceful shutdown bound. |

## NATS

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_NATS_URL` | `tls://nats:4222` | pulsed's own connection. |
| `PULSE_NATS_TLS_NAME` | `nats` | Name verified on the 4222 certificate (internal CA leaf has `nats`, `localhost`, `127.0.0.1`, `::1`, raw host). |
| `PULSE_RAW_HOST` | — | Public raw NATS hostname (e.g. `r.events.example.com`); SAN on the bootstrap leaf and the ACME certificate name. |
| `PULSE_PUBLIC_HOST` | — | Public HTTPS hostname behind Cloudflare (e.g. `events.example.com`). |
| `PULSE_PUBLIC_NATS_URL` | `tls://<PULSE_RAW_HOST or localhost>:4222` | NATS URL shown in client snippets. |
| `PULSE_PUBLIC_URL` | `https://<PULSE_PUBLIC_HOST>` | Public HTTP base URL shown in token snippets. |
| `PULSE_NATS_CLIENT_LISTEN` | `0.0.0.0:4222` | Rendered into `nats.conf` by init. |
| `PULSE_NATS_MONITOR_LISTEN` | `0.0.0.0:8222` | NATS monitoring (never publish it). |
| `PULSE_NATS_WEBSOCKET_LISTEN` | `0.0.0.0:8080` | NATS websocket inside the compose network (pulsed proxies `/ws`). Always on; an empty value means the default. |
| `PULSE_NATS_WEBSOCKET_URL` | `http://nats:8080` | Where pulsed proxies `/ws`. |
| `PULSE_NATS_MAX_FILE_STORE` | NATS default | JetStream file store limit (`30GiB`, `60G`, bytes). |
| `PULSE_EVENTS_MAX_BYTES` | `10GiB` | `EVENTS` stream `max_bytes`. Deployment computes 60% of the disk. |

## States

| Variable | Default | Meaning |
| --- | --- | --- |
| `PULSE_STATES_PUBLIC` | `false` | Allow public states (served without a token). |
| `PULSE_STATES_MAX` | `4096` | States in total (1 … 16384). |
| `PULSE_STATES_MAX_WINDOWS` | `min(1024, 4 × PULSE_STATES_MAX)` | Windows in total (0 … 4 × `PULSE_STATES_MAX`, at most 16384). |
| `PULSE_STATES_MAX_PROGRAM_BYTES` | `64MiB` | Budget for the estimated size of all compiled state expressions (`1MiB` … `4GiB`). |

Creating something beyond a limit is refused with 422 and a message naming the setting. Lowering a limit below what is
in use deletes nothing: it blocks creating (and, for the program budget, updates that make expressions larger) and logs
a warning when pulsed starts.

**Program budget figures.** The estimate is deterministic, computed from the expression source, not measured on the
heap: **512 bytes + 640 bytes per syntax-tree node + 3 bytes per byte of string literal**, summed over `set`, `clear`,
`value` and every window's `where`, `value` and `key`. Every `matches` pattern adds an upper bound of its compiled
regular expression, computed from its compiled program: **1.5 KiB + 16 bytes per pattern byte + 40 bytes per
instruction + 4 bytes per rune of its character-class tables**, and, when the pattern is anchored at the start (`^…`),
**96 bytes per instruction + 14 bytes per rune** of the one-pass copy Go may keep, in which every instruction holds
its own copy of the table. Two hard limits apply when an expression is saved (422 with the reason): a pattern has at
most **1 000 instructions** (a repeat such as `[a-z]{998}` expands to as many), and the patterns of one expression hold
at most **524 288 runes** of tables together, one-pass copies included; a pattern anchored with `^` must also be cheap
to compile, so runs of many optional or alternative parts (such as `^` followed by hundreds of optional runes) are
refused when Go's one-pass analysis would merge more than **1 048 576 runes** (about 32 MB of transient allocation).
Per pattern: `\pL+` about 10 KiB (the `\pL`
table is 2 048 runes), `[a-z]{998}` about 42 KiB, `^[a-z]{990}$` about 162 KiB, `^\pL{2,100}$` about 3.7 MiB
(275 000 runes); `^(?i)[\pL\pN\pS]{990}$` (1.65 million runes) is refused. From the limits alone, **one expression is
at most about 18.6 MiB** (256 nodes, 2 KiB of literals, 85 patterns of 1 000 instructions and 524 288 runes, all
priced as one-pass), so the default budget always holds at least three such expressions; the real heap is below the
estimate (up to about 3× below for anchored class repeats). Examples: `window.opens.count > 3` about 4.9 KiB; a typical
state (a few expressions of a dozen nodes) 10–20 KiB; one expression at the 256-node cap without patterns about 165 KiB, and a state with
all 15 expressions at the cap about 2.5 MiB. A long string literal costs only its bytes (2 000 bytes of literal about
8 KiB, not a node-heavy source's 165 KiB). The default 64 MiB therefore holds thousands of typical states, or about 26
states with every expression at the node cap; raise it together with the memory budget of pulsed (the live estimate is `pulse_state_memory_bytes`). Each state's figure is stored with it and refilled when pulsed starts, so a version that changes the estimate is applied at the next start.

## MCP (ADR-0049)

| Variable | Default | Meaning |
| --- | --- | --- |
| `PULSE_MCP` | `false` | Serve the MCP endpoint `/api/v1/mcp` on the public listener (needs `PULSE_PUBLIC_ADDR`). HTTP tokens authenticate as bearer tokens. |
| `PULSE_MCP_OAUTH` | `false` | Let remote MCP apps connect with OAuth 2.1 (metadata, dynamic registration, PKCE, consent in the dashboard). Needs `PULSE_MCP` and an origin `PULSE_PUBLIC_URL` (or `PULSE_PUBLIC_HOST`) over https; `http` only on a loopback host in the dev profile. The consent page is `PULSE_ADMIN_URL` + `/connect`. |
| `PULSE_MCP_OAUTH_REGISTRATION` | `true` | Accept new app registrations. `false` refuses new registrations only: apps that are already connected keep working, refresh and can ask for approval again. To cut an app off, disconnect or delete it on the MCP apps page. |

## Listeners

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_PUBLIC_ADDR` | `:8443` | Public listener. `off` disables it. Prod requires the origin certificate below. |
| `PULSE_ORIGIN_CERT_FILE` / `PULSE_ORIGIN_KEY_FILE` | — | Public listener TLS (Cloudflare Origin CA cert + key, PEM). Required in prod when the listener is on. Reloaded when the files change. |
| `PULSE_ADMIN_ADDR` | `127.0.0.1:8080` | Admin UI + API. |
| `PULSE_AOP_CA_FILE` | — | Client CA for Authenticated Origin Pulls (Terraform output `aop_ca_certificate_pem`). Required in prod with a public listener. |
| `PULSE_BAN_THRESHOLD` / `PULSE_BAN_WINDOW` | `5` / `10m` | Failures within the window that trigger a ban. |
| `PULSE_BAN_DURATION` / `PULSE_BAN_MAX` | `1h` / `720h` | First ban length; repeat offences ×4 up to the max. |
| `PULSE_BAN_ALLOW` | — | Comma-separated IPs/CIDRs never banned. |
| `PULSE_HOST_IPS` | — | The VPS's own public addresses (never banned). |
| `PULSE_CF_RANGES_REFRESH` | `true` | Refresh Cloudflare ranges daily from api.cloudflare.com (the embedded list is the fallback). |
| `PULSE_CF_ACCOUNT_ID`, `PULSE_CF_BANLIST_ID`, `PULSE_CF_BANLIST_TOKEN_FILE` | — | Optional: mirror bans ≥ 1 h into a Cloudflare IP list (Terraform outputs `ban_list_id`, `ban_sync_api_token`). |
| `PULSE_OUTBOUND_ALLOW` | — | Comma-separated IPs/CIDRs outbound webhooks may reach although they are internal (e.g. a LAN service). |
| `PULSE_ADMIN_HOSTS` | — | Extra comma-separated Host names the admin listener accepts (besides 127.0.0.1, localhost, ::1). |
| `PULSE_ADMIN_PUBLISHED_LOOPBACK` | `false` | Set `true` when the admin port binds inside a container and compose publishes it only on host loopback. Required in prod for a non-loopback `PULSE_ADMIN_ADDR`. |
| `PULSE_METRICS_ADDR` | `127.0.0.1:9464` | `/metrics` (Prometheus), `/healthz`, `/readyz`, `/internal/v1/bans` (banagent). |
| `PULSE_HEALTHCHECK_URL` | `http://127.0.0.1:9464/readyz` | Probed by `pulsed healthcheck`. |

## Dashboard sign-in

Every dashboard and admin API request needs a signed-in user. `pulsed admin bootstrap` prints the first administrator's
setup link ([users.md](users.md)). `PULSE_AUTH_MODE` was removed; pulsed refuses to start when it is set.

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_ADMIN_PUBLIC` | `false` | Also serve the dashboard on the public listener (Cloudflare, AOP). Needs the public listener. |
| `PULSE_ADMIN_PUBLIC_HOST` | `PULSE_PUBLIC_HOST` | Hostname of the public dashboard. Its own hostname serves only the dashboard and the API hostname only the API; the API hostname serves the dashboard on every non-API path. |
| `PULSE_ADMIN_PUBLIC_TOKENS` | `false` | Also accept personal access tokens on the public dashboard host, each only from the networks it was created with (tokens without networks stay loopback-only). For automation such as Terraform in CI. Needs `PULSE_ADMIN_PUBLIC`. |
| `PULSE_ADMIN_URL` | `https://<PULSE_ADMIN_PUBLIC_HOST>` with `PULSE_ADMIN_PUBLIC`, else `http://127.0.0.1:8080` | The dashboard origin: SSO redirects there (`<PULSE_ADMIN_URL>/auth/oidc/callback` is the redirect URI to register) and `pulsed admin` prints links for it. Must be https in prod unless it is the loopback tunnel. |
| `PULSE_SESSION_IDLE` / `PULSE_SESSION_MAX` | `30m` / `12h` | Sign-out after inactivity / absolute session lifetime (at most 168h). |
| `PULSE_REAUTH_WINDOW` | `5m` | Sensitive actions need authentication this recent: the list is in [users.md](users.md#roles) (credentials shown once, deleting streams and buckets, restores, user and SSO changes). At most 15m in prod. |
| `PULSE_MFA_REQUIRED_ROLES` | `administrator,operator` | Password accounts holding one of these roles must enroll TOTP. `none` requires it for nobody (not recommended). |

## ACME (Let's Encrypt for raw NATS)

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_ACME_ENABLED` | `false` | Obtain and renew a certificate for `PULSE_RAW_HOST` with DNS-01. Needs a real (non-localhost) raw host. |
| `PULSE_ACME_DIRECTORY` | Let's Encrypt production | ACME directory URL. Use `https://acme-staging-v02.api.letsencrypt.org/directory` for a first dry run. |
| `PULSE_ACME_EMAIL` | — | Optional account contact. |
| `PULSE_ACME_DNS_PROVIDER` | `cloudflare` | `cloudflare`, or `challtestsrv` (pebble's test DNS; refused in prod). |
| `PULSE_ACME_CF_TOKEN_FILE` | — | Cloudflare API token with Zone.DNS edit + Zone read on the zone (Terraform output `acme_dns_api_token`). Required for `cloudflare`. |
| `PULSE_ACME_CHALLTESTSRV_URL` | — | challtestsrv management URL (dev/tests). |
| `PULSE_ACME_DNS_RESOLVERS` | system | Comma-separated `host:port` resolvers lego uses for its own propagation checks. |
| `PULSE_ACME_CA_FILE` | — | Extra roots for the ACME directory's HTTPS (pebble's minica, `deploy/dev/pebble-minica.pem`). |
| `PULSE_ACME_NATS_ADDR` | host of `PULSE_NATS_URL` | `host:port` where pulsed checks the served certificate after a reload. |

The certificate and key are written to `<PULSE_NATS_DIR>/tls/acme.crt|key`, so pulsed needs the NATS volume mounted
read-write (as in the reference compose). Status and expiry appear on the System page.

## Alerts and notifiers

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_ALERT_INTERVAL` | `1m` | Rule evaluation interval (≥ 5 s). |
| `PULSE_ALERT_REPEAT` | `24h` | Re-notify while an alert keeps firing; `off` disables reminders. |
| `PULSE_TELEGRAM_BOT_TOKEN_FILE` + `PULSE_TELEGRAM_CHAT_ID` | — | Telegram notifier (Bot API `sendMessage`). Both or neither. |
| `PULSE_TELEGRAM_MIN_SEVERITY` | `warning` | `info`, `warning` or `critical`. |
| `PULSE_TELEGRAM_API_URL` | `https://api.telegram.org` | Override for tests or a Bot API proxy. |
| `PULSE_DISCORD_WEBHOOK_URL_FILE` | — | Discord notifier (incoming webhook URL; `https://` in prod). Mentions are disabled. |
| `PULSE_DISCORD_MIN_SEVERITY` | `warning` | `info`, `warning` or `critical`. |

Notifiers send at most 20 (Telegram) / 25 (Discord) messages per minute with a small burst; excess messages are counted
as suppressed and the next delivered message says how many were dropped. Tokens and webhook URLs never appear in logs
or API errors. Rules are edited on the Alerts page; their settings live in SQLite.

## Backups

| Variable | Default | Meaning |
|---|---|---|
| `PULSE_BACKUP_ENABLED` | `false` | Nightly encrypted backups to S3 ([BACKUPS.md](../BACKUPS.md)). |
| `PULSE_BACKUP_AT` | `03:30` | Daily start time, HH:MM UTC. |
| `PULSE_BACKUP_KEEP_DAILY` / `_WEEKLY` / `_MONTHLY` | `7` / `4` / `12` | GFS retention. |
| `PULSE_BACKUP_AGE_RECIPIENTS` or `_FILE` | — | age recipients (`age1…`, comma- or newline-separated) from `pulsed backup keygen`. Required. |
| `PULSE_BACKUP_S3_ENDPOINT` | — | `host[:port]` of the S3-compatible service. |
| `PULSE_BACKUP_S3_BUCKET` / `_PREFIX` | — / `pulse/` | Bucket (must exist) and key prefix. |
| `PULSE_BACKUP_S3_REGION` | `us-east-1` | Region for signing. |
| `PULSE_BACKUP_S3_LOOKUP` | `auto` | `path` or `virtual` (host) style addressing. |
| `PULSE_BACKUP_S3_ACCESS_KEY_FILE` / `_SECRET_KEY_FILE` | — | Credentials (files in prod). Least privilege: list/get/put/delete on the prefix. |
| `PULSE_BACKUP_S3_CA_FILE` | — | Extra CA for a private S3 endpoint. |
| `PULSE_BACKUP_S3_INSECURE` / `_CREATE_BUCKET` | `false` | Plain HTTP and bucket creation; dev only (refused in prod). |

## Command and client variables

These are read by individual commands and the `pulse` CLI, not by `pulsed serve`. `PULSE_HEALTHCHECK_URL` is under
Listeners.

| Variable | Read by | Meaning |
|---|---|---|
| `PULSE_ADMIN_TOKEN` | `pulsed backup run`, the `pulse` admin commands | Personal access token, when `--token` (pulsed) or `--admin-token-file` / the context's token file (pulse) is not given. |
| `PULSE_CONFIG` | `pulse` | Path of the CLI's context file (default `<user config dir>/pulse/config.json`, e.g. `~/.config/pulse/config.json`). |
| `PULSE_CONTEXT` | `pulse` | Context to use when `--context` is not given (default: the current context). |

banagent has its own variables (`PULSE_BANAGENT_*`): see [firewall.md](firewall.md#banagent).

## Files the deployment provides

| Secret / file | Used by | Notes |
|---|---|---|
| master key | init, pulsed | compose secret, uid 65532 readable, mode 0400. |
| origin certificate + key | pulsed | `PULSE_ORIGIN_CERT_FILE`/`PULSE_ORIGIN_KEY_FILE`; reloaded when the files change. |
| AOP CA certificate | pulsed | `PULSE_AOP_CA_FILE`. |
| Cloudflare ban-list token | pulsed | optional, `PULSE_CF_BANLIST_TOKEN_FILE`. |
| Cloudflare ACME DNS token | pulsed | with ACME, `PULSE_ACME_CF_TOKEN_FILE`. |
| Telegram bot token, Discord webhook URL | pulsed | optional, `PULSE_TELEGRAM_BOT_TOKEN_FILE`, `PULSE_DISCORD_WEBHOOK_URL_FILE`. |
| Backup S3 credentials | pulsed | `PULSE_BACKUP_S3_ACCESS_KEY_FILE`, `PULSE_BACKUP_S3_SECRET_KEY_FILE`. The age **identity** never goes on the server. |
| Alloy config | alloy | `deploy/examples/config.alloy` (scrapes `127.0.0.1:9464` and the host; no remote_write). |


