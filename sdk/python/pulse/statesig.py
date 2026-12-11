"""Verification of the Pulse-State-Signature of state change events (the Go SDK's pkg/pulse/statesig and statecheck.go).

pulsed signs the stored change events (evt.pulse.state.changed.<name>) and the core notifications (_sys.state.<name>) with
an Ed25519 key. The signature travels in the Pulse-State-Signature header as "v1;kid=<key id>;sig=<base64url>" and covers

    pulse.state.changed.v1 LF <subject> LF <Nats-Msg-Id> LF hex(sha256(<body>))

so a copy under another subject or state, or with another body or message ID, does not verify. The public keys are listed
by pulsed at GET /api/v1/state-keys (no token); fetch_state_keys reads them. Shared vectors: sdk/conformance/statesig.json.
"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import json
import re
import time as _time
import urllib.request
from dataclasses import dataclass
from typing import Any, Awaitable, Callable, Iterable, List, Mapping, Optional, Sequence, Tuple, Union

from nacl.exceptions import BadSignatureError
from nacl.signing import VerifyKey

HEADER = "Pulse-State-Signature"
HEADER_ID = "Nats-Msg-Id"
HEADER_SUBJECT = "Nats-Subject"
EVENT_PREFIX = "evt.pulse.state.changed."
NOTIFY_PREFIX = "_sys.state."
RESERVED_PREFIX = "evt.pulse.state."

_VERSION = "v1"
_DOMAIN = "pulse.state.changed.v1"

HeaderValues = Mapping[str, Union[str, Sequence[str], None]]


class StateUnverified(Exception):
    """A state change message was not delivered because its signature is missing, malformed or does not verify, or because
    the keys needed to check it could not be obtained (a durable subscription retries the latter). Test with isinstance."""


class StateDropped(StateUnverified):
    """Reported once per event when a durable subscription gives up on an event whose keys could not be obtained and
    terms it (see state_max_deliveries): the event is lost to the subscription."""


class StateKeysMissing(Exception):
    """Reported once per subscription when state change events arrive but no keys are configured (state_keys,
    state_keys_func). Those events are dropped; supply keys, or opt out with unverified_state_changes=True."""


class StateSignatureError(StateUnverified):
    """verify_state_change failed; the subclass says why (mirrors the Go errors in package statesig)."""


class Unsigned(StateSignatureError):
    """The message has no Pulse-State-Signature header."""


class Malformed(StateSignatureError):
    """The signature header, the message ID or the Nats-Subject header has the wrong shape."""


class UnknownKey(StateSignatureError):
    """The signature names a key that is not among the trusted keys."""


class BadSignature(StateSignatureError):
    """The signature does not verify: another subject, message ID or body, or a forged key ID."""


@dataclass(frozen=True)
class StateKey:
    """A public verification key and its ID."""

    id: str
    public: bytes

    def __str__(self) -> str:
        """The published encoding: base64url without padding."""
        return base64.urlsafe_b64encode(self.public).decode().rstrip("=")


def key_id(public: bytes) -> str:
    """base32 (no padding) of the first 10 bytes of the key's SHA-256."""
    return base64.b32encode(hashlib.sha256(public).digest()[:10]).decode().rstrip("=")


def parse_state_key(s: str) -> StateKey:
    """Decodes a public key as the keys endpoint lists it (public_key: base64url, no padding)."""
    try:
        if not s or "=" in s:
            raise ValueError
        b = base64.urlsafe_b64decode(s + "=" * (-len(s) % 4))
    except ValueError:
        raise ValueError(f"pulse: invalid state key {s!r}") from None
    if len(b) != 32 or base64.urlsafe_b64encode(b).decode().rstrip("=") != s:
        raise ValueError(f"pulse: invalid state key {s!r}")
    return StateKey(key_id(b), b)


def parse_state_keys(doc: Union[str, bytes, Mapping[str, Any]]) -> List[StateKey]:
    """Parses the body of GET /api/v1/state-keys ({"header", "keys": [{"id", "algorithm", "public_key", "current"}]})."""
    if isinstance(doc, (str, bytes)):
        doc = json.loads(doc)
    keys = []
    for k in doc.get("keys") or []:  # type: ignore[union-attr]
        if k.get("algorithm") not in (None, "", "ed25519", "Ed25519"):
            raise ValueError(f"pulse: unsupported state key algorithm {k.get('algorithm')!r}")
        pk = parse_state_key(k["public_key"])
        if k.get("id") and k["id"] != pk.id:
            raise ValueError(f"pulse: state key {k['id']!r} does not match its public key")
        keys.append(pk)
    return keys


def covered(subject: str) -> bool:
    """Whether subject is one pulsed signs or reserves for its state change messages."""
    return subject.startswith(RESERVED_PREFIX) or subject.startswith(NOTIFY_PREFIX)


def _values(h: Optional[HeaderValues], name: str) -> List[str]:
    v = (h or {}).get(name)
    if v is None:
        return []
    return [v] if isinstance(v, str) else list(v)


def _parse(v: str) -> Tuple[str, bytes]:
    parts = v.split(";")
    if len(parts) != 3 or parts[0] != _VERSION or not parts[1].startswith("kid=") or not parts[2].startswith("sig="):
        raise Malformed("pulse: malformed state signature header")
    kid, s = parts[1][4:], parts[2][4:]
    try:
        if not kid or not re.fullmatch(r"[A-Za-z0-9_-]*", s):
            raise ValueError
        sig = base64.urlsafe_b64decode(s + "=" * (-len(s) % 4))
        if base64.urlsafe_b64encode(sig).decode().rstrip("=") != s:
            raise ValueError
    except ValueError:
        raise Malformed("pulse: malformed state signature header") from None
    if len(sig) != 64:
        raise Malformed("pulse: malformed state signature header")
    return kid, sig


def _signed_bytes(subject: str, msg_id: str, body: bytes) -> bytes:
    return f"{_DOMAIN}\n{subject}\n{msg_id}\n{hashlib.sha256(body).hexdigest()}".encode()


def verify_state_change(subject: str, headers: Optional[HeaderValues], body: bytes, keys: Iterable[StateKey]) -> None:
    """Checks the signature of a state change message against keys; returns None or raises a StateSignatureError
    (Unsigned, Malformed, UnknownKey, BadSignature). headers must hold the Nats-Msg-Id and exactly one signature header;
    a Nats-Subject header, when present, must be a single value equal to subject. A header value may be a str or a list of
    str (every value of a repeated header). nats-py keeps one value per header name, so duplicates are only seen by callers
    that pass the lists."""
    vals = _values(headers, HEADER)
    if not vals:
        raise Unsigned("pulse: message is not signed")
    if len(vals) > 1:
        raise Malformed("pulse: more than one state signature header")
    sv = _values(headers, HEADER_SUBJECT)
    if sv and (len(sv) != 1 or sv[0] != subject):
        raise Malformed("pulse: Nats-Subject does not match the subject")
    ids = _values(headers, HEADER_ID)
    if len(ids) != 1 or not ids[0]:
        raise Malformed("pulse: message needs exactly one Nats-Msg-Id")
    kid, sig = _parse(vals[0])
    for k in keys:
        if k.id != kid:
            continue
        try:
            if len(k.public) != 32:
                raise BadSignature("pulse: state signature does not verify")
            VerifyKey(k.public).verify(_signed_bytes(subject, ids[0], bytes(body)), sig)
        except BadSignatureError:
            raise BadSignature("pulse: state signature does not verify") from None
        return
    raise UnknownKey(f"pulse: state change signed with an unknown key {kid}")


def fetch_state_keys_sync(base_url: str, timeout: float = 10.0) -> List[StateKey]:
    """Reads the keys from pulsed's public API (GET <base_url>/api/v1/state-keys; no token). Blocking."""
    req = urllib.request.Request(base_url.rstrip("/") + "/api/v1/state-keys", headers={"Accept": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as r:  # noqa: S310 (https base URL chosen by the caller)
        if r.status != 200:
            raise RuntimeError(f"pulse: state keys: HTTP {r.status}")
        return parse_state_keys(r.read(1 << 20))


async def fetch_state_keys(base_url: str, timeout: float = 10.0) -> List[StateKey]:
    """Async fetch_state_keys_sync, for state_keys_func: `state_keys_func=lambda: fetch_state_keys("https://events.example.com")`."""
    return await asyncio.get_running_loop().run_in_executor(None, fetch_state_keys_sync, base_url, timeout)


# What a subscription does with a message after its check.
DELIVER, DROP, RETRY = "deliver", "drop", "retry"

KEY_REFRESH = 60.0  # earliest re-fetch after a successful fetch, when a key is unknown
KEY_BACKOFF = 10.0  # earliest new attempt after a failed fetch
DEFAULT_MAX_DELIVERIES = 10

KeysFunc = Callable[[], Awaitable[Sequence[StateKey]]]


class StateVerifier:
    """The verification settings and key cache of one subscription (the Go SDK's stateVerify)."""

    def __init__(self, keys: Sequence[StateKey] = (), keys_func: Optional[KeysFunc] = None, off: bool = False,
                 max_deliveries: int = 0, now: Callable[[], float] = _time.monotonic) -> None:
        self.keys = list(keys)
        self.keys_func = keys_func
        self.off = off
        self.max_deliveries = max_deliveries if max_deliveries > 0 else DEFAULT_MAX_DELIVERIES
        self._now = now
        self._fetched: List[StateKey] = []
        self._last: Optional[float] = None
        self._retry_at = 0.0
        self._missing_reported = False

    def give_up(self, num_delivered: int, max_deliver: int = 0) -> bool:
        """Whether an event delivered num_delivered times must be termed rather than nak'd again."""
        limit = self.max_deliveries
        if 0 < max_deliver < limit:
            limit = max_deliver
        return num_delivered >= limit

    async def _keys_for(self, refresh: bool) -> Tuple[List[StateKey], Optional[Exception]]:
        if self.keys_func is None:
            return self.keys, None
        now = self._now()
        due = now >= self._retry_at
        if due and self._last is not None:
            due = refresh and now - self._last >= KEY_REFRESH
        err: Optional[Exception] = None
        if due:
            self._retry_at = now + KEY_BACKOFF
            try:
                self._fetched = list(await asyncio.wait_for(self.keys_func(), 10))
                self._last, self._retry_at = self._now(), 0.0
            except Exception as e:  # noqa: BLE001 (any fetch failure is retryable)
                self._retry_at = self._now() + KEY_BACKOFF
                err = e
        elif self._last is None:
            err = RuntimeError("pulse: state keys not fetched yet (retrying)")
        return self.keys + self._fetched, err

    async def prefetch(self) -> None:
        if not self.off and self.keys_func is not None:
            await self._keys_for(False)

    async def check(self, subject: str, headers: Optional[HeaderValues], data: bytes) -> Tuple[str, Optional[Exception]]:
        """Classifies one message: (DELIVER|DROP|RETRY, error to report or None; DROP without an error is silent)."""
        if self.off or not covered(subject):
            return DELIVER, None
        if not self.keys and self.keys_func is None:
            first = None if self._missing_reported else StateKeysMissing(
                "pulse: state change events dropped: no state keys configured (see state_keys, state_keys_func, "
                "unverified_state_changes)")
            self._missing_reported = True
            return DROP, first
        keys, fetch_err = await self._keys_for(False)
        err: Optional[StateSignatureError] = None
        try:
            verify_state_change(subject, headers, data, keys)
        except StateSignatureError as e:
            err = e
        if self.keys_func is not None and isinstance(err, UnknownKey):  # possibly rotated: re-fetch within bounds
            keys, ferr = await self._keys_for(True)
            fetch_err = fetch_err or ferr
            err = None
            try:
                verify_state_change(subject, headers, data, keys)
            except StateSignatureError as e:
                err = e
        if err is None:
            return DELIVER, None
        if self.keys_func is not None and isinstance(err, UnknownKey):  # the key may appear at the next fetch
            msg = f"pulse: state change event not verified: {subject}: {err}"
            if fetch_err is not None:
                msg += f" (state keys: {fetch_err})"
            return RETRY, StateUnverified(msg)
        return DROP, StateUnverified(f"pulse: state change event not verified: {subject}: {err}")
