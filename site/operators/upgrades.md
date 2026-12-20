# Upgrades

Pulse follows semantic versioning; before 1.0.0, a minor release may change interfaces, and each break is listed in the
[changelog](https://github.com/aurimasniekis/go-pulse/blob/main/CHANGELOG.md) with upgrade steps. What counts as an
interface is in [VERSIONING.md](https://github.com/aurimasniekis/go-pulse/blob/main/docs/VERSIONING.md).

Releases are tagged `vX.Y.Z` and publish the image `docker.io/aurimasniekis/pulsed:X.Y.Z`, mirrored to
`ghcr.io/aurimasniekis/pulsed:X.Y.Z` with the same digest, for linux/amd64 and linux/arm64, with an SBOM and build
provenance. The [GitHub releases](https://github.com/aurimasniekis/go-pulse/releases) list each image digest.

## Upgrading pulsed

1. Read the release notes. Check [configuration](/reference/configuration) for new or changed `PULSE_*` variables.
2. Take a backup: Backups page → **Back up now**, and wait until it shows **verified**.
3. Verify the new image and pin its digest in your deployment repository:

   ```sh
   gh attestation verify oci://docker.io/aurimasniekis/pulsed:X.Y.Z --repo aurimasniekis/go-pulse
   docker buildx imagetools inspect docker.io/aurimasniekis/pulsed:X.Y.Z   # Digest: sha256:…
   ```

   Use `docker.io/aurimasniekis/pulsed@sha256:…` (or the same digest on `ghcr.io`) in the compose file, never a moving
   tag.
4. Deploy: `docker compose up -d`. `init` runs again (idempotent; it also renews the internal NATS leaf), and pulsed
   applies SQLite migrations at start.
5. Check `curl -fsS 127.0.0.1:9464/readyz`, the System page and the Alerts page.

## Upgrading to 0.2.4

- **Migrations.** None. pulsed applies no new SQLite migrations in 0.2.4.
- **Configuration.** No changes: no new, renamed or removed `PULSE_*` variables.
- **Permissions, metrics and endpoints.** No new ones. The release updates the build tooling of the dashboard and the TypeScript SDK (vite 8.3.8).

## Upgrading to 0.2.3

- **Migrations.** pulsed applies SQLite migration 0019 (`event_purge_batches`, the event deletion journal) at start.
  It only moves forward, so take the backup first and see [rolling back](#rolling-back).
- **Configuration.** No changes: no new, renamed or removed `PULSE_*` variables.
- **New permission.** `events.delete` (administrators only) gates deleting events from `EVENTS` by subject filter,
  from the Subjects page or the Explorer. It needs a recent sign-in and a second factor, and every deletion is audited.
  Earlier backups still hold deleted events; see [Deleting events](/operators/deleting-events) for what a deletion
  does and does not remove.
- **New metric.** `pulse_slow_consumer_disconnects_total{client}` counts slow-consumer disconnects by Pulse client
  (`other` for connections that are not Pulse clients); see [monitoring](/operators/monitoring).
- **New endpoint.** `GET /system/slow-consumers` (`system.read`) returns the slow consumer count by kind and the recent
  slow-consumer disconnects.

## Upgrading to 0.2.2

- **Migrations.** None. pulsed applies no new SQLite migrations in 0.2.2.
- **Configuration.** No changes: no new, renamed or removed `PULSE_*` variables.
- **Disk usage.** `GET /system/info` reports the on-disk size of the NATS store directory (`disk`). pulsed needs read
  access to that directory; the reference compose already gives it the NATS data volume. If the directory cannot be
  read, the on-disk figure is left out rather than reported as 0.
- **New metrics.** `pulse_store_disk_bytes`, `pulse_store_fs_size_bytes` and `pulse_store_fs_avail_bytes`; see
  [monitoring](/operators/monitoring).

## Upgrading to 0.2.1

- **Migrations.** None. pulsed applies no new SQLite migrations in 0.2.1.
- **Configuration.** No changes: no new, renamed or removed `PULSE_*` variables.

## Upgrading to 0.2.0

- **Migrations.** pulsed applies SQLite migrations 0015 to 0018 at start: MCP OAuth (0015), MCP tool allowlists (0016),
  Explorer views and replay jobs (0017) and state actions (0018). They only move forward, so take the backup first and
  see [rolling back](#rolling-back).
- **Go 1.27.5.** The image is built with Go 1.27.5; nothing to change unless you build it yourself, which then needs that
  Go version.
- **SDK state verification.** Python and TypeScript subscribers on `evt.pulse.state.>` (or `evt.>`) now verify state
  change signatures and stop receiving those events until they are given state keys or opt out. Python depends on PyNaCl.
  See the [Python](/clients/python#state-change-events) and [TypeScript](/clients/typescript#state-change-events) pages.
- **New permission.** `webhooks.replay` (administrators) gates replaying stored events to a webhook.
- **MCP is off** until you set `PULSE_MCP`, which needs `PULSE_PUBLIC_ADDR`; `PULSE_MCP_OAUTH` and
  `PULSE_MCP_OAUTH_REGISTRATION` control OAuth apps. See [the MCP settings](/reference/configuration#mcp) and
  [AI apps (MCP)](/clients/mcp#turn-it-on).
- **Explorer API.** The Explorer responses gain fields (`scanned_seq`, and `until`, `end_time` and `to_seq` on the
  request side). They are additive; a client that rejects unknown fields needs to allow them.

What changed, with screenshots: [What's new in 0.2.0](/releases/v0.2.0).

## Rolling back

Migrations only move forward. To roll back past a migration, stop pulsed, restore `pulse.db` from the backup taken
before the upgrade (`pulsed backup restore --files`, see [backup and restore](/operators/backups)), then start the old
image. Events in NATS are not affected by a pulsed rollback.

## Upgrading NATS

The NATS image is pinned by digest in the compose file. Patch releases are drop-in. For a minor release, take a backup
first and read the NATS release notes. Keep the NATS image and the `nats-server` version in pulsed's `go.mod` on the
same version: the restore drill (`make drill`) tests the backup format against the latter.
