"""The durable state change path of Client.subscribe against a fake JetStream: term on forged, nak on a key that
cannot be found, and a final term with StateDropped at the durable's server-side MaxDeliver."""

import json
import pathlib
from types import SimpleNamespace

import pytest
from nats.errors import TimeoutError as NatsTimeout
from nats.js.errors import NotFoundError

from pulse import StateDropped, StateUnverified, parse_state_key
from pulse.client import Client

V = json.loads((pathlib.Path(__file__).parents[2] / "conformance" / "statesig.json").read_text())
KEYS = [parse_state_key(k["public_key"]) for k in V["keys"]]
VALID = V["valid"][0]
FORGED = next(c for c in V["invalid"] if c["name"] == "forged key id")


class _Stop(Exception):
    pass


class FakeMsg:
    def __init__(self, case, delivered=1):
        self.subject, self.headers, self.data = case["subject"], case["headers"], case["body"].encode()
        self.metadata = SimpleNamespace(num_delivered=delivered)
        self.calls = []

    async def term(self):
        self.calls.append("term")

    async def nak(self, delay=None):
        self.calls.append(("nak", delay))

    async def ack(self):
        self.calls.append("ack")


class FakePsub:
    def __init__(self, batches):
        self.batches = list(batches)

    async def fetch(self, batch, timeout=5):
        if not self.batches:
            raise _Stop()
        return self.batches.pop(0)

    async def unsubscribe(self):
        pass


class FakeJS:
    """consumer_info raises NotFoundError unless existing is given (the server's MaxDeliver of a durable that exists)."""

    def __init__(self, msgs, existing=None):
        self.msgs, self.existing, self.added = msgs, existing, None

    async def consumer_info(self, stream, name):
        if self.existing is None:
            raise NotFoundError
        return SimpleNamespace(config=SimpleNamespace(max_deliver=self.existing))

    async def add_consumer(self, stream, cfg):
        self.added = cfg
        return SimpleNamespace(config=SimpleNamespace(max_deliver=cfg.max_deliver))

    async def pull_subscribe_bind(self, consumer, stream):
        return FakePsub([self.msgs])


async def run(msgs, *, existing=None, max_deliver=-1, **kw):
    c = object.__new__(Client)
    c.js, c.client_id, c.source, c.stream = FakeJS(msgs, existing), "cli", "src", "EVENTS"
    errs = []
    got = []
    with pytest.raises(_Stop):
        async for d in c.subscribe("evt.pulse.state.>", durable="d", max_deliver=max_deliver, on_error=errs.append, **kw):
            got.append(d)
    return got, errs


async def no_keys():
    return []


async def test_forged_is_termed():
    m = FakeMsg(FORGED)
    got, errs = await run([m], state_keys=KEYS)
    assert got == [] and m.calls == ["term"]
    assert len(errs) == 1 and isinstance(errs[0], StateUnverified)


async def test_unknown_key_is_nakd_with_delay():
    m = FakeMsg(VALID, delivered=2)
    got, errs = await run([m], state_keys_func=no_keys)
    assert got == [] and m.calls == [("nak", 2.0)]
    assert errs and isinstance(errs[0], StateUnverified) and not isinstance(errs[0], StateDropped)


async def test_final_term_at_new_durables_max_deliver():
    early, last = FakeMsg(VALID, delivered=2), FakeMsg(VALID, delivered=3)  # below the default bound of 10
    got, errs = await run([early, last], max_deliver=3, state_keys_func=no_keys)
    assert got == [] and early.calls == [("nak", 2.0)] and last.calls == ["term"]
    assert isinstance(errs[-1], StateDropped)


async def test_existing_durable_keeps_its_own_max_deliver():
    m = FakeMsg(VALID, delivered=3)
    got, errs = await run([m], existing=3, max_deliver=-1, state_keys_func=no_keys)  # the options say unlimited
    assert got == [] and m.calls == ["term"] and isinstance(errs[-1], StateDropped)


async def test_default_bound_without_server_limit():
    m = FakeMsg(VALID, delivered=9)
    await run([m], max_deliver=-1, state_keys_func=no_keys)
    assert m.calls == [("nak", 60.0)]
