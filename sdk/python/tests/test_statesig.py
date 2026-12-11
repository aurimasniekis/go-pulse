"""State change signature verification against sdk/conformance/statesig.json (shared with the Go and TS SDKs)."""

import json
import pathlib

import pytest

from pulse import BadSignature, Malformed, UnknownKey, Unsigned, parse_state_key, parse_state_keys, verify_state_change
from pulse.statesig import DELIVER, DROP, RETRY, StateVerifier, covered

V = json.loads((pathlib.Path(__file__).parents[2] / "conformance" / "statesig.json").read_text())
ERRORS = {"unsigned": Unsigned, "malformed": Malformed, "unknown_key": UnknownKey, "bad_signature": BadSignature}
KEYS = [parse_state_key(k["public_key"]) for k in V["keys"]]


def _keys(case):
    return [parse_state_key(k) for k in case["keys"]] if "keys" in case else KEYS


def test_key_ids():
    assert [k.id for k in KEYS] == [k["key_id"] for k in V["keys"]]
    assert [str(k) for k in KEYS] == [k["public_key"] for k in V["keys"]]


@pytest.mark.parametrize("c", V["valid"], ids=[c["name"] for c in V["valid"]])
def test_valid(c):
    verify_state_change(c["subject"], c["headers"], c["body"].encode(), _keys(c))


@pytest.mark.parametrize("c", V["invalid"], ids=[c["name"] for c in V["invalid"]])
def test_invalid(c):
    with pytest.raises(ERRORS[c["error"]]):
        verify_state_change(c["subject"], c["headers"], c["body"].encode(), _keys(c))


@pytest.mark.parametrize("k", V["invalid_public_keys"])
def test_invalid_public_keys(k):
    with pytest.raises(ValueError):
        parse_state_key(k)


def test_parse_state_keys():
    doc = {"header": "Pulse-State-Signature",
           "keys": [{"id": k["key_id"], "algorithm": "ed25519", "public_key": k["public_key"], "current": i == 0} for i, k in enumerate(V["keys"])]}
    assert parse_state_keys(doc) == KEYS
    assert parse_state_keys(json.dumps(doc).encode()) == KEYS
    doc["keys"][0]["id"] = "WRONG"
    with pytest.raises(ValueError):
        parse_state_keys(doc)


def test_covered():
    assert covered("evt.pulse.state.changed.x") and covered("_sys.state.x") and covered("evt.pulse.state.other")
    assert not covered("evt.pulse.other.x.y")


async def test_verifier_policy():
    c = V["valid"][0]
    body = c["body"].encode()
    assert await StateVerifier(KEYS).check(c["subject"], c["headers"], body) == (DELIVER, None)
    assert await StateVerifier(off=True).check(c["subject"], {}, b"x") == (DELIVER, None)
    assert (await StateVerifier(KEYS).check("evt.home.door.opened", {}, b"x")) == (DELIVER, None)
    action, err = await StateVerifier(KEYS).check(c["subject"], c["headers"], b"{}")  # tampered body
    assert action == DROP and isinstance(err, Exception)
    sv = StateVerifier()  # no keys at all: dropped; reported once
    first = await sv.check(c["subject"], c["headers"], body)
    second = await sv.check(c["subject"], c["headers"], body)
    assert first[0] == DROP and first[1] is not None and second == (DROP, None)

    calls = []

    async def fetch():
        calls.append(1)
        if len(calls) == 1:
            raise RuntimeError("down")
        return KEYS

    clock = [100.0]
    sv = StateVerifier(keys_func=fetch, now=lambda: clock[0])
    action, err = await sv.check(c["subject"], c["headers"], body)  # the fetch fails: retry
    assert action == RETRY and "down" in str(err)
    clock[0] += 11  # past the failure backoff
    assert await sv.check(c["subject"], c["headers"], body) == (DELIVER, None)
    assert sv.give_up(10) and not sv.give_up(9) and sv.give_up(3, max_deliver=3)
