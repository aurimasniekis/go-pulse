"""PL-SDK-005 interop: replays what Go published and publishes for Go to read. Driven by internal/sdktest (make
test-sdk-interop); prints one JSON document on stdout."""

import argparse
import asyncio
import base64
import dataclasses
import hashlib
import json

from pulse import connect, format_time, parse_state_key


def ev_json(e):
    return {"seq": e.sequence, "subject": e.subject, "id": e.id, "type": e.type, "source": e.source,
            "time": format_time(e.time_ns) if e.time_ns is not None else None, "content_type": e.content_type,
            "data_b64": base64.b64encode(e.data).decode(), "extra": e.extra,
            "blob": dataclasses.asdict(e.blob) if e.blob else None, "stream_time_ns": str(e.stream_time_ns)}


async def take(agen, n):
    out = []
    try:
        async for x in agen:
            if hasattr(x, "ack"):  # durable: settle before leaving the loop, or it is redelivered after ack_wait
                await x.ack()
            out.append(x)
            if len(out) == n:
                break
    finally:
        await agen.aclose()
    return out


async def main():
    p = argparse.ArgumentParser()
    p.add_argument("--url", required=True)
    p.add_argument("--creds", required=True)
    p.add_argument("--ca")
    p.add_argument("--since", required=True)
    p.add_argument("--count", type=int, required=True)
    p.add_argument("--state-key", required=True, help="pulsed's public state signing key (base64url)")
    p.add_argument("--ready", required=True, help="file to create once the responder is subscribed")
    p.add_argument("--serve", required=True, help="subject to serve (one request) for the Go caller")
    a = p.parse_args()
    c = await connect(a.url, creds=a.creds, ca=a.ca, source="py-interop")
    out = {}
    events = await asyncio.wait_for(take(c.subscribe("evt.interop.>", since=a.since), a.count), 30)
    out["events"] = [ev_json(e) for e in events]
    for e in events:
        if e.blob:
            out["blob_sha256"] = hashlib.sha256(await c.get_blob(e.blob)).hexdigest()
    first = await asyncio.wait_for(take(c.subscribe("evt.interop.>", durable="py", since=a.since, ack_wait=2), 2), 30)
    again = await asyncio.wait_for(take(c.subscribe("evt.interop.>", durable="py", ack_wait=2), 1), 30)
    out["durable"] = [d.event.sequence for d in first + again]
    ref = await c.put_blob(b"python blob " * 20000, ".bin")
    ack = await c.publish("evt.interop.python.said", "interop.said.v1", {"lang": "python"}, blob=ref, headers={"x-lang": "py"})
    out["published"] = {"seq": ack.sequence, "id": ack.id, "blob": dataclasses.asdict(ref)}
    # State change events: genuine ones are delivered, tampered, forged and unsigned ones are dropped and reported.
    keys, errs = [parse_state_key(a.state_key)], []
    state = await asyncio.wait_for(take(c.subscribe("evt.pulse.state.>", since=a.since, state_keys=keys, on_error=errs.append), 2), 30)

    async def fetch_keys():
        return keys

    errs2 = []
    state2 = await asyncio.wait_for(take(c.subscribe("evt.pulse.state.>", since=a.since, state_keys_func=fetch_keys, on_error=errs2.append), 2), 30)
    skipped = await asyncio.wait_for(take(c.subscribe("evt.pulse.state.>", since=a.since, unverified_state_changes=True), 5), 30)
    out["state"] = {"ids": [e.id for e in state], "errors": len(errs), "func_ids": [e.id for e in state2], "func_errors": len(errs2),
                    "unverified_ids": [e.id for e in skipped]}
    # Request/reply (ADR-0044): request from a Go responder, then serve one request for a Go caller.
    out["go_reply_b64"] = base64.b64encode(await c.request("svc.interop.go.echo", b"from python", timeout=5)).decode()
    served = asyncio.get_running_loop().create_future()

    def handler(data):
        if not served.done():
            served.set_result(data)
        return b"py:" + data

    sub = await c.respond(a.serve, handler)
    open(a.ready, "w").close()
    out["served_b64"] = base64.b64encode(await asyncio.wait_for(served, 30)).decode()
    await sub.drain()
    await c.close()
    print(json.dumps(out))


asyncio.run(main())
