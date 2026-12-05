"""Schemathesis hooks of the Tender Service run (test/schemathesis/run.sh).

Generated Idempotency-Key values repeat across requests (the spec example,
short strings, a case re-sent with another body by a check), and a key used
again with another body answers 422 IDEMPOTENCY_KEY_REUSED (LLD §10.3 rule 3).
Each key is replaced, just before the call, by a digest of the call's number
in the run and the request, so every call has its own key. A key within the
spec's 1 to 255 characters becomes at least 64 digest characters, as a short
key has too few values to stay unique; a longer key keeps its length and stays
outside the bound. An absent or empty key is left as generated. The run's
tenant is fresh, so no key meets one of an earlier run.

The sign-in time (x-auth-time) is set on every call to the moment of the
call, so a run longer than the 900 second fresh-authentication limit
(FRESH_AUTH_MAX_AGE_SECONDS) still signs every call in freshly. The fresh_sign_in
check fails a call that a fresh-authentication route refuses with
401 FRESH_AUTHENTICATION_REQUIRED, instead of accepting the 401.
"""
import datetime
import hashlib
import itertools
import json

import schemathesis

KEY = "Idempotency-Key"
KEY_MAX = 255
KEY_MIN_UNIQUE = 64
AUTH_TIME = "x-auth-time"
_calls = itertools.count(1)


def _now():
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _digest(case):
    body = case.body if not isinstance(case.body, bytes) else case.body.hex()
    raw = json.dumps(
        [next(_calls), case.method, case.path, case.path_parameters, case.query, body],
        sort_keys=True,
        default=repr,
    )
    return hashlib.sha256(raw.encode()).hexdigest()


@schemathesis.hook
def before_call(ctx, case, **kwargs):
    if case.headers is None:
        case.headers = {}
    headers = case.headers
    headers[AUTH_TIME] = _now()
    if KEY not in headers:
        return
    value = headers[KEY]
    if isinstance(value, str) and value:
        digest = _digest(case)
        length = len(value) if len(value) > KEY_MAX else max(len(value), KEY_MIN_UNIQUE)
        headers[KEY] = (digest * (length // len(digest) + 1))[:length]


@schemathesis.check
def fresh_sign_in(ctx, response, case):
    """Every call carries a sign-in time of that moment, so a fresh-authentication route never refuses it as stale."""
    if response.status_code != 401:
        return None
    try:
        code = json.loads(response.text).get("errorCode")
    except (ValueError, AttributeError):
        return None
    if code == "FRESH_AUTHENTICATION_REQUIRED":
        raise AssertionError(f"401 FRESH_AUTHENTICATION_REQUIRED although x-auth-time was {case.headers.get(AUTH_TIME)}")
    return None
