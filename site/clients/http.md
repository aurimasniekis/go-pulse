# HTTP API

For tools that cannot run a NATS client: shell scripts, cron jobs, serverless functions, home automation that only
speaks HTTP. The public API is served by `pulsed` on 443 behind Cloudflare at `https://events.example.com/api/v1`. The
full schema is [`api/public.openapi.json`](https://github.com/aurimasniekis/go-pulse/blob/main/api/public.openapi.json)
(OpenAPI 3.1).

## Tokens

Create a token on the **HTTP tokens** page. It is shown **once**, looks like `pulse_<prefix>_<secret>`, and is stored
only as a hash; the prefix is shown in the dashboard so you can recognise it.

- **Grants**: `publish`, `subscribe` and `request` on subject patterns, the same semantics as client grants.
- **Networks** (optional): IPs or CIDRs the token may be used from. With Cloudflare in front, the address checked is
  the real client address from `CF-Connecting-IP`, trusted only on connections that passed Authenticated Origin Pulls.
- **Expiry**: 365 days by default, at most 3650. For phone and IoT publishers that are hard to rotate (an iOS Shortcut, a
  sensor), a token can be created with **Never expires** (`never_expires: true` in the Admin API). It then stays active
  until you revoke it. The server accepts this only when every grant is narrow, in any mix of publish grants (every subject must start with the literal tokens `evt.<domain>.<entity>`, have at least 4 tokens and contain no `>`; a `*` is allowed only from the 4th token on, as in `evt.phone.shortcut.*`) and `state` read grants (one state name, or a pattern without `>` whose first token is a literal other than `pulse`, as in `car.driving` or `car.*`); anything else is refused with 422. Prefer
  source networks on such a token, and revoke it when the device is lost.

Send it as a bearer token:

```sh
export PULSE_TOKEN=pulse_…
curl -fsS -G https://events.example.com/api/v1/events -H "Authorization: Bearer $PULSE_TOKEN" \
  --data-urlencode 'subject=evt.home.>' -d limit=1
```

`GET /api/v1/health` is a liveness check and needs no token.

| Response | Meaning |
|---|---|
| `401` | Missing, invalid, expired or revoked token, or a request from outside the token's networks. **Counts as a failed login** towards an automatic ban of your address. |
| `403` | Valid token without the grant for this subject, or the address is banned. |
| `413` | Body above 1 MiB. |
| `422` | Invalid subject or body. |
| `429` | Rate limited: 20 requests per second per address, bursts of 40. Retry after the `Retry-After` header. |

Errors are [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem documents (`title`, `status`, `detail`,
`errors[]`).

## Publish one event

`POST /api/v1/publish/{subject}`. The body is the payload, stored as is. The envelope comes from headers:

| Header | Becomes |
|---|---|
| `Ce-Type` | `ce-type` (omit for an untyped event) |
| `Ce-Source` | `ce-source` (default `token:<token name>`) |
| `Idempotency-Key` | the event ID (`Nats-Msg-Id`): a retry with the same key within 2 minutes is stored once |
| `Content-Type` | `content-type` |

```sh
curl -fsS -X POST https://events.example.com/api/v1/publish/evt.home.door.opened \
  -H "Authorization: Bearer $PULSE_TOKEN" \
  -H "Ce-Type: home.door.opened.v1" -H "Content-Type: application/json" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"door":"front"}'
# 201 {"stream":"EVENTS","seq":1042,"id":"…","duplicate":false}
```

## Publish a batch

`POST /api/v1/publish` with up to 100 events. Every event is checked against the token's grants **before any is
published**; one denied subject rejects the whole batch.

```sh
curl -fsS -X POST https://events.example.com/api/v1/publish \
  -H "Authorization: Bearer $PULSE_TOKEN" -H "Content-Type: application/json" \
  -d '{"events":[
        {"subject":"evt.home.temp.measured.kitchen","type":"home.temp.measured.v1","data":{"c":21.5}},
        {"subject":"evt.home.temp.measured.porch","type":"home.temp.measured.v1","data":{"c":7.0},"id":"porch-2026-10-24T08:00"},
        {"subject":"evt.home.camera.note.added","data":"plain text is stored as text/plain"},
        {"subject":"evt.home.camera.raw.captured","data_base64":"AAEC"}
      ]}'
# 200 {"results":[{"stream":"EVENTS","seq":1043,…}, …]}
```

Per event: `subject`, `type`, `source`, `id` (idempotency key), `content_type`, and either `data` (any JSON value; a JSON
string is stored as text) or `data_base64` (binary).

## Request/reply bridge

`POST /api/v1/request/{subject}?timeout_ms=5000` sends the body as a NATS request to a service listening on the subject
and returns the reply body with its content type. Needs a `request` grant. `timeout_ms` is 100–30000 (default 5000).

```sh
curl -fsS -X POST "https://events.example.com/api/v1/request/svc.weather.now?timeout_ms=2000" \
  -H "Authorization: Bearer $PULSE_TOKEN" -H "Content-Type: application/json" -d '{"city":"Vilnius"}'
```

`503` means nobody serves the subject; `504` means no reply within the timeout.

## Replay

`GET /api/v1/events?subject=<filter>&since=<RFC 3339>&until=<RFC 3339>&seq=<n>&limit=<1-500>&cursor=<next>` returns stored
events oldest first. Needs a `subscribe` grant covering `subject`. Page with the `next` cursor until it is absent.

`since` and `until` bound the range by **stream time** (when NATS stored the event), both inclusive, not by the `ce-time`
header. `since` after `until` answers 422.

```sh
curl -fsS -G https://events.example.com/api/v1/events \
  -H "Authorization: Bearer $PULSE_TOKEN" \
  --data-urlencode 'subject=evt.home.>' --data-urlencode 'since=2026-10-01T00:00:00Z' -d limit=100
```

```json
{
  "events": [
    {
      "stream": "EVENTS", "seq": 1042, "subject": "evt.home.door.opened",
      "stream_time": "2026-10-24T08:00:01.123Z", "size": 198,
      "headers": {"ce-type": ["home.door.opened.v1"], "…": ["…"]},
      "data": "{\"door\":\"front\"}", "encoding": "utf8",
      "id": "01J…", "type": "home.door.opened.v1", "source": "door-bot",
      "content_type": "application/json", "event_time": "2026-10-24T08:00:01.1Z",
      "untyped": false, "subject_valid": true
    }
  ],
  "next": "…", "scanned": 1, "scanned_bytes": 198, "scanned_seq": 1042, "partial": false, "first_seq": 1, "last_seq": 2210
}
```

`data` is the payload as UTF-8 text, or base64 when `encoding` is `base64`. When `partial` is true the scan budget ran
out before the page filled; continue with `next`. `scanned_seq` is the last sequence the scan covered.

## Live tail (SSE)

`GET /api/v1/tail?subject=<filter>&since=<RFC 3339>` streams new events as
[server-sent events](https://html.spec.whatwg.org/multipage/server-sent-events.html). Needs a `subscribe` grant (the
filter defaults to `evt.>`).

```sh
curl -N -fsS -G https://events.example.com/api/v1/tail \
  -H "Authorization: Bearer $PULSE_TOKEN" --data-urlencode 'subject=evt.home.>'
```

- `event: event` messages carry the same JSON as replay, with `id:` set to the stream sequence. Reconnect with
  `Last-Event-ID: <seq>` to resume right after it.
- `event: notice` messages report dropped events (`dropped`, `reason`: `rate` or `slow_client`). A session delivers at
  most 200 events per second; at most 10 tail sessions run at once across the server.
- A keepalive comment arrives every 20 seconds, so Cloudflare does not close the idle connection after 100 seconds.

For complete, gap-free history use replay; the tail is for watching.

## State signing keys

`GET /api/v1/state-keys` returns the public keys that verify the `Pulse-State-Signature` of state change events
(`header`, `keys[]` with `id`, `algorithm`, `public_key`, `current`; retired keys follow the current one). It needs no
token and returns public key material only. Keys fetched this way are only as trustworthy as your TLS connection.

## State reads

`GET /api/v1/states/{name}` returns `{name, active, value, since, changed_at, expires_at, enabled}`;
`GET /api/v1/states/{name}/value` returns only the value as JSON. `expires_at` is absent without a TTL or while cleared.
Source subjects, event IDs, sequences and errors are never included. See [States](/operators/states).

A protected state needs a token with a `state` grant: one state name or a pattern with `*` and a final `>` (`car.driving`,
`car.*`, `home.>`). A state marked public is served without a token only while `PULSE_STATES_PUBLIC=true`; with it off it is
served as protected. The times (`since`, `changed_at`, `expires_at`) are included for a token with a matching grant, and on a
public read only when the state sets `public_times`.

| State | No token | Invalid token | Valid token, no matching grant | Valid token, matching grant |
|---|---|---|---|---|
| Does not exist | 404 | 401 | 404 | 404 |
| Protected | 404 | 401 | 404 | 200 |
| Public, `PULSE_STATES_PUBLIC=true` | 200 | 401 | 200 | 200 |
| Public, `PULSE_STATES_PUBLIC=false` | 404 | 401 | 404 | 200 |

- Every 404 has the same body (`state not found`), so a missing state cannot be told from one you may not read. 404s do
  not count toward bans; a 401 does.
- Requests without a token also pass a per-address limit of 2 per second (burst 10); over it they get 429 with
  `Retry-After`.
- Responses are never cached: `Cache-Control`, `CDN-Cache-Control` and `Cloudflare-CDN-Cache-Control` are `no-store`, with
  `Vary: Authorization`, `X-Content-Type-Options: nosniff` and `X-Robots-Tag: noindex`. A 200 carries an `ETag` and
  `If-None-Match` gives 304. There are no CORS headers.
- Reads come from the engine's committed values; a state being backfilled shows its previous value until the backfill
  hands over.

Changes are also stored as events: read `evt.pulse.state.changed.<name>` with replay or the tail when your token has a
`subscribe` grant that covers it (see [change events](/operators/states#change-events)). A never-expiring token carries
no subscribe grants, so it reads states only through this endpoint.

## Limits

| Limit | Value |
|---|---|
| Body size | 1 MiB on `/api/v1` (store larger payloads as blobs through a NATS client) |
| Rate | 20 requests/s per address, burst 40 |
| Batch | 100 events |
| Replay page | 500 events |
| Request bridge timeout | 30 s |
