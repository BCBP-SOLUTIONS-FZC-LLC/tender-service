-- name: ClaimDateWarnings :many
-- Deadline job (§7.1.33): the due date warnings of at most batch Tenders after the keyset, every warning of a Tender on one page.
SELECT tenant_id::uuid AS tenant_id, tender_id::uuid AS tender_id, deadline_kind::text AS deadline_kind,
       due_at::timestamptz AS due_at, warn_days::int AS warn_days
FROM claim_date_warnings(sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
                         sqlc.narg(after_tenant)::uuid, sqlc.narg(after_id)::uuid, sqlc.arg(batch)::int);

-- name: ClaimLapseCandidates :many
-- Daily deadline job (§7.1.32 rule 2): the lapse proposal candidates after the keyset.
SELECT tenant_id::uuid AS tenant_id, tender_id::uuid AS tender_id
FROM claim_lapse_candidates(sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
                            make_interval(secs => sqlc.arg(period_seconds)::float8),
                            sqlc.narg(after_tenant)::uuid, sqlc.narg(after_id)::uuid, sqlc.arg(batch)::int);

-- name: ClaimWonReviewCandidates :many
-- Daily deadline job (§7.1.32 rule 4): the Won review candidates after the keyset.
SELECT tenant_id::uuid AS tenant_id, tender_id::uuid AS tender_id, won_since::timestamptz AS won_since,
       won_review_days::int AS won_review_days
FROM claim_won_review_candidates(sqlc.arg(since)::timestamptz, sqlc.arg(until)::timestamptz,
                                 sqlc.narg(after_tenant)::uuid, sqlc.narg(after_id)::uuid, sqlc.arg(batch)::int);
