-- Queries of the commercial module (LLD section 4).
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- ---------- Vendor invitation history ----------

-- name: ListVendorInvitationHistory :many
-- A vendor's invitations across Tenders, newest first.
SELECT i.id AS invitation_id, i.package_id, i.round, i.status, i.offer_amount, i.offer_currency, i.selected_at,
       p.name AS package_name, p.tender_id, t.title AS tender_title, t.restricted AS tender_restricted
FROM invitation i
JOIN package p ON p.tenant_id = i.tenant_id AND p.id = i.package_id
JOIN tender t ON t.tenant_id = p.tenant_id AND t.id = p.tender_id
WHERE i.tenant_id = sqlc.arg(tenant_id) AND i.vendor_id = sqlc.arg(vendor_id)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR i.id < sqlc.narg(cursor_id)::uuid)
ORDER BY i.id DESC
LIMIT sqlc.arg(page_size);

-- ---------- Invitations ----------

-- name: ListInvitationsByPackage :many
-- The bidder list of one package round, with the vendor's name and approval status per the Tender's client.
SELECT i.id, i.package_id, i.vendor_id, i.round, i.status, i.withdrawn_reason, i.issued_submission_id, i.offer_amount,
       i.offer_currency, i.selected_at, i.record_version, i.updated_at,
       v.name AS vendor_name, v.archived_at AS vendor_archived_at, v.prequalified_until,
       v.client_approvals ->> (SELECT t.client_id::text FROM tender t WHERE t.tenant_id = i.tenant_id AND t.id = sqlc.arg(tender_id)) AS client_approval
FROM invitation i
JOIN vendor_copy v ON v.tenant_id = i.tenant_id AND v.id = i.vendor_id
WHERE i.tenant_id = sqlc.arg(tenant_id) AND i.package_id = sqlc.arg(package_id)
  AND i.round = sqlc.arg(round)
  AND (sqlc.narg(status)::invitation_status IS NULL OR i.status = sqlc.narg(status)::invitation_status)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR i.id > sqlc.narg(cursor_id)::uuid)
ORDER BY i.id
LIMIT sqlc.arg(page_size);

-- name: GetInvitationView :one
-- One invitation of a Package as the bidder list shows it.
SELECT i.id, i.package_id, i.vendor_id, i.round, i.status, i.withdrawn_reason, i.issued_submission_id, i.offer_amount,
       i.offer_currency, i.selected_at, i.record_version, i.updated_at,
       v.name AS vendor_name, v.archived_at AS vendor_archived_at, v.prequalified_until,
       v.client_approvals ->> (SELECT t.client_id::text FROM tender t WHERE t.tenant_id = i.tenant_id AND t.id = sqlc.arg(tender_id)) AS client_approval
FROM invitation i
JOIN vendor_copy v ON v.tenant_id = i.tenant_id AND v.id = i.vendor_id
WHERE i.tenant_id = sqlc.arg(tenant_id) AND i.package_id = sqlc.arg(package_id) AND i.id = sqlc.arg(id)
  AND EXISTS (SELECT 1 FROM package p WHERE p.tenant_id = i.tenant_id AND p.id = i.package_id AND p.tender_id = sqlc.arg(tender_id));

-- name: GetVendorCopy :one
SELECT id, name, archived_at FROM vendor_copy WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetInvitation :one
SELECT * FROM invitation WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetInvitationForUpdate :one
SELECT * FROM invitation WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: InsertInvitation :one
INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(package_id), sqlc.arg(vendor_id), sqlc.arg(round))
RETURNING id, status, record_version, created_at;

-- name: DeleteInvitationBeforeIssue :one
-- Before the Package is issued an invitation is an entry on the bidder list. Another invitation matches no row.
DELETE FROM invitation
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND status = 'invited' AND issued_submission_id IS NULL
RETURNING id;

-- name: SetInvitationStatus :one
-- The move trigger checks the legal pair. withdrawn_reason is set with status withdrawn and only then.
UPDATE invitation
SET status = sqlc.arg(status), withdrawn_reason = sqlc.narg(withdrawn_reason)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
RETURNING id, status, record_version;

-- name: SetInvitationOffer :one
UPDATE invitation
SET offer_amount = sqlc.arg(offer_amount), offer_currency = sqlc.arg(offer_currency)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
  AND selected_at IS NULL AND status NOT IN ('declined', 'withdrawn', 'no_response')
RETURNING id, record_version;

-- name: SetInvitationsIssued :many
-- Recording the package enquiry marks the invitations of the round that the record names.
UPDATE invitation SET issued_submission_id = sqlc.arg(issued_submission_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND package_id = sqlc.arg(package_id) AND round = sqlc.arg(round)
  AND id = ANY(sqlc.arg(invitation_ids)::text[]::uuid[]) AND issued_submission_id IS NULL
RETURNING id;

-- name: MarkInvitationOfferArrived :one
-- A vendor's offer document is filed. The invitation becomes offer_received, or late when the offer is after the due date.
-- One closed as no_response becomes late even when the due date was moved since (LLD §7.6.2 step 15).
WITH open AS (
  SELECT x.id, x.status FROM invitation x JOIN package p ON p.tenant_id = x.tenant_id AND p.id = x.package_id AND x.round = p.round
  WHERE x.tenant_id = sqlc.arg(tenant_id) AND x.package_id = sqlc.arg(package_id) AND x.vendor_id = sqlc.arg(vendor_id)
    AND x.status IN ('invited', 'acknowledged', 'no_response')
  FOR UPDATE OF x
)
UPDATE invitation i
SET status = CASE WHEN o.status = 'no_response' OR sqlc.arg(arrived_at)::timestamptz > p.offer_due_at
  THEN 'late'::invitation_status ELSE 'offer_received'::invitation_status END
FROM package p, open o
WHERE i.id = o.id AND i.tenant_id = sqlc.arg(tenant_id) AND p.tenant_id = i.tenant_id AND p.id = i.package_id
RETURNING i.id, i.package_id, i.vendor_id, i.round, o.status AS from_status, i.status;

-- name: SelectInvitation :one
-- The sealing of a vendor_selection decision. The unique partial index allows one selection per package round.
UPDATE invitation SET selected_at = sqlc.arg(selected_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND package_id = sqlc.arg(package_id) AND round = sqlc.arg(round)
  AND offer_amount IS NOT NULL AND status IN ('offer_received', 'late') AND selected_at IS NULL
RETURNING id, record_version;

-- name: WithdrawSelectedInvitation :one
-- A selection that falls away: the selected invitation of the earlier round becomes withdrawn in the re-tender transaction.
UPDATE invitation SET status = 'withdrawn', withdrawn_reason = sqlc.arg(withdrawn_reason)
WHERE tenant_id = sqlc.arg(tenant_id) AND package_id = sqlc.arg(package_id) AND selected_at IS NOT NULL AND status <> 'withdrawn'
  AND round = sqlc.arg(round)
RETURNING id, vendor_id;

-- name: WithdrawOpenInvitationsOnAbandon :many
UPDATE invitation SET status = 'withdrawn', withdrawn_reason = 'package_abandoned'
WHERE tenant_id = sqlc.arg(tenant_id) AND package_id = ANY(sqlc.arg(package_ids)::text[]::uuid[]) AND status IN ('invited', 'acknowledged')
RETURNING id, package_id, vendor_id, round;

-- name: SetRoundNoResponse :many
WITH open AS (
  SELECT x.id, x.status FROM invitation x
  WHERE x.tenant_id = sqlc.arg(tenant_id) AND x.package_id = sqlc.arg(package_id) AND x.round = sqlc.arg(round)
    AND x.status IN ('invited', 'acknowledged')
  ORDER BY x.id
  FOR UPDATE
)
UPDATE invitation i SET status = 'no_response'
FROM open o
WHERE i.tenant_id = sqlc.arg(tenant_id) AND i.id = o.id
RETURNING i.id, i.package_id, i.vendor_id, i.round, o.status AS from_status;

-- name: CountRoundOffers :one
SELECT count(*)::int FROM invitation
WHERE tenant_id = sqlc.arg(tenant_id) AND package_id = sqlc.arg(package_id) AND round = sqlc.arg(round)
  AND status IN ('offer_received', 'late');

-- name: ListSelectedInvitationsForTender :many
-- The selected offer of each package in its current round.
SELECT p.id AS package_id, p.name AS package_name, i.id AS invitation_id, i.vendor_id, i.offer_amount, i.offer_currency, i.selected_at
FROM package p
JOIN invitation i ON i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id)
  AND i.selected_at IS NOT NULL AND i.status <> 'withdrawn'
ORDER BY p.ordinal;

-- ---------- Securities ----------

-- name: ListSecuritiesByTender :many
SELECT id, kind, status, amount, currency, beneficiary, issuer, required_form, valid_until, required_until, due_on,
       returnable_key, document_version_id, release_due, record_version, updated_at
FROM security_record
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(kind)::security_kind IS NULL OR kind = sqlc.narg(kind)::security_kind)
  AND (sqlc.narg(status)::security_status IS NULL OR status = sqlc.narg(status)::security_status)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR id > sqlc.narg(cursor_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: GetSecurity :one
SELECT * FROM security_record WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetSecurityForUpdate :one
SELECT * FROM security_record WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: InsertSecurityRecord :one
INSERT INTO security_record (id, tenant_id, tender_id, kind, status, amount, currency, beneficiary, issuer, required_form,
                             valid_until, required_until, due_on, returnable_key, document_version_id)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), 'requested', sqlc.narg(amount), sqlc.narg(currency),
        sqlc.narg(beneficiary), sqlc.narg(issuer), sqlc.narg(required_form), NULL, sqlc.narg(required_until),
        sqlc.narg(due_on), sqlc.narg(returnable_key), NULL)
RETURNING id, status, record_version, created_at;

-- name: UpdateSecurityDetails :one
-- Descriptive fields only. The status, the validity end and the filed document move through SetSecurityStatus.
UPDATE security_record
SET amount = COALESCE(sqlc.narg(amount), amount), currency = COALESCE(sqlc.narg(currency), currency),
    beneficiary = COALESCE(sqlc.narg(beneficiary), beneficiary), issuer = COALESCE(sqlc.narg(issuer), issuer),
    required_form = COALESCE(sqlc.narg(required_form), required_form),
    required_until = COALESCE(sqlc.narg(required_until), required_until), due_on = COALESCE(sqlc.narg(due_on), due_on),
    returnable_key = COALESCE(sqlc.narg(returnable_key), returnable_key)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
  AND status NOT IN ('released', 'expired', 'cancelled')
RETURNING id, record_version;

-- name: SetSecurityStatus :one
-- The move trigger checks the legal pair. document_version_id and valid_until are replaced only when given.
UPDATE security_record
SET status = sqlc.arg(status),
    document_version_id = COALESCE(sqlc.narg(document_version_id), document_version_id),
    valid_until = COALESCE(sqlc.narg(valid_until), valid_until)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
RETURNING id, status, valid_until, record_version;

-- name: ListSecurityCoverage :many
-- Coverage of each live security: the validity end against the date it must cover. A bid bond covers the offer validity
-- end, and a post-award security its contractual period end; with no such date there is nothing to cover.
SELECT c.id, c.kind, c.status, c.valid_until, c.must_cover_until,
       (c.must_cover_until IS NULL OR c.valid_until >= c.must_cover_until) AS covers,
       (c.valid_until - current_date) AS days_remaining
FROM (
  SELECT s.id, s.kind, s.status, s.valid_until,
         CASE WHEN s.kind = 'bid_bond' THEN (t.offer_valid_until AT TIME ZONE 'UTC')::date ELSE s.required_until END::date AS must_cover_until
  FROM security_record s
  JOIN tender t ON t.tenant_id = s.tenant_id AND t.id = s.tender_id
  WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id)
    AND s.status NOT IN ('released', 'expired', 'cancelled', 'requested')
) c
ORDER BY c.kind, c.id;

-- name: RequestExtensionOnBidSecurities :many
-- An accepted validity extension: every bid bond whose validity end falls before the new offer validity end. The rows
-- are locked in id order (LLD §10.2 rule 2) and each answers the status it left, for its SecurityRecordMoved entry.
WITH due AS (
  SELECT b.id, b.status FROM security_record b
  WHERE b.tenant_id = sqlc.arg(tenant_id) AND b.tender_id = sqlc.arg(tender_id) AND b.kind = 'bid_bond'
    AND b.status IN ('received', 'submitted', 'extended') AND b.valid_until < sqlc.arg(new_valid_until)::date
  ORDER BY b.id
  FOR UPDATE
)
UPDATE security_record s SET status = 'extension_requested'
FROM due
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.id = due.id
RETURNING s.id, due.status AS from_status;

-- name: CancelRequestedSecuritiesOnClose :many
UPDATE security_record SET status = 'cancelled'
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND status = 'requested'
RETURNING id, kind;

-- name: MarkBidBondsReleaseDue :many
-- A loss, a lapse, a withdrawal or a letter of award marks the Tender's bid bonds for release.
UPDATE security_record SET release_due = true
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND kind = 'bid_bond'
  AND status NOT IN ('released', 'expired', 'cancelled') AND NOT release_due
RETURNING id;

-- name: ClaimSecurityWarnings :many
-- Deadline job (§7.6.4 step 2): the validity warnings due in the window, one row per security and offset, after the keyset.
SELECT tenant_id::uuid AS tenant_id, security_record_id::uuid AS security_id, offset_days::int AS offset_days
FROM claim_security_warnings(sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
                             sqlc.narg(after_tenant)::uuid, sqlc.narg(after_id)::uuid, sqlc.arg(batch)::int);

-- name: ClaimSecurityCoverageGaps :many
-- Deadline job (§7.6.4 step 4): the live securities that end before the date they must cover, after the keyset.
SELECT tenant_id::uuid AS tenant_id, security_record_id::uuid AS security_id
FROM claim_security_coverage_gaps(sqlc.narg(after_tenant)::uuid, sqlc.narg(after_id)::uuid, sqlc.arg(batch)::int);

-- name: ClaimSecurityExpiries :many
-- Deadline job (§7.6.4 step 6): the securities whose validity end has passed, leased to this run.
SELECT tenant_id::uuid AS tenant_id, security_record_id::uuid AS security_id
FROM claim_security_expiries(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ExpireSecurity :one
-- The expiry of one claimed security; the lease is cleared with the move. A security already moved matches nothing.
UPDATE security_record SET status = 'expired', job_lease_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND valid_until < sqlc.arg(today)::date
  AND status IN ('received', 'submitted', 'extension_requested', 'extended')
RETURNING id;

-- ---------- Pricing hand-off ----------

-- name: ListPricingHandoffs :many
SELECT *
FROM pricing_handoff
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(cursor_sent_at)::timestamptz IS NULL OR (sent_at, id) < (sqlc.narg(cursor_sent_at)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY sent_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: GetPricingHandoff :one
SELECT * FROM pricing_handoff WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetPricingHandoffForUpdate :one
SELECT * FROM pricing_handoff WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: GetLatestPricingHandoff :one
SELECT * FROM pricing_handoff
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
ORDER BY sent_at DESC, id DESC
LIMIT 1;

-- name: GetLatestReturnedPricingHandoff :one
-- The cost build-up a price decision rests on: the live hand-off, when it has returned (§7.4.2 step 15).
SELECT * FROM pricing_handoff
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND returned_at IS NOT NULL
ORDER BY sent_at DESC, id DESC
LIMIT 1;

-- name: ListSelectedVendorPrices :many
-- The selected offer of each Package of the current round, at the moment of the call (§7.6.7 step 5).
SELECT p.id AS package_id, i.offer_amount, i.offer_currency
FROM package p
JOIN invitation i ON i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id) AND i.selected_at IS NOT NULL AND i.status <> 'withdrawn'
ORDER BY p.id;

-- name: GetDeliverableNativeFile :one
SELECT native_file FROM deliverable
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id);

-- name: GetCurrentRoundPriceDecision :one
-- The latest sealed price decision of the Tender's current offer round: 1 plus the sealed revised-offer decisions with
-- outcome make (§7.6.8 step 6).
SELECT d.id, d.sealed_at
FROM decision_record d
WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.kind = 'price' AND d.state = 'sealed'
  AND d.offer_round = 1 + (
    SELECT count(*)::int FROM decision_record r
    WHERE r.tenant_id = d.tenant_id AND r.tender_id = d.tender_id AND r.kind = 'revised_offer' AND r.outcome = 'make' AND r.state = 'sealed')
ORDER BY d.sealed_at DESC, d.id DESC
LIMIT 1;

-- name: InsertPricingHandoff :one
INSERT INTO pricing_handoff (id, tenant_id, tender_id, sent_at, sent_by_subject_id, kti_version_id, vendor_prices, bundle_object_key, bundle_hash,
                             bundle_size_bytes, bundle_version_ids)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(sent_at), sqlc.arg(sent_by_subject_id),
        sqlc.arg(kti_version_id), sqlc.arg(vendor_prices)::jsonb, sqlc.arg(bundle_object_key), sqlc.arg(bundle_hash),
        sqlc.arg(bundle_size_bytes), sqlc.arg(bundle_version_ids)::text[]::uuid[])
RETURNING id, record_version, created_at;

-- name: ReturnPricingHandoff :one
-- The result columns are written once. A returned hand-off matches no row.
UPDATE pricing_handoff
SET returned_at = sqlc.arg(returned_at), priced_deliverable_id = sqlc.arg(priced_deliverable_id),
    direct_cost = sqlc.arg(direct_cost), indirect_cost = sqlc.arg(indirect_cost), risk_cost = sqlc.arg(risk_cost),
    currency = sqlc.arg(currency)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND returned_at IS NULL AND record_version = sqlc.arg(record_version)
RETURNING id, record_version;

-- name: ListPricingStaleness :many
-- Packages whose selected offer differs from the price the latest hand-off recorded, or whose recorded price has no selection.
-- No row comes back when the Tender has no hand-off.
WITH h AS (
  SELECT ph.id, ph.vendor_prices FROM pricing_handoff ph
  WHERE ph.tenant_id = sqlc.arg(tenant_id) AND ph.tender_id = sqlc.arg(tender_id)
  ORDER BY ph.sent_at DESC, ph.id DESC LIMIT 1
),
sent AS (
  SELECT (e ->> 'package_id')::uuid AS package_id, (e ->> 'amount')::numeric AS amount, (e ->> 'currency')::text AS currency
  FROM h, jsonb_array_elements(h.vendor_prices) AS x(e)
),
sel AS (
  SELECT p.id AS package_id, i.offer_amount, i.offer_currency, i.selected_at
  FROM package p
  JOIN invitation i ON i.tenant_id = p.tenant_id AND i.package_id = p.id AND i.round = p.round
  WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id) AND i.selected_at IS NOT NULL AND i.status <> 'withdrawn'
)
SELECT COALESCE(sent.package_id, sel.package_id) AS package_id, sent.amount AS price_sent, sent.currency AS currency_sent,
       sel.offer_amount AS price_selected, sel.offer_currency AS currency_selected, sel.selected_at
FROM sent FULL OUTER JOIN sel ON sel.package_id = sent.package_id
WHERE EXISTS (SELECT 1 FROM h)
  AND (sent.amount IS DISTINCT FROM sel.offer_amount OR sent.currency IS DISTINCT FROM sel.offer_currency)
ORDER BY COALESCE(sent.package_id, sel.package_id);

-- name: GetLatestPriceChangeAt :one
-- The latest time a selected price changed on the Tender: a selection, or the withdrawal of a selected invitation.
-- A Tender with no selection has no row.
SELECT GREATEST(i.selected_at, CASE WHEN i.status = 'withdrawn' THEN i.updated_at END)::timestamptz AS changed_at
FROM invitation i
JOIN package p ON p.tenant_id = i.tenant_id AND p.id = i.package_id
WHERE i.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id) AND i.selected_at IS NOT NULL
ORDER BY 1 DESC
LIMIT 1;

-- ---------- Company record copies ----------

-- name: GetLibraryItemVersion :one
SELECT * FROM library_item_copy WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ListLibraryVersionStatus :many
-- Status of cited library item versions: expired against the date given, withdrawn when a resynchronisation no longer
-- returned the version, and retired when the item's highest version that is not withdrawn is retired.
SELECT l.id, l.item_id, l.version_no, l.kind, COALESCE(l.valid_until, l.review_by) AS expires_on,
       (COALESCE(l.valid_until, l.review_by) < sqlc.arg(as_of)::date) AS expired,
       (l.withdrawn_at IS NOT NULL) AS withdrawn,
       COALESCE((SELECT h.retired FROM library_item_copy h
                 WHERE h.tenant_id = l.tenant_id AND h.item_id = l.item_id AND h.withdrawn_at IS NULL
                 ORDER BY h.version_no DESC LIMIT 1), true) AS item_retired
FROM library_item_copy l
WHERE l.tenant_id = sqlc.arg(tenant_id) AND l.id = ANY(sqlc.arg(version_ids)::text[]::uuid[]);

-- name: EnsureCompanyCopyState :exec
-- The tenant's copy state row, created at the first Company Records event.
INSERT INTO company_copy_state (tenant_id) VALUES (sqlc.arg(tenant_id)) ON CONFLICT (tenant_id) DO NOTHING;

-- name: LockCompanyCopyState :one
-- Taken first in every consumer and resynchronisation transaction, so one tenant's copy changes one transaction at a time.
SELECT restore_epoch, wanted_epoch, resync_requested_at FROM company_copy_state
WHERE tenant_id = sqlc.arg(tenant_id) FOR UPDATE;

-- name: RequestCompanyCopyResync :exec
-- An event of a higher epoch than any seen asks for a resynchronisation at that epoch.
UPDATE company_copy_state
SET wanted_epoch = sqlc.arg(wanted_epoch), resync_attempts = 0, resync_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND wanted_epoch < sqlc.arg(wanted_epoch);

-- name: SetCompanyCopyFirstEpoch :exec
-- The first event of an empty copy sets the epoch without a resynchronisation.
UPDATE company_copy_state SET restore_epoch = sqlc.arg(epoch), wanted_epoch = sqlc.arg(epoch)
WHERE tenant_id = sqlc.arg(tenant_id) AND restore_epoch = 0 AND wanted_epoch = 0;

-- name: RequestCompanyCopyResyncAfterRestore :exec
-- Restore reconciliation: the tenant's copy is read again at its current epoch.
UPDATE company_copy_state
SET resync_requested_at = now(), resync_attempts = 0, resync_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: ClaimCompanyCopyResyncs :many
-- Resynchronisation job: leases the tenants whose copy waits for a records read (4.6, claim_company_copy_resyncs).
SELECT tenant_id::uuid AS tenant_id, target_epoch::int AS target_epoch, claimed_at::timestamptz AS claimed_at
FROM claim_company_copy_resyncs(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: ExtendCompanyCopyResyncLease :exec
-- Extends a claimed tenant's lease after each page of the records read.
UPDATE company_copy_state SET job_lease_until = now() + make_interval(secs => sqlc.arg(lease_seconds)::int)
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: CompleteCompanyCopyResync :exec
-- The resynchronisation committed at epoch target_epoch. A request made after the claim stays due.
UPDATE company_copy_state
SET restore_epoch = sqlc.arg(target_epoch),
    resync_requested_at = CASE WHEN resync_requested_at <= sqlc.arg(claimed_at)::timestamptz THEN NULL ELSE resync_requested_at END,
    resync_attempts = 0,
    resync_next_attempt_at = CASE WHEN wanted_epoch > sqlc.arg(target_epoch)
                                    OR resync_requested_at > sqlc.arg(claimed_at)::timestamptz THEN now() END,
    job_lease_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: DeferCompanyCopyResync :one
-- A failed records read waits 15 seconds times two to the power of the attempts made, capped at 15 minutes (§15.1 rule 9).
UPDATE company_copy_state
SET resync_attempts = resync_attempts + 1,
    resync_next_attempt_at = now() + least(interval '15 seconds' * power(2, resync_attempts), interval '15 minutes')
                                   * (0.8 + random() * 0.4),
    job_lease_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id)
RETURNING resync_attempts;

-- name: UpsertClientCopy :one
-- Applies a client change. A row of a lower epoch, or of the same epoch and a lower source version, is replaced. A stale
-- change returns no row.
INSERT INTO client_copy (id, tenant_id, name, kind, sector, region, packaging_rules, archived_at, source_version, restore_epoch)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(name), sqlc.arg(kind), sqlc.narg(sector), sqlc.narg(region),
        sqlc.narg(packaging_rules)::jsonb, sqlc.narg(archived_at), sqlc.arg(source_version), sqlc.arg(restore_epoch))
ON CONFLICT (id) DO UPDATE
SET name = EXCLUDED.name, kind = EXCLUDED.kind, sector = EXCLUDED.sector, region = EXCLUDED.region,
    packaging_rules = EXCLUDED.packaging_rules, archived_at = EXCLUDED.archived_at, source_version = EXCLUDED.source_version, restore_epoch = EXCLUDED.restore_epoch
WHERE client_copy.tenant_id = EXCLUDED.tenant_id
  AND (client_copy.restore_epoch < EXCLUDED.restore_epoch
       OR (client_copy.restore_epoch = EXCLUDED.restore_epoch AND client_copy.source_version < EXCLUDED.source_version))
RETURNING id;

-- name: UpsertVendorCopy :one
-- Applies a vendor change, under the rule of UpsertClientCopy.
INSERT INTO vendor_copy (id, tenant_id, name, client_approvals, prequalified_until, prequalification_document_ids,
                         archived_at, source_version, restore_epoch)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(name), sqlc.arg(client_approvals)::jsonb, sqlc.narg(prequalified_until),
        sqlc.arg(prequalification_document_ids)::text[]::uuid[], sqlc.narg(archived_at), sqlc.arg(source_version), sqlc.arg(restore_epoch))
ON CONFLICT (id) DO UPDATE
SET name = EXCLUDED.name, client_approvals = EXCLUDED.client_approvals, prequalified_until = EXCLUDED.prequalified_until,
    prequalification_document_ids = EXCLUDED.prequalification_document_ids, archived_at = EXCLUDED.archived_at,
    source_version = EXCLUDED.source_version, restore_epoch = EXCLUDED.restore_epoch
WHERE vendor_copy.tenant_id = EXCLUDED.tenant_id
  AND (vendor_copy.restore_epoch < EXCLUDED.restore_epoch
       OR (vendor_copy.restore_epoch = EXCLUDED.restore_epoch AND vendor_copy.source_version < EXCLUDED.source_version))
RETURNING id;

-- name: UpsertLibraryItemCopy :one
-- Applies a library item version. A version is immutable in the Company Records Service, so a repeat of the same epoch
-- changes nothing, and a higher epoch rewrites the row and clears its withdrawal.
INSERT INTO library_item_copy (id, tenant_id, item_id, version_no, kind, client_id, valid_until, review_by,
                               document_version_ids, retired, restore_epoch)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(item_id), sqlc.arg(version_no), sqlc.arg(kind), sqlc.narg(client_id),
        sqlc.narg(valid_until), sqlc.narg(review_by), sqlc.arg(document_version_ids)::text[]::uuid[], sqlc.arg(retired),
        sqlc.arg(restore_epoch))
ON CONFLICT (id) DO UPDATE
SET item_id = EXCLUDED.item_id, version_no = EXCLUDED.version_no, kind = EXCLUDED.kind, client_id = EXCLUDED.client_id,
    valid_until = EXCLUDED.valid_until, review_by = EXCLUDED.review_by, document_version_ids = EXCLUDED.document_version_ids,
    retired = EXCLUDED.retired, restore_epoch = EXCLUDED.restore_epoch, withdrawn_at = NULL
WHERE library_item_copy.tenant_id = EXCLUDED.tenant_id AND library_item_copy.restore_epoch < EXCLUDED.restore_epoch
RETURNING id;

-- name: ArchiveClientCopiesBeforeEpoch :exec
-- After a resynchronisation of the given epoch, a client the read did not return is archived. The row stays, because
-- Tenders and outcome records name it.
UPDATE client_copy SET archived_at = COALESCE(archived_at, now()), restore_epoch = sqlc.arg(restore_epoch)
WHERE tenant_id = sqlc.arg(tenant_id) AND restore_epoch < sqlc.arg(restore_epoch);

-- name: ArchiveVendorCopiesBeforeEpoch :exec
-- After a resynchronisation, a vendor the read did not return is archived. The row stays, because invitations name it.
UPDATE vendor_copy SET archived_at = COALESCE(archived_at, now()), restore_epoch = sqlc.arg(restore_epoch)
WHERE tenant_id = sqlc.arg(tenant_id) AND restore_epoch < sqlc.arg(restore_epoch);

-- name: WithdrawLibraryCopiesBeforeEpoch :exec
-- After a resynchronisation, a library item version the read did not return is withdrawn. The row stays, because
-- citations name it.
UPDATE library_item_copy SET withdrawn_at = COALESCE(withdrawn_at, now()), restore_epoch = sqlc.arg(restore_epoch)
WHERE tenant_id = sqlc.arg(tenant_id) AND restore_epoch < sqlc.arg(restore_epoch);

-- name: ExportTenderRecords :many
-- Reporting export, records of their own: Submission records, counterparty responses, decisions and sealed
-- Deliverable approvals, each with the last sequence of the Tender's chain. An approval has no kind and answers an
-- empty one, because the first branch of the union fixes the column as not null.
WITH r AS (
  SELECT 'submission'::text AS record_type, sr.id, sr.tenant_id, sr.tender_id, NULL::uuid AS deliverable_id,
         sr.kind::text AS kind, NULL::text AS state, sr.sent_at AS occurred_at
  FROM submission_record sr WHERE sr.tenant_id = sqlc.arg(tenant_id)
  UNION ALL
  SELECT 'response', cr.id, cr.tenant_id, cr.tender_id, NULL::uuid, cr.kind::text, NULL::text, cr.received_at
  FROM counterparty_response cr WHERE cr.tenant_id = sqlc.arg(tenant_id)
  UNION ALL
  SELECT 'decision', dr.id, dr.tenant_id, dr.tender_id, dr.deliverable_id, dr.kind::text, dr.state::text,
         dr.updated_at
  FROM decision_record dr WHERE dr.tenant_id = sqlc.arg(tenant_id)
  UNION ALL
  SELECT 'approval', a.id, a.tenant_id, d.tender_id, a.deliverable_id, ''::text, a.state::text, a.sealed_at
  FROM artifact a
  JOIN deliverable d ON d.tenant_id = a.tenant_id AND d.id = a.deliverable_id
  WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.state = 'sealed'
)
SELECT r.record_type, r.id, r.tender_id, r.deliverable_id, r.kind, r.state, r.occurred_at, h.last_seq AS chain_seq
FROM r
JOIN chain_head h ON h.tenant_id = r.tenant_id AND h.chain_key = r.tender_id
WHERE (sqlc.narg(cursor_id)::uuid IS NULL OR r.id > sqlc.narg(cursor_id)::uuid)
ORDER BY r.id
LIMIT sqlc.arg(page_size);

-- name: ExportExchangeRates :one
-- Reporting export, the tenant's base currency and rates; a tenant with no settings row answers no base currency, no
-- rates, version 0 and no change time (LLD §7.6.13 item 2).
SELECT ts.base_currency, COALESCE(ts.exchange_rates, '[]')::jsonb AS exchange_rates,
  COALESCE(ts.record_version, 0)::bigint AS settings_version, ts.updated_at AS changed_at
FROM (SELECT sqlc.arg(tenant_id)::uuid AS tenant_id) t LEFT JOIN tenant_settings ts ON ts.tenant_id = t.tenant_id;

-- name: ExportTenderOutcomes :many
-- Reporting export, outcome records, each with the chain_seq stored when it was last written.
SELECT o.*
FROM tender_outcome o
WHERE o.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR o.id > sqlc.narg(cursor_id)::uuid)
ORDER BY o.id
LIMIT sqlc.arg(page_size);

-- ---------- Compliance items ----------

-- name: ListComplianceItems :many
-- The compliance matrix and the contract-review deviations. Withdrawn items are hidden unless include_withdrawn is true.
SELECT * FROM compliance_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.arg(include_withdrawn)::boolean OR withdrawn_at IS NULL)
  AND (sqlc.narg(statement)::compliance_statement IS NULL OR statement = sqlc.narg(statement)::compliance_statement)
  AND (sqlc.narg(from_contract_review)::boolean IS NULL OR from_contract_review = sqlc.narg(from_contract_review)::boolean)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR id > sqlc.narg(cursor_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_size);

-- name: InsertComplianceItem :one
INSERT INTO compliance_item (id, tenant_id, tender_id, from_contract_review, field_key, package_id, statement, position_result,
                             handling, section_id, clarification_item_id, recorded_by_subject_id, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(from_contract_review), sqlc.narg(field_key),
        sqlc.narg(package_id), sqlc.arg(statement), sqlc.narg(position_result), sqlc.narg(handling), sqlc.narg(section_id),
        sqlc.narg(clarification_item_id), sqlc.arg(recorded_by_subject_id), sqlc.arg(protected))
RETURNING id, record_version, created_at;

-- name: UpdateComplianceItem :one
-- A set flag writes its field, so an explicit null clears it. A statement is never null and protected stays when not sent.
UPDATE compliance_item
SET field_key = CASE WHEN sqlc.arg(set_field_key)::boolean THEN sqlc.narg(field_key)::text ELSE field_key END,
    package_id = CASE WHEN sqlc.arg(set_package_id)::boolean THEN sqlc.narg(package_id)::uuid ELSE package_id END,
    statement = COALESCE(sqlc.narg(statement)::compliance_statement, statement),
    position_result = CASE WHEN sqlc.arg(set_position_result)::boolean THEN sqlc.narg(position_result)::text ELSE position_result END,
    handling = CASE WHEN sqlc.arg(set_handling)::boolean THEN sqlc.narg(handling)::text ELSE handling END,
    section_id = CASE WHEN sqlc.arg(set_section_id)::boolean THEN sqlc.narg(section_id)::uuid ELSE section_id END,
    clarification_item_id = CASE WHEN sqlc.arg(set_clarification_item_id)::boolean THEN sqlc.narg(clarification_item_id)::uuid
                                 ELSE clarification_item_id END,
    protected = COALESCE(sqlc.narg(protected)::text, protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
  AND withdrawn_at IS NULL
RETURNING id, record_version;

-- name: WithdrawComplianceItem :one
UPDATE compliance_item SET withdrawn_at = sqlc.arg(withdrawn_at), withdrawn_by_subject_id = sqlc.arg(withdrawn_by_subject_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
  AND withdrawn_at IS NULL
RETURNING id, record_version;

-- name: RestoreComplianceItem :one
UPDATE compliance_item SET withdrawn_at = NULL, withdrawn_by_subject_id = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
  AND withdrawn_at IS NOT NULL
RETURNING id, record_version;

-- ---------- Tender outcome ----------

-- name: GetTenderOutcome :one
SELECT * FROM tender_outcome WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id);

-- name: InsertTenderOutcome :one
-- The cost by category is read from the rows the amount is the sum of (§7.6.12 rule 8).
INSERT INTO tender_outcome (id, tenant_id, tender_id, client_id, sector, region, final_state, submitted_at, closed_on, reason_category,
                            estimated_value, awarded_value, currency, bid_cost_hours, bid_cost_amount, bid_cost_currency, competitors, restricted, chain_seq,
                            withdrawn_by, bid_cost_by_category)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.narg(client_id), sqlc.narg(sector), sqlc.narg(region),
        sqlc.arg(final_state), sqlc.narg(submitted_at), sqlc.arg(closed_on), sqlc.narg(reason_category), sqlc.narg(estimated_value),
        sqlc.narg(awarded_value), sqlc.narg(currency), sqlc.narg(bid_cost_hours), sqlc.narg(bid_cost_amount), sqlc.narg(bid_cost_currency), sqlc.arg(competitors)::jsonb,
        sqlc.arg(restricted), sqlc.arg(chain_seq), sqlc.narg(withdrawn_by),
        (SELECT COALESCE(jsonb_object_agg(i.category, i.amount::text), '{}') FROM bid_cost_item i
         WHERE i.tenant_id = sqlc.arg(tenant_id) AND i.tender_id = sqlc.arg(tender_id)))
RETURNING id, record_version, created_at;

-- name: UpdateTenderOutcomeState :one
-- Won to contracted, or Won to withdrawn with the date and the party of the withdrawal. The move trigger checks the pair.
UPDATE tender_outcome
SET final_state = sqlc.arg(final_state), closed_on = COALESCE(sqlc.narg(closed_on), closed_on), withdrawn_by = sqlc.narg(withdrawn_by),
    chain_seq = sqlc.arg(chain_seq)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
RETURNING id, record_version;

-- name: UpdateTenderOutcomeAward :one
-- A superseding award response updates the awarded value, its currency, the reason category, the competitors and the
-- close date. The estimated value and the currency follow the one-currency rule of §7.6.12 rule 7.
UPDATE tender_outcome
SET awarded_value = sqlc.narg(awarded_value), estimated_value = sqlc.narg(estimated_value), currency = sqlc.narg(currency),
    reason_category = sqlc.narg(reason_category), competitors = sqlc.arg(competitors)::jsonb,
    closed_on = COALESCE(sqlc.narg(closed_on), closed_on), chain_seq = sqlc.arg(chain_seq)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
RETURNING id, record_version;

-- name: FirstMainOfferSentAt :one
-- The earliest sent time among the Tender's current main_offer records (§7.6.12 rule 3); no row when none.
SELECT s.sent_at FROM submission_record s
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.tender_id = sqlc.arg(tender_id) AND s.kind = 'main_offer'
  AND NOT EXISTS (SELECT 1 FROM submission_record c WHERE c.tenant_id = s.tenant_id AND c.corrects_submission_id = s.id)
ORDER BY s.sent_at, s.id
LIMIT 1;

-- name: GetTenderEstimate :one
SELECT estimated_value, estimated_value_currency FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(tender_id);

-- name: SetTenderOutcomeRestricted :one
-- The restriction of a Tender that has an outcome record, through the commercial module's port.
UPDATE tender_outcome SET restricted = true, chain_seq = sqlc.arg(chain_seq)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
RETURNING id, record_version;

-- ---------- Tenant settings ----------

-- GetTenantSettings is defined once, in the lifecycle module file.

-- name: EnsureTenantSettings :exec
-- The row is created with the defaults at the first read or write of a tenant.
INSERT INTO tenant_settings (tenant_id) VALUES (sqlc.arg(tenant_id)) ON CONFLICT (tenant_id) DO NOTHING;

-- name: UpdateTenantScalarSettings :one
-- Another base currency empties the exchange rates, which convert into the old one (§2.18.9).
UPDATE tenant_settings
SET two_person_rule = COALESCE(sqlc.narg(two_person_rule), two_person_rule),
    two_person_rule_waiver_id = CASE WHEN sqlc.arg(clear_waiver)::boolean THEN NULL
                                     ELSE COALESCE(sqlc.narg(waiver_id)::uuid, two_person_rule_waiver_id) END,
    handover_hold_days = COALESCE(sqlc.narg(handover_hold_days), handover_hold_days),
    deleted_document_retention_days = COALESCE(sqlc.narg(deleted_document_retention_days), deleted_document_retention_days),
    record_retention_years = COALESCE(sqlc.narg(record_retention_years), record_retention_years),
    won_review_days = COALESCE(sqlc.narg(won_review_days), won_review_days),
    deadline_warning_days = COALESCE(sqlc.narg(deadline_warning_days)::text[]::int[], deadline_warning_days),
    base_currency = COALESCE(sqlc.narg(base_currency)::text, base_currency),
    exchange_rates = CASE WHEN COALESCE(sqlc.narg(base_currency)::text, base_currency) IS DISTINCT FROM base_currency THEN '[]'::jsonb
                          ELSE exchange_rates END,
    single_senior_approver = COALESCE(sqlc.narg(single_senior_approver), single_senior_approver),
    returnables_hard_stop = COALESCE(sqlc.narg(returnables_hard_stop), returnables_hard_stop),
    bid_cost_categories = COALESCE(sqlc.narg(bid_cost_categories)::jsonb, bid_cost_categories)
WHERE tenant_id = sqlc.arg(tenant_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: ReplaceApprovalLimits :one
UPDATE tenant_settings SET approval_limits = sqlc.arg(approval_limits)::jsonb
WHERE tenant_id = sqlc.arg(tenant_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: ReplaceExchangeRates :one
UPDATE tenant_settings SET exchange_rates = sqlc.arg(exchange_rates)::jsonb
WHERE tenant_id = sqlc.arg(tenant_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: ReplaceContractPositions :one
UPDATE tenant_settings SET contract_positions = sqlc.arg(contract_positions)::jsonb
WHERE tenant_id = sqlc.arg(tenant_id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- ---------- Client Packaging ----------

-- name: SetTenderPackagingRules :one
UPDATE tender SET packaging_rules = sqlc.narg(packaging_rules)::jsonb
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
RETURNING id, record_version;

-- name: GetPackagingRulesInForce :one
-- The Tender's rule set, else its client's, else none.
SELECT t.packaging_rules AS tender_rules, c.packaging_rules AS client_rules
FROM tender t LEFT JOIN client_copy c ON c.tenant_id = t.tenant_id AND c.id = t.client_id
WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.id = sqlc.arg(tender_id);

-- name: SupersedeLivePackage :exec
-- The package request. Leaves a package that a Submission record names.
UPDATE submission_package p SET state = 'superseded'
WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.tender_id = sqlc.arg(tender_id) AND p.kind = sqlc.arg(kind)
  AND p.envelope IS NOT DISTINCT FROM sqlc.narg(envelope) AND p.state IN ('assembling', 'assembled', 'failed')
  AND NOT EXISTS (SELECT 1 FROM submission_record r WHERE r.tenant_id = p.tenant_id AND r.submission_package_id = p.id);

-- name: InsertSubmissionPackage :one
INSERT INTO submission_package (id, tenant_id, tender_id, kind, envelope, requested_by_subject_id, artifact_ids,
                                native_file_version_ids, rules, rules_source, rules_hash)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(kind), sqlc.narg(envelope),
        sqlc.arg(requested_by_subject_id), sqlc.arg(artifact_ids)::text[]::uuid[], sqlc.arg(native_file_version_ids)::text[]::uuid[],
        sqlc.arg(rules)::jsonb, sqlc.arg(rules_source), sqlc.arg(rules_hash))
RETURNING *;

-- name: ListSubmissionPackages :many
SELECT id, tender_id, kind, envelope, state, rules_source, rules_hash, artifact_ids, native_file_version_ids, failed_check_count,
       package_hash, size_bytes, assembled_at, failure_reason, created_at, record_version
FROM submission_package
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (created_at, id) < (sqlc.arg(before_created_at)::timestamptz, sqlc.arg(before_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: GetSubmissionPackage :one
SELECT * FROM submission_package
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id);

-- name: ClaimPackageForAssembly :one
-- Packaging job. The claim across tenants, run inside the job claim function.
SELECT * FROM submission_package
WHERE state = 'assembling' AND next_attempt_at <= now()
ORDER BY next_attempt_at
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- name: RecordPackageAssembled :one
UPDATE submission_package
SET state = 'assembled', manifest = sqlc.arg(manifest)::jsonb, checks = sqlc.arg(checks)::jsonb,
    failed_check_count = sqlc.arg(failed_check_count), object_key = sqlc.arg(object_key),
    package_hash = sqlc.arg(package_hash), size_bytes = sqlc.arg(size_bytes), assembled_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'assembling'
RETURNING id, record_version;

-- name: RecordPackageAttemptFailed :one
UPDATE submission_package
SET attempts = attempts + 1, next_attempt_at = sqlc.arg(next_attempt_at),
    state = CASE WHEN sqlc.arg(give_up)::boolean THEN 'failed'::submission_package_state ELSE state END,
    failure_reason = CASE WHEN sqlc.arg(give_up)::boolean THEN sqlc.arg(failure_reason) ELSE failure_reason END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'assembling'
RETURNING attempts, state;
