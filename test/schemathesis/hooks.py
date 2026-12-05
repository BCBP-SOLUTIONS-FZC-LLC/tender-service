"""Schemathesis hooks of the Tender Service run (test/schemathesis/run.sh).

Generated Idempotency-Key values repeat across requests (the spec example,
short strings, a case re-sent with another body by a check), and a key used
again with another body answers 422 IDEMPOTENCY_KEY_REUSED (LLD §10.3 rule 3).
Each key is replaced, just before the call, by a digest of the call's number
in the run and the request, cut or padded to the generated key's length, so
every call has its own key and a key outside the spec's 8 to 128 characters
stays outside them. An absent or empty key is left as generated. The run's
tenant is fresh, so no key meets one of an earlier run.
"""
import hashlib
import itertools
import json

import schemathesis

KEY = "Idempotency-Key"
_calls = itertools.count(1)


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
    headers = case.headers
    if not headers or KEY not in headers:
        return
    value = headers[KEY]
    if isinstance(value, str) and value:
        digest = _digest(case)
        headers[KEY] = (digest * (len(value) // len(digest) + 1))[: len(value)]
