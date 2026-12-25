#!/usr/bin/env python3
"""Writes the reason of every entry of test/schemathesis/baseline.json.

Each entry is a failure recorded as a finding: the code and api/openapi.yaml
(or the LLD) disagree, and the behaviour stays until the design owners decide.
A server error is never recorded here; it is fixed in the code. Every entry
needs its own reason in REASONS, naming the field, rule or status involved;
the script fails on an entry without one, on a reason given twice and on a
reason no entry uses. Run after `bash test/schemathesis/run.sh --baseline-update`.

Usage: python3 test/schemathesis/annotate.py [baseline]
"""
import json
import sys
from collections import Counter
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
BASELINE = Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / "test/schemathesis/baseline.json"

T = "/api/v1/tenders/{tender_id}"
POS, NEG = "positive_data_acceptance", "negative_data_rejection"
UNKNOWN = "an unknown body field (LLD §12.10; the schema does not set additionalProperties: false)"
CONTROL = "a control character"
EMPTY = 'an empty string answers "is required"'

REASONS = {
    ("DELETE /api/v1/stage-bindings/{workflow_id}", NEG, "204"):
        "A workflow id that is not a UUID names no binding, so the removal answers 204 (LLD §5.2.1.7.3: removing an "
        "absent binding answers 204); the spec declares the path parameter a UUID.",
    (f"DELETE {T}/shared-departments/{{department_id}}", "status_code_conformance", "422"):
        "A department_id that is not an active department of the tenant, malformed ids included, answers 422 "
        "DEPARTMENT_NOT_ACTIVE; the spec and the LLD facet list only the common errors for this route.",

    (f"DELETE {T}/clarifications/{{clarification_id}}", POS, "400"):
        'A record_version query value above the int64 range answers 400 "is required"; the spec types the parameter '
        "as an integer with no format or bound.",
    (f"DELETE {T}/documents/{{document_id}}/versions/{{version_id}}", POS, "400"):
        f"The removal body refuses {UNKNOWN} with 400.",
    (f"DELETE {T}/sections/{{section_id}}/draft", POS, "400"):
        'A record_version query value below 1 answers 400 "is required"; the spec types the parameter as an integer '
        "with no minimum.",
    (f"GET {T}/clarifications/export", POS, "400"):
        'A package_id that names no Package of the Tender answers 400 "is not a Package of the Tender" on package_id '
        "(LLD §5.2.3.6.10); the spec accepts any UUID there.",
    (f"GET {T}/key-information", POS, "400"):
        'A version_no query value above the platform int range answers 400 "is not a positive integer"; the spec '
        "gives the integer a minimum of 1 and no maximum.",
    (f"GET {T}/risk-profile", POS, "400"):
        'A version query value below 1 answers 400 "is not a version number"; the spec types the parameter as an '
        "integer with no minimum.",
    ("PATCH /api/v1/tenant-settings", POS, "400"):
        f"The tenant settings update refuses {UNKNOWN} with 400.",
    ("PATCH /api/v1/tenant-settings", POS, "422"):
        "A two_person_rule_off_reason is accepted only in the patch that switches the two-person rule off, and any "
        "other patch answers 422 SETTING_OUT_OF_RANGE (LLD §7.6.14); the schema cannot tie the reason to the switch.",
    (f"PATCH {T}", POS, "422"):
        "A client_id that names no client of the tenant answers 422 CLIENT_REFERENCE_INVALID; the spec accepts any "
        "UUID there.",
    (f"PATCH {T}", POS, "400"):
        'A Tender update carrying only record_version answers "the request changes no field", and estimated_value '
        f"and estimated_value_currency must be set together; the schema states neither. It also refuses {UNKNOWN}.",
    (f"PATCH {T}/clarifications/{{clarification_id}}", POS, "400"):
        f"On a clarification update, question or reference as {EMPTY}; the schema gives both no minLength. The body "
        f"also refuses {UNKNOWN}.",
    (f"PATCH {T}/compliance-items/{{item_id}}", POS, "400"):
        f"On a compliance item update, requirement as {EMPTY}, and {CONTROL} in field_key, requirement or "
        "qualification_wording answers 400; the schema sets no minLength and no character rule.",
    (f"PATCH {T}/key-information/fields/{{field_key}}", POS, "400"):
        f'kti_version_no 0 answers "is required" (the schema gives the integer no minimum), and extract_id as '
        f"{EMPTY} or holding {CONTROL} answers 400.",
    (f"PATCH {T}/sections/{{section_id}}/comments/{{comment_id}}", POS, "400"):
        f'The comment update answers "resolved and record_version are required" on the resolved field, and refuses '
        f"{UNKNOWN}.",
    ("GET /api/v1/handovers", POS, "400"):
        "A cursor that is base64url JSON of another shape than the held list's own answers 400 INVALID_CURSOR; the "
        "spec types the cursor as a free string.",
    ("POST /api/v1/handovers/{handover_id}/links/{link_no}/files", POS, "400"):
        'An empty document_role on a link recording answers 400 "is required"; the schema gives document_role no '
        "minLength.",
    ("POST /api/v1/handovers/{handover_id}/links/{link_no}/upload-urls", POS, "400"):
        "A size_bytes above the int64 range on a link upload slot cannot be decoded and answers 400; the schema gives "
        "size_bytes a minimum of 1 and no maximum.",
    ("POST /api/v1/handovers/{handover_id}/match", POS, "400"):
        f"A note holding {CONTROL} answers 400 on a handover decision (LLD §12.10); the schema sets no character rule "
        "on note.",
    ("POST /api/v1/documents/{document_id}/versions/{version_id}/purge", POS, "400"):
        f"The purge body refuses {UNKNOWN} with 400.",
    ("POST /api/v1/tenders", POS, "400"):
        'The title is trimmed before its length check, so a whitespace-only title answers "has the wrong length" '
        "(the schema's minLength 1 counts the spaces); estimated_value and estimated_value_currency must be set "
        "together.",
    (f"POST {T}/acceptance", POS, "400"):
        f"Acceptance refuses {CONTROL} in note or in the Idempotency-Key header (the schemas set no character rule) "
        f"and {UNKNOWN}.",
    (f"POST {T}/access-grants", POS, "400"):
        f"A new access grant refuses {UNKNOWN} with 400.",
    (f"POST {T}/automation-runs/{{run_id}}/cancel", POS, "400"):
        f"Cancelling an automation run refuses {UNKNOWN} with 400.",
    (f"POST {T}/clarifications", POS, "422"):
        "A clarification that names both or neither of raised_by_department_id and the counterparty direction answers "
        "422 CLARIFICATION_DIRECTION_INVALID, a rule the schema does not state.",
    (f"POST {T}/clarifications", POS, "400"):
        f"A new clarification answers reference as {EMPTY} (the schema gives reference no minLength) and refuses "
        f"{UNKNOWN}.",
    (f"POST {T}/clarifications/{{clarification_id}}/acceptance", POS, "400"):
        f"Clarification acceptance answers note as {EMPTY}; the schema gives note no minLength. The body also refuses "
        f"{UNKNOWN}.",
    (f"POST {T}/clarifications/{{clarification_id}}/follow-up", POS, "400"):
        f"A follow-up question holding {CONTROL} answers 400; the schema sets no character rule.",
    (f"POST {T}/clarifications/{{clarification_id}}/issue", POS, "400"):
        f"Issuing a clarification refuses {CONTROL} in the Idempotency-Key header (the spec sets no character rule) "
        f"and {UNKNOWN}.",
    (f"POST {T}/clarifications/{{clarification_id}}/response", POS, "400"):
        f"A clarification response holding {CONTROL} answers 400, and the body refuses {UNKNOWN}.",
    (f"POST {T}/compliance-items", POS, "400"):
        f"A new compliance item answers requirement as {EMPTY}; the schema gives requirement no minLength.",
    (f"POST {T}/compliance-items/{{item_id}}/restore", POS, "400"):
        f"Restoring a compliance item refuses {UNKNOWN} with 400.",
    (f"POST {T}/compliance-items/{{item_id}}/withdraw", POS, "400"):
        f"Withdrawing a compliance item refuses {UNKNOWN} with 400.",
    (f"POST {T}/contract-execution", POS, "400"):
        f"Recording contract execution refuses {UNKNOWN} with 400.",
    (f"POST {T}/counterparty-responses", POS, "400"):
        f"A counterparty response answers counterparty_reason, notes or reason_category as {EMPTY}; the schema gives "
        "them no minLength.",
    (f"POST {T}/counterparty-responses/{{response_id}}/correction", POS, "400"):
        f"A counterparty response correction answers counterparty_reason, notes or reason_category as {EMPTY}, and "
        f"refuses {UNKNOWN}.",
    (f"POST {T}/counterparty-withdrawal", POS, "400"):
        f"A counterparty withdrawal party holding {CONTROL} answers 400 (the schema sets no character rule), and the "
        f"body refuses {UNKNOWN}.",
    (f"POST {T}/decisions", POS, "400"):
        f"A new decision answers outcome, rationale, reason_category or step_key as {EMPTY}, and {CONTROL} in outcome "
        "or rationale answers 400; the schema sets no minLength and no character rule.",
    (f"POST {T}/access-grants", POS, "422"):
        "A grantee who is not an active member of the tenant answers 422 GRANTEE_NOT_ACTIVE_MEMBER (LLD §5.2.1.10); "
        "the schema accepts any UUID, and only a run against Org and Membership reaches the rule.",
    (f"POST {T}/compliance-items", POS, "422"):
        "Fields that do not fit the item kind, such as a clarification_item_id of another clarification, answer 422 "
        "COMPLIANCE_FIELDS_INVALID (LLD §5.2.6.4); the schema cannot state rules between records.",
    (f"POST {T}/decisions", POS, "422"):
        "An outcome that is not legal for the decision kind answers 422 DECISION_OUTCOME_INVALID (LLD §5.2.4.1: the "
        "pair of kind and outcome is one of the sixteen legal pairs); the schema types outcome as a free string.",
    (f"POST {T}/decisions/{{decision_id}}/approvals", POS, "400"):
        f"A decision approval refuses {UNKNOWN} with 400.",
    (f"POST {T}/decisions/{{decision_id}}/cancel", POS, "400"):
        f"Cancelling a decision refuses {UNKNOWN} with 400.",
    (f"POST {T}/deliverables/{{deliverable_id}}/abandon", POS, "400"):
        f"An abandon reason holding {CONTROL} answers 400; the schema sets no character rule.",
    (f"POST {T}/deliverables/{{deliverable_id}}/approval", POS, "400"):
        f"A Deliverable approval answers outcome as {EMPTY} (the schema says it defaults to approved and gives no "
        f"minLength) and refuses {UNKNOWN}.",
    (f"POST {T}/deliverables/{{deliverable_id}}/automation-runs", POS, "400"):
        'Every recipients item must name a kind and an id ("each names a kind of user or department and an id"), a '
        f"rule the item schema does not require; {CONTROL} in the Idempotency-Key header also answers 400.",
    (f"POST {T}/deliverables/{{deliverable_id}}/file-upload-urls", POS, "413"):
        "A size_bytes above the configured upload limit answers 413 UPLOAD_TOO_LARGE; the schema gives size_bytes no "
        "maximum.",
    (f"POST {T}/deliverables/{{deliverable_id}}/file-upload-urls", POS, "400"):
        f"A Deliverable file upload URL request answers file_name as {EMPTY} (the schema gives it no minLength), "
        f"and file_name holding {CONTROL} answers 400.",
    (f"POST {T}/deliverables/{{deliverable_id}}/force-back", POS, "400"):
        f"A force-back reason or Idempotency-Key header holding {CONTROL} answers 400; the spec sets no character "
        "rule.",
    (f"POST {T}/deliverables/{{deliverable_id}}/outline-release", POS, "400"):
        'An outline_version below 1 answers "is a positive integer"; the schema types it as an integer with no '
        "minimum.",
    (f"POST {T}/deliverables/{{deliverable_id}}/reopen", POS, "400"):
        f"Reopening a Deliverable refuses {UNKNOWN} with 400.",
    (f"POST {T}/deliverables/{{deliverable_id}}/review-submission", POS, "400"):
        f"Submitting a Deliverable for review refuses {UNKNOWN} with 400.",
    (f"POST {T}/documents", POS, "422"):
        "Registering documents whose upload_id names no uploaded object answers 422 UPLOAD_OBJECT_MISSING; the "
        "schema states no such precondition.",
    (f"POST {T}/documents", POS, "400"):
        'A documents[].package_id without vendor_id (or the reverse) answers 400 "is required with package_id" '
        f"or \"is required with vendor_id\", a pairing the schema gives in prose and does not declare; the body also refuses {UNKNOWN}.",
    (f"POST {T}/documents/archive-upload-urls", POS, "400"):
        f"An archive upload name holding {CONTROL} answers 400; the schema sets no character rule.",
    (f"POST {T}/documents/upload-urls", POS, "400"):
        'An empty files array answers "is required" (the schema gives files no minItems), and files[].client_file_id '
        f"holding {CONTROL} answers 400.",
    (f"POST {T}/documents/{{document_id}}/versions/{{version_id}}/materiality", POS, "400"):
        f"Marking a document version's materiality refuses {UNKNOWN} with 400.",
    (f"POST {T}/documents/{{document_id}}/versions/{{version_id}}/move", POS, "400"):
        f"Moving a document version refuses {CONTROL} in the Idempotency-Key header (the spec sets no character rule) "
        f"and {UNKNOWN}.",
    (f"POST {T}/gaps/{{gap_id}}/resolution", POS, "400"):
        f"A gap resolution answers assumption, value or note as {EMPTY} (no minLength in the schema), and note "
        f"holding {CONTROL} answers 400.",
    (f"POST {T}/hold", POS, "400"):
        f"Putting a Tender on hold refuses {UNKNOWN} with 400.",
    (f"POST {T}/lapse", POS, "400"):
        f"A lapse reason holding {CONTROL} answers 400 (the schema sets no character rule), and the body refuses "
        f"{UNKNOWN}.",
    (f"POST {T}/participation-questions/{{question_id}}/answer", POS, "400"):
        "A record_version above the int64 range (9223372036854775808) answers 400 \"the body is not a valid "
        "request\"; the schema types record_version as an integer with no format or bound.",
    (f"POST {T}/rejection", POS, "400"):
        f"A rejection rationale or Idempotency-Key header holding {CONTROL} answers 400, and the body refuses "
        f"{UNKNOWN}.",
    (f"POST {T}/resume", POS, "400"):
        f"Resuming a Tender refuses {UNKNOWN} with 400.",
    (f"POST {T}/sections/{{section_id}}/comments", POS, "400"):
        f"A new comment answers quoted_passage or body as {EMPTY}; the schema gives quoted_passage no minLength and "
        "requires no field.",
    (f"POST {T}/sections/{{section_id}}/generations", POS, "400"):
        'A regenerate object must name the base generation and its Section version ("names the base generation and '
        'its Section version"); the schema requires no property of it.',
    (f"POST {T}/sections/{{section_id}}/reviews", POS, "400"):
        'Every additional_returns item must name section_id and content_version_id ("names a section_id and a '
        f'content_version_id"), which the item schema does not require; the body also refuses {UNKNOWN}.',
    (f"POST {T}/sections/{{section_id}}/versions", POS, "400"):
        'A source of draft without draft_record_version answers "is required with source draft", and generation_id '
        f"as {EMPTY}; the schema states neither.",
    (f"POST {T}/submissions", POS, "422"):
        "A package_id answers 422 SUBMISSION_REFERENCE_INVALID (only the Package issue route names a Package), and a short "
        "generated Idempotency-Key reused with another body answers 422 IDEMPOTENCY_KEY_REUSED.",
    (f"POST {T}/submissions", POS, "400"):
        "A sent_at later than 5 minutes from now or earlier than the Tender's received time answers 400, a window "
        f"the schema does not state; the body also refuses {UNKNOWN}.",
    (f"POST {T}/submissions/{{submission_id}}/correction", POS, "400"):
        f"A submission correction refuses {UNKNOWN} with 400.",
    (f"POST {T}/workflows", POS, "422"):
        "A workflow_id with no stage binding for the tenant answers 422 WORKFLOW_NOT_BOUND; the spec accepts any "
        "UUID there.",
    (f"POST {T}/workflows", POS, "400"):
        f"Starting a Stage refuses {UNKNOWN} with 400.",
    (f"POST {T}/workflows/{{stage_id}}/cancel", POS, "400"):
        f"A Stage cancel reason holding {CONTROL} answers 400; the schema sets no character rule.",
    (f"POST {T}/workflows/{{stage_id}}/steps/{{step_id}}/assignee-override", POS, "400"):
        f"An assignee override refuses {UNKNOWN} with 400.",
    (f"POST {T}/workflows/{{stage_id}}/steps/{{step_id}}/completion", POS, "400"):
        f"A step completion outcome holding {CONTROL} answers 400; the schema sets no character rule.",
    ("POST /api/v1/terminal-failures/{failure_id}/dismiss", POS, "400"):
        f"Dismissing a terminal failure with a note holding {CONTROL} answers 400; the schema sets no character rule.",
    ("POST /api/v1/terminal-failures/{failure_id}/replay", POS, "400"):
        f"Replaying a terminal failure refuses {UNKNOWN} with 400.",
    ("PUT /api/v1/approval-limits", POS, "400"):
        "An approval limits record_version above the int64 range answers 400 (the schema gives the integer no format "
        f"or bound), and the body refuses {UNKNOWN}.",
    ("PUT /api/v1/company-positions", POS, "400"):
        f"The company positions body refuses {UNKNOWN} with 400, at the top level or inside a positions item.",
    ("PUT /api/v1/drafting-preferences/{capability}", POS, "400"):
        f"A capability path value holding {CONTROL} answers 400; the spec sets no character rule on it.",
    ("PUT /api/v1/exchange-rates", POS, "400"):
        'A record_version above the int64 range answers 400 "the body is not a valid request"; the schema gives the '
        f"integer no bound. The exchange rates body also refuses {UNKNOWN}.",
    ("PUT /api/v1/stage-bindings/{workflow_id}", POS, "422"):
        "A per-package binding for a Stage type other than subcontractor procurement or vendor bid evaluation "
        "answers 422 WORKFLOW_BINDING_INVALID; the schema does not state the rule.",
    ("PUT /api/v1/stage-bindings/{workflow_id}", POS, "400"):
        f"A Stage binding body refuses {UNKNOWN} with 400.",
    (f"PUT {T}/bid-cost", POS, "400"):
        'amount and currency must be set together ("is set together with currency"), a pairing the schema does '
        f"not state; the body also refuses {UNKNOWN}.",
    (f"PUT {T}/classification", POS, "400"):
        f"A classification note holding {CONTROL} answers 400 (the schema sets no character rule), and the body "
        f"refuses {UNKNOWN}.",
    (f"PUT {T}/deliverables/{{deliverable_id}}/file", POS, "400"):
        f'The Deliverable file upload answers "is not a valid key" for an Idempotency-Key holding {CONTROL}; the spec '
        "sets no character rule on the header.",
    (f"PUT {T}/deliverables/{{deliverable_id}}/profile-version", POS, "400"):
        f"The profile-version move answers profile_version as {EMPTY}; the schema gives the string no minimum length.",
    (f"PUT {T}/documents/{{document_id}}/versions/{{version_id}}/role", POS, "400"):
        'An expected_role_version of 0 or below answers "is required" (the schema gives the integer no minimum), and '
        f"document_role holding {CONTROL} answers 400.",
    (f"PUT {T}/restriction", POS, "400"):
        'Every retained_grants item must carry user_id and access_level ("each grant needs a user_id and an '
        'access_level"), which GrantInput does not require in this body.',
    (f"PUT {T}/returnables/{{field_key}}/mark", POS, "400"):
        'kti_version_no is optional in the schema but absent or 0 answers "is required".',
    (f"PUT {T}/sections/{{section_id}}/draft", POS, "400"):
        f"A Section draft text holding {CONTROL} answers 400 (the schema sets no character rule), and the body "
        f"refuses {UNKNOWN}.",
    (f"DELETE {T}/partners/{{partner_id}}", POS, "400"):
        'An entry_version query value above the int64 range answers 400 "is required and at least 1"; the spec types '
        "the parameter as an integer with no format or bound.",
    (f"GET {T}/clarifications/export", "allow_header_conformance", "|DELETE,PATCH"):
        "The router matches the path against PATCH and DELETE /clarifications/{clarification_id} with clarification_id "
        "export, so an OPTIONS answer advertises both; the spec documents GET on this path only.",
    (f"GET {T}/securities/coverage", "allow_header_conformance", "|PATCH"):
        "The router matches the path against PATCH /securities/{security_id} with security_id coverage, so an OPTIONS "
        "answer advertises PATCH, which then answers 404 SECURITY_NOT_FOUND; the spec documents GET on this path only.",
    (f"PATCH {T}/packages/{{package_id}}", POS, "400"):
        f'A Package update answers name as {EMPTY} and record_version 0 as "is required"; the schema gives name no '
        f"minLength and record_version no minimum. The body also refuses {UNKNOWN}.",
    (f"PATCH {T}/packages/{{package_id}}/invitations/{{invitation_id}}", POS, "400"):
        "A record_version above the int64 range answers 400 \"the body is not a valid request\"; the schema types it "
        "as an integer with no format or bound.",
    (f"PATCH {T}/partners/{{partner_id}}", POS, "400"):
        "An entry_version above the int64 range answers 400 \"the body is not a valid request\"; the schema types it "
        "as an integer with no format or bound.",
    (f"PATCH {T}/post-bid-items/{{item_id}}", POS, "400"):
        f'A post-bid item update answers text as {EMPTY} and record_version 0 as "is required"; the schema gives text '
        "no minLength and record_version no minimum.",
    (f"PATCH {T}/securities/{{security_id}}", POS, "400"):
        'An amount of 0 answers 400 "is not an amount above zero with at most two decimals"; the '
        "schema types amount as a decimal string that admits zero. record_version 0 answers \"is required\".",
    ("POST /api/v1/privacy/erasure-requests", POS, "400"):
        'A field of another subject kind, such as owner_id on a user subject, answers 400 "is not used by this '
        'subject kind"; the schema lists every field as optional and states no pairing by kind.',
    ("POST /api/v1/privacy/erasure-requests", POS, "422"):
        "A user_id or other subject that does not exist in the tenant answers 422 ERASURE_SUBJECT_UNKNOWN "
        "(LLD §19.4); the schema accepts any UUID.",
    ("POST /api/v1/privacy/subject-access-requests", "status_code_conformance", "415"):
        "A request with no body or no application/json media type answers 415 UNSUPPORTED_MEDIA_TYPE (LLD §5.1: "
        "another content type is 415); the spec and the route card list the common errors without it.",
    ("POST /api/v1/public/tenant-exports/{export_id}/parts/{part_name}/content", POS, "400"):
        f"The part download body refuses {UNKNOWN} with 400.",
    ("POST /api/v1/tenant-documents", POS, "400"):
        f"A tenant document item answers media_type as {EMPTY} (\"is not a media type\"); the schema gives it no "
        "minLength or pattern.",
    ("POST /api/v1/tenant-documents/upload-urls", POS, "400"):
        'An empty files array answers "is required"; the schema gives files no minItems.',
    (f"POST {T}/counterparty-responses", POS, "422"):
        "A response whose fields do not fit its kind, such as an award_kind or awarded_on on an eoi_reply, answers "
        "422 RESPONSE_FIELDS_INVALID (LLD §7.4.18 step 2); the schema cannot tie fields to the kind.",
    (f"POST {T}/packages", POS, "400"):
        f"A new Package answers name as {EMPTY}; the schema gives name no minLength.",
    (f"POST {T}/packages/{{package_id}}/abandon", POS, "400"):
        f"Abandoning a Package refuses {UNKNOWN} with 400.",
    (f"POST {T}/packages/{{package_id}}/invitations", POS, "400"):
        f"A new invitation refuses {UNKNOWN} with 400.",
    (f"POST {T}/packages/{{package_id}}/invitations/{{invitation_id}}/status", POS, "400"):
        'An invitation status move answers withdrawn_reason on any status but withdrawn as "is set on withdrawn '
        'only" and record_version 0 as "is required"; the schema states neither.',
    (f"POST {T}/packages/{{package_id}}/issue", POS, "400"):
        "A Package issue with a record_version above the int64 range answers 400 \"the body is not a valid "
        "request\"; the schema types it as an integer with no format or bound.",
    (f"POST {T}/packages/{{package_id}}/retender", POS, "400"):
        "A re-tender record_version above the int64 range answers 400 \"the body is not a valid request\"; the "
        "schema types it as an integer with no format or bound.",
    (f"POST {T}/partners", "negative_data_rejection", "201"):
        "A null contributions list is read as absent and the partner is created; the schema types "
        "contributions as an array that is not nullable.",
    (f"POST {T}/partners", POS, "400"):
        f"A partner organisation holding {CONTROL} answers 400; the schema sets no character rule.",
    (f"POST {T}/post-bid-items", POS, "400"):
        f"A new post-bid item answers text as {EMPTY}; the schema gives text no minLength.",
    (f"POST {T}/pricing-handoffs", POS, "400"):
        f"A pricing hand-off refuses {UNKNOWN} with 400.",
    (f"POST {T}/pricing-handoffs", POS, "422"):
        "Document version ids that name no live version of the Tender answer 422 PRICING_INPUT_MISSING "
        "(LLD §5.2.6.3); the schema accepts any UUID.",
    (f"POST {T}/sections/{{section_id}}/versions/{{version_id}}/library-promotion", POS, "400"):
        f"A library promotion text or title holding {CONTROL} answers 400; the schema sets no character rule.",
    (f"POST {T}/sections/{{section_id}}/versions/{{version_id}}/library-promotion", "status_code_conformance", "415"):
        "A request with no body or no application/json media type answers 415 UNSUPPORTED_MEDIA_TYPE (LLD §5.1); "
        "the spec lists no 415 for this route.",
    (f"POST {T}/securities", POS, "400"):
        'A new security answers an amount of 0 with 400 "is not an amount above zero with at most two decimals"; '
        "the schema types amount as a decimal string that admits zero.",
    (f"POST {T}/securities/{{security_id}}/status", POS, "400"):
        'A security status move answers document_version_id and valid_until on any status but received or extended '
        'with 400 "is set on received and extended only", and record_version 0 as "is required"; the schema '
        "states neither.",
    (f"PUT {T}/packaging-rules", "negative_data_rejection", "200"):
        "A null required_forms list is read as absent and the rule set is stored; the schema types "
        "required_forms as an array that is not nullable.",
    (f"PUT {T}/packaging-rules", POS, "422"):
        "A source that is no Deliverable key or document role of the Tender's profile, and an empty form title, "
        "answer 422 PACKAGING_RULES_INVALID (LLD §7.4.24 item 3); the schema cannot name the profile's keys.",
    ("POST /api/v1/privacy/erasure-requests", "status_code_conformance", "415"):
        "An erasure request with no body or no application/json media type answers 415 UNSUPPORTED_MEDIA_TYPE (LLD "
        "§5.1); the spec lists no 415 for this route.",
    ("POST /api/v1/tenant-documents", "status_code_conformance", "415"):
        "A tenant document registration with no body or no application/json media type answers 415 "
        "UNSUPPORTED_MEDIA_TYPE (LLD §5.1); the spec lists no 415 for this route.",
    ("POST /api/v1/tenant-documents/upload-urls", "status_code_conformance", "415"):
        "A tenant upload URL request with no body or no application/json media type answers 415 "
        "UNSUPPORTED_MEDIA_TYPE (LLD §5.1); the spec lists no 415 for this route.",
    ("POST /api/v1/privacy/subject-access-requests", "ensure_resource_availability", ""):
        "The export of a pending subject access request answers 404 PRIVACY_REQUEST_NOT_FOUND until the subject "
        "access job completes it (LLD §5.2.1.13.5); the spec links the created request to the export route.",
    (f"POST {T}/partners", POS, "422"):
        "Shares that total more than 100 percent answer 422 PARTNER_RULE_VIOLATED; the schema bounds each share_pct "
        "and cannot state the sum across partners.",
    (f"PUT {T}/packaging-rules", POS, "400"):
        "A record_version above the int64 range answers 400 \"the body is not a valid request\" (a null rules value "
        "clears the rule set); the schema types record_version as an integer with no format or bound.",
    (f"PUT {T}/pricing-handoffs/{{handoff_id}}/result", POS, "400"):
        "A priced result with a record_version above the int64 range answers 400 \"the body is not a valid request\"; the schema types it "
        "as an integer with no format or bound.",
}


def main():
    data = json.loads(BASELINE.read_text())
    keys = [(e["operation"], e["check"], e["signature"]) for e in data["entries"]]
    missing = [k for k in keys if k not in REASONS]
    unused = [k for k in REASONS if k not in keys]
    dupes = [r for r, n in Counter(REASONS.values()).items() if n > 1]
    dupkeys = [k for k, n in Counter(keys).items() if n > 1]
    if missing or unused or dupes or dupkeys:
        for k in missing:
            print(f"no reason: {k}", file=sys.stderr)
        for k in unused:
            print(f"reason for no entry: {k}", file=sys.stderr)
        for r in dupes:
            print(f"reason given twice: {r}", file=sys.stderr)
        for k in dupkeys:
            print(f"entry recorded twice: {k}", file=sys.stderr)
        sys.exit(1)
    for e in data["entries"]:
        e["reason"] = REASONS[(e["operation"], e["check"], e["signature"])]
    BASELINE.write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n")
    print(f"{len(data['entries'])} entries annotated in {BASELINE}")


if __name__ == "__main__":
    main()
