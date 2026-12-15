# Deleting events

Stored events are the bus's record, so Pulse deletes them only on purpose: an administrator, from the dashboard or the
[admin API](/reference/admin-api), by subject filter. This page says what a deletion removes and, as important, what it
leaves behind. The design is ADR-0056 in the repository's `docs/DECISIONS.md`.

::: danger Deleted events are gone from the server
There is no undo. The only copies left are in **earlier backups** (see below). Take a backup first if you might want the
events back.
:::

## Who can, and how

| | |
|---|---|
| Permission | `events.delete`: administrators only. Operators, auditors and viewers do not see the action; clients have no purge right. |
| Sign-in | A sign-in within the reauthentication window (5 minutes by default, `PULSE_REAUTH_WINDOW`), with the second factor for password accounts. SSO sessions re-authenticate with the identity provider (a step-up) instead of a second factor. The dashboard asks for it when you confirm, as it does for a restore. |
| Scope | Events of `EVENTS` under `evt.>`, selected by a subject filter with NATS wildcards. |
| Options | All matching events, those stored **before** a time, or all but the newest **N** of each subject. |
| Record | Every deletion is in the [audit log](/operators/clients#audit-log): `events.delete.start` before the first batch and `events.delete` with the filter, cutoff, counts and whether it completed. The log keeps no event contents. |

In the dashboard, choose **Delete events…** on the [Subjects](/guide/dashboard#subjects) page (on a row or in a
subject's panel) or in the [Explorer](/guide/dashboard#explorer) (it starts from the subject filter you applied). The dialog
**previews** first, without changing anything: how many events would go and from which subjects. Then you type the filter
to confirm. A filter with only wildcards after `evt` (`evt.>`) matches every event; the dialog says so, and the API
needs `all_events: true` for it.

## What a deletion removes

- The matching events from the `EVENTS` stream. The Explorer, exports, replays and the live tail no longer see them.
- Their share of the **throughput counts** on the Overview and the per-subject counts. The counts are corrected so they
  equal a fresh count of what is left, exactly once, even if `pulsed` restarts during the deletion.
- Subjects with no event left, from the **Subjects** tree and its JSON key samples.

While a deletion runs the rollup worker for `EVENTS` is paused, so the charts and the tree catch up afterwards. Only
one deletion runs at a time, and never beside a backup, prune or restore: the API answers 409 and you try again
later.

## What a deletion does not remove

| Where | What stays |
|---|---|
| **Backups** | Every earlier backup still holds the deleted events until [retention](/operators/backups) prunes that backup. Restoring one of them brings the events back. A backup made after the deletion does not contain them. |
| **States** | A [state](/operators/states) keeps its value and window counts: they are computed results, and a deleted event can no longer be read to undo them. A later backfill or reset reads only what is left. State history is read from the state's change events (`evt.pulse.state.>`): deleting those events deletes that history. |
| **Webhooks** | Deliveries already made stay made, and so does the delivery log. A webhook only receives an event that is still stored when it is delivered; an event deleted before then is never sent. |
| **Consumers** | A consumer that already read an event keeps what it did with it. A consumer that had not read it yet never gets it (its pending count drops). Clients that stored the event elsewhere keep their copies. |
| **Events dropped by retention earlier** | They stay counted in the Overview, as before: a deletion corrects only what it deleted. |

## If a deletion stops early

If the scan stops before the end (for example the NATS server stops answering), the answer is **504** and the dialog says
how many events were deleted so far. Those batches are complete and their counts are corrected. Preview again and repeat
the deletion to finish it. With **keep newest N**, retention that runs during a long deletion can leave fewer than N
events of a subject.

If another deletion, a backup, a prune or a restore is running, the answer is **409** and nothing was deleted;
try again when it ends.
