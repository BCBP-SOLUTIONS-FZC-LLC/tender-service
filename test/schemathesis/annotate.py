#!/usr/bin/env python3
"""Writes the reason of every entry of test/schemathesis/baseline.json.

Each entry is a failure recorded as a finding: the code and api/openapi.yaml
(or the LLD) disagree, and the behaviour stays until the design owners decide.
A server error is never recorded here; it is fixed in the code. Run after
`bash test/schemathesis/run.sh --baseline-update`.

Usage: python3 test/schemathesis/annotate.py [baseline]
"""
import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
BASELINE = Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / "test/schemathesis/baseline.json"

KEY_REQUIRED = {
    "POST /api/v1/tenders/{tender_id}/clarifications/{clarification_id}/acceptance",
    "POST /api/v1/tenders/{tender_id}/clarifications/{clarification_id}/response",
    "POST /api/v1/tenders/{tender_id}/gaps/{gap_id}/resolution",
    "PUT /api/v1/tenders/{tender_id}/deliverables/{deliverable_id}/profile-version",
}

STATUS = {
    "400": "The operation answers 400 VALIDATION_FAILED to a request the spec does not refuse; the spec lists no 400 for it.",
    "404": "The operation answers 404 for an unknown or unreadable id (TENDER_NOT_FOUND or the resource's code); the spec lists no 404 for it.",
    "415": "The operation answers 415 UNSUPPORTED_MEDIA_TYPE to a body that is not JSON (LLD §5.1); the spec lists no 415 for it.",
    "422": "The operation answers 422 (a domain rule, or IDEMPOTENCY_KEY_REUSED for a key the spec's length bounds exclude); the spec lists no 422 for it.",
}


def reason(e):
    op, check, sig = e["operation"], e["check"], e["signature"]
    if check == "status_code_conformance":
        return STATUS.get(sig, f"The operation answers {sig}, which the spec does not list.")
    if check == "positive_data_acceptance":
        if op in KEY_REQUIRED and sig == "400":
            return ("The code requires Idempotency-Key (400 IDEMPOTENCY_KEY_REQUIRED) where the spec and the LLD make it optional, "
                    "and validates the body more strictly than the spec.")
        if sig == "400":
            return ("The code validates more than the spec states: required or non-empty fields, control characters, unknown fields, "
                    "value formats and bounds the schema leaves open.")
        if sig == "422":
            return "A schema-valid request breaks a domain rule the spec does not state, and answers 422."
        if sig == "413":
            return "A declared size above the configured upload limit answers 413 UPLOAD_TOO_LARGE; the schema states no maximum."
        if sig == "415":
            return "A schema-valid request is answered 415; the spec gives the operation no 415."
    if check == "negative_data_rejection":
        if op == "DELETE /api/v1/stage-bindings/{workflow_id}":
            return ("A workflow id that is not a UUID names no binding, so the removal answers 204 (LLD §5.2.1.7.3: removing an absent "
                    "binding answers 204); the spec declares the path parameter a UUID.")
        return "The code accepts an Idempotency-Key of 1 to 255 characters; the spec bounds it to 8 to 128."
    if check == "response_schema_conformance":
        return "The response carries null for a field the spec does not mark nullable."
    return "Recorded as a finding: the code and the spec disagree."


def main():
    data = json.loads(BASELINE.read_text())
    for e in data["entries"]:
        e["reason"] = reason(e)
    BASELINE.write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n")
    print(f"{len(data['entries'])} entries annotated in {BASELINE}")


if __name__ == "__main__":
    main()
