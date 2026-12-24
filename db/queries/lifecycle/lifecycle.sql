-- Queries of the lifecycle module (LLD section 4). 76 queries.
-- Row-level security supplies the tenant; every tenant-scoped query still filters by tenant_id.

-- name: GetTender :one
SELECT * FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetTenderForUpdate :one
-- Every transaction that moves a Tender or enqueues an ordered event locks the Tender row first.
SELECT * FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: GetTendersForUpdateOrdered :many
-- Move of a document version between two Tenders: both rows are locked in id order.
SELECT * FROM tender
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[])
ORDER BY id
FOR UPDATE;

-- name: ListTenders :many
-- Tender list. Newest received first. The caller's standing is applied here for ordinary Tenders.
-- Restricted Tenders come back flagged and the service removes the ones without a grant (batch grant check).
SELECT t.id, t.state, t.held_from_state, t.title, t.client_id, c.name AS client_name, t.client_reference,
       t.restricted, t.submission_deadline, t.offer_valid_until, t.estimated_value,
       t.estimated_value_currency, t.bd_owner_user_id, t.win_probability_pct, t.received_at,
       t.state_changed_at, t.record_version, t.updated_at
FROM tender t
LEFT JOIN client_copy c ON c.tenant_id = t.tenant_id AND c.id = t.client_id
WHERE t.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(states)::text[]::tender_state[] IS NULL OR t.state = ANY(sqlc.narg(states)::text[]::tender_state[]))
  AND (sqlc.narg(client_id)::uuid IS NULL OR t.client_id = sqlc.narg(client_id))
  AND (sqlc.narg(bd_owner_user_id)::uuid IS NULL OR t.bd_owner_user_id = sqlc.narg(bd_owner_user_id))
  AND (sqlc.narg(title_contains)::text IS NULL OR t.title ILIKE '%' || sqlc.narg(title_contains)::text || '%' ESCAPE '\')
  AND (
        t.restricted
        OR sqlc.arg(has_broad_standing)::boolean
        OR t.shared_department_ids && sqlc.arg(caller_department_ids)::text[]::uuid[]
        OR EXISTS (SELECT 1 FROM deliverable d
                   WHERE d.tenant_id = t.tenant_id AND d.tender_id = t.id AND d.state <> 'abandoned'
                     AND (d.owning_department_id = ANY(sqlc.arg(caller_department_ids)::text[]::uuid[])
                          OR d.contributing_department_ids && sqlc.arg(caller_department_ids)::text[]::uuid[]))
      )
  AND (sqlc.narg(after_received_at)::timestamptz IS NULL
       OR (t.received_at, t.id) < (sqlc.narg(after_received_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY t.received_at DESC, t.id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListTendersByIds :many
-- Dashboard batch read and the notification context. At most 50 ids.
SELECT t.id, t.state, t.held_from_state, t.title, t.client_id, c.name AS client_name, t.restricted,
       t.shared_department_ids, t.submission_deadline, t.offer_valid_until, t.record_version, t.updated_at
FROM tender t
LEFT JOIN client_copy c ON c.tenant_id = t.tenant_id AND c.id = t.client_id
WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.id = ANY(sqlc.arg(ids)::text[]::uuid[]);

-- name: ListTenderIdsWithDepartmentStanding :many
-- Of the given Tenders, the ones where the caller's departments work on the Tender or hold a share.
SELECT t.id
FROM tender t
WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.id = ANY(sqlc.arg(ids)::text[]::uuid[])
  AND (t.shared_department_ids && sqlc.arg(caller_department_ids)::text[]::uuid[]
       OR EXISTS (SELECT 1 FROM deliverable d
                  WHERE d.tenant_id = t.tenant_id AND d.tender_id = t.id AND d.state <> 'abandoned'
                    AND (d.owning_department_id = ANY(sqlc.arg(caller_department_ids)::text[]::uuid[])
                         OR d.contributing_department_ids && sqlc.arg(caller_department_ids)::text[]::uuid[])));

-- name: InsertTender :one
INSERT INTO tender (id, tenant_id, state, title, client_id, client_reference, reissues_tender_id,
                    expected_issue_date, estimated_value, estimated_value_currency, bd_owner_user_id,
                    win_probability_pct, sector, region, received_at)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), 'received', sqlc.arg(title), sqlc.narg(client_id), sqlc.narg(client_reference),
        sqlc.narg(reissues_tender_id), sqlc.narg(expected_issue_date), sqlc.narg(estimated_value),
        sqlc.narg(estimated_value_currency), sqlc.narg(bd_owner_user_id), sqlc.narg(win_probability_pct),
        sqlc.narg(sector), sqlc.narg(region), sqlc.arg(received_at))
RETURNING *;

-- name: UpdateTenderMetadata :one
-- Each nullable field has a set flag so that a request can clear it. A write that matches no row is a version conflict.
UPDATE tender SET
  title = COALESCE(sqlc.narg(title)::text, title),
  client_id = CASE WHEN sqlc.arg(set_client_id)::boolean THEN sqlc.narg(client_id)::uuid ELSE client_id END,
  client_reference = CASE WHEN sqlc.arg(set_client_reference)::boolean THEN sqlc.narg(client_reference)::text ELSE client_reference END,
  sector = CASE WHEN sqlc.arg(set_sector)::boolean THEN sqlc.narg(sector)::text ELSE sector END,
  region = CASE WHEN sqlc.arg(set_region)::boolean THEN sqlc.narg(region)::text ELSE region END,
  expected_issue_date = CASE WHEN sqlc.arg(set_expected_issue_date)::boolean THEN sqlc.narg(expected_issue_date)::date ELSE expected_issue_date END,
  estimated_value = CASE WHEN sqlc.arg(set_estimated_value)::boolean THEN sqlc.narg(estimated_value)::numeric ELSE estimated_value END,
  estimated_value_currency = CASE WHEN sqlc.arg(set_estimated_value)::boolean THEN sqlc.narg(estimated_value_currency)::char(3) ELSE estimated_value_currency END,
  bd_owner_user_id = CASE WHEN sqlc.arg(set_bd_owner_user_id)::boolean THEN sqlc.narg(bd_owner_user_id)::uuid ELSE bd_owner_user_id END,
  win_probability_pct = CASE WHEN sqlc.arg(set_win_probability_pct)::boolean THEN sqlc.narg(win_probability_pct)::smallint ELSE win_probability_pct END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND record_version = sqlc.arg(record_version)
RETURNING *;

-- name: UpdateTenderBidCost :one
-- The amount is the sum of the category rows, which the caller has already written in the same transaction (LLD §7.6.12 rule 8).
UPDATE tender SET bid_cost_hours = sqlc.narg(bid_cost_hours), bid_cost_currency = sqlc.narg(bid_cost_currency),
                  bid_cost_amount = (SELECT sum(i.amount) FROM bid_cost_item i WHERE i.tenant_id = sqlc.arg(tenant_id) AND i.tender_id = sqlc.arg(id))
WHERE tender.tenant_id = sqlc.arg(tenant_id) AND tender.id = sqlc.arg(id) AND tender.record_version = sqlc.arg(record_version)
RETURNING *;

-- name: ListBidCostItems :many
SELECT category, amount FROM bid_cost_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
ORDER BY category;

-- name: UpsertBidCostItem :exec
INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount)
VALUES (sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.arg(category), sqlc.arg(amount))
ON CONFLICT (tenant_id, tender_id, category) DO UPDATE SET amount = EXCLUDED.amount;

-- name: DeleteBidCostItem :exec
DELETE FROM bid_cost_item
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND category = sqlc.arg(category);

-- name: GetTenantBidCostCategories :one
-- The tenant's own bid cost categories for the Tender detail (LLD §5.2.1.1.3). A tenant with no settings row has none.
SELECT bid_cost_categories FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: ShareTenantBidCostCategories :one
-- The same list for the bid cost route, read under a share lock on the settings row so that a settings write that
-- retires a category waits for the Tender's write and the other way round (LLD §7.1.2 step 6).
SELECT bid_cost_categories FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id) FOR SHARE;

-- name: MoveTender :one
-- The move trigger checks the move against state_transition and sets held_from_state, state_changed_at and terminal_at.
UPDATE tender SET state = sqlc.arg(to_state), contract_executed_on = COALESCE(sqlc.narg(contract_executed_on), contract_executed_on)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = sqlc.arg(from_state)
RETURNING *;

-- name: SetTenderClassification :one
-- Regime and Structure are set by a person only.
UPDATE tender SET
  regime = CASE WHEN sqlc.arg(set_regime)::boolean THEN sqlc.narg(regime)::text ELSE regime END,
  structure = CASE WHEN sqlc.arg(set_structure)::boolean THEN sqlc.narg(structure)::text ELSE structure END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING *;

-- name: SetTenderKeyDates :one
-- Copy of the Key Tender Information dates onto the Tender.
UPDATE tender SET
  submission_deadline = sqlc.narg(submission_deadline),
  offer_valid_until = sqlc.narg(offer_valid_until),
  clarification_deadline = sqlc.narg(clarification_deadline)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING *;

-- name: SetTenderCollection :exec
UPDATE tender SET collection_id = sqlc.arg(collection_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND collection_id IS NULL;

-- name: RestrictTender :one
-- Sets the flag and clears the shares in one statement. The department-list version grows by one.
UPDATE tender SET restricted = true, shared_department_ids = '{}', departments_version = departments_version + 1
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND NOT restricted
RETURNING *;

-- name: AddSharedDepartment :one
UPDATE tender SET shared_department_ids = array_append(shared_department_ids, sqlc.arg(department_id)::uuid),
                  departments_version = departments_version + 1
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND NOT restricted
  AND NOT (sqlc.arg(department_id)::uuid = ANY(shared_department_ids))
RETURNING *;

-- name: RemoveSharedDepartment :one
UPDATE tender SET shared_department_ids = array_remove(shared_department_ids, sqlc.arg(department_id)::uuid),
                  departments_version = departments_version + 1
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
  AND sqlc.arg(department_id)::uuid = ANY(shared_department_ids)
RETURNING *;

-- name: RaiseDepartmentsVersion :one
-- A Deliverable created or abandoned changes the working departments (§7.3.2 step 5, §7.3.13 step 7).
UPDATE tender SET departments_version = departments_version + 1
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING *;

-- name: ListWorkingDepartments :many
-- Owning and contributing departments of the Deliverables that are not abandoned.
SELECT DISTINCT dep AS department_id FROM (
  SELECT d.owning_department_id AS dep FROM deliverable d
  WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.state <> 'abandoned'
  UNION ALL
  SELECT unnest(d.contributing_department_ids) FROM deliverable d
  WHERE d.tenant_id = sqlc.arg(tenant_id) AND d.tender_id = sqlc.arg(tender_id) AND d.state <> 'abandoned'
) w;

-- name: CountTendersTowardLimit :one
-- Concurrent-Tender count. Runs in the SERIALIZABLE transaction that seals a bid decision.
-- The sealing group compares the result with the limit and moves the Tender to Active in the same transaction.
-- The service retries the whole transaction on a serialization failure.
SELECT count(*) AS active_count FROM tender
WHERE tenant_id = sqlc.arg(tenant_id) AND counts_toward_limit;

-- name: FindTendersByMailThread :many
-- Handover matching, first signal. Live Tenders whose filed handover has a Message-ID the mail answers (LLD §7.1.15 step 9).
SELECT DISTINCT t.id, t.received_at, t.client_id
FROM handover h
JOIN tender t ON t.tenant_id = h.tenant_id AND t.id = h.tender_id
WHERE h.tenant_id = sqlc.arg(tenant_id) AND h.internet_message_id = ANY(sqlc.arg(thread_refs)::text[])
  AND t.state IN ('received','assessing','active','submitted','won','on_hold')
ORDER BY t.received_at DESC, t.id DESC;

-- name: ListLiveClientReferences :many
-- Handover matching, second signal: the service looks each reference up as a whole word in the mail.
SELECT t.id, t.received_at, t.client_id, t.client_reference::text AS client_reference
FROM tender t
WHERE t.tenant_id = sqlc.arg(tenant_id) AND length(t.client_reference) >= 5
  AND t.state IN ('received','assessing','active','submitted','won','on_hold')
ORDER BY t.received_at DESC, t.id DESC;

-- name: GetTenderExists :one
-- Tender-exists read for Delegation. One primary-key read.
SELECT id, state FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: MarkLapseProposed :exec
-- Daily deadline job, after the lapse proposal is enqueued in the same transaction. A proposal is pending while
-- lapse_proposed_at is not earlier than state_changed_at.
UPDATE tender SET lapse_proposed_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetTenantSettings :one
SELECT * FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: GetClientForTender :one
SELECT id, name, sector, region, archived_at FROM client_copy WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetStage :one
SELECT * FROM stage WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND id = sqlc.arg(id);

-- name: GetStageForEngineCall :one
-- Stage retry loop, one claimed Stage, read outside any transaction before the engine call.
SELECT * FROM stage WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetStageForUpdate :one
SELECT * FROM stage WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: GetStageByInstance :one
SELECT * FROM stage WHERE tenant_id = sqlc.arg(tenant_id) AND workflow_instance_id = sqlc.arg(workflow_instance_id);

-- name: StageMoveAllowed :one
SELECT EXISTS (SELECT 1 FROM state_transition WHERE machine = sqlc.arg(stage_type)::text
               AND from_state = sqlc.arg(from_state)::text AND to_state = sqlc.arg(to_state)::text) AS allowed;

-- name: ListStagesByInstanceIds :many
-- Joins the engine's task list to Tenders. Items from the engine carry the instance id only.
SELECT id, tender_id, stage_type, state, workflow_instance_id FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND workflow_instance_id = ANY(sqlc.arg(instance_ids)::text[]::uuid[]);

-- name: ListStagesForTender :many
-- Workflows list. Live Stages first, then ended Stages, newest first.
SELECT * FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND (sqlc.narg(live_only)::boolean IS NOT TRUE OR ended_at IS NULL)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListLiveStagesForTenders :many
-- Displayed status and dashboard items. A package workflow row is grouped by type in the service.
SELECT id, tender_id, stage_type, state, package_id, engine_ended_at FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = ANY(sqlc.arg(tender_ids)::text[]::uuid[]) AND ended_at IS NULL
ORDER BY tender_id, created_at;

-- name: CountLiveStageLevelRows :one
-- At most one live Stage row without a package per type, except the generic type.
SELECT count(*) AS live_rows FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND stage_type = sqlc.arg(stage_type) AND package_id IS NULL AND ended_at IS NULL;

-- name: InsertStage :one
-- The base date is the Tender's submission deadline as the locked Tender row holds it. A Stage the service starts on a
-- Tender that is On hold is inserted with wanted posture paused, and the resume sets it running.
INSERT INTO stage (id, tenant_id, tender_id, package_id, stage_type, workflow_id, workflow_version_id,
                   assignee_overrides, started_by_subject_id, started_by_service, base_date, engine_wanted)
SELECT sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(tender_id), sqlc.narg(package_id), sqlc.arg(stage_type),
       sqlc.arg(workflow_id), sqlc.arg(workflow_version_id), sqlc.arg(assignee_overrides), sqlc.arg(started_by_subject_id),
       sqlc.arg(started_by_service),
       t.submission_deadline,
       CASE WHEN t.state = 'on_hold' THEN 'paused'::engine_posture ELSE 'running'::engine_posture END
FROM tender t WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.id = sqlc.arg(tender_id)
RETURNING *;

-- name: MoveStage :one
-- The Stage trigger checks the move against the machine named by stage_type, sets ended_at and, for cancelled, engine_wanted.
UPDATE stage SET state = sqlc.arg(to_state)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = sqlc.arg(from_state) AND ended_at IS NULL
RETURNING *;

-- name: ListLiveStagesForClosing :many
-- Closed-state effect: every live Stage of the Tender, locked in id order.
SELECT id, stage_type, state, package_id FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND ended_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: CancelInstancesOfEndedStages :many
-- Closed-state effects. A Stage that has ended keeps its state, but its instance, or a start still pending, is
-- cancelled (§7.1.13 steps 3 and 7). Re-arms the call.
UPDATE stage SET engine_wanted = 'cancelled', engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND ended_at IS NOT NULL AND engine_ended_at IS NULL
  AND engine_wanted <> 'cancelled'
RETURNING id;

-- name: CancelStageInstance :exec
-- A package move that ends one Stage wants its instance, or a start still pending, cancelled (§7.5.5 step 5). Re-arms the call.
UPDATE stage SET engine_wanted = 'cancelled', engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND engine_ended_at IS NULL AND engine_wanted <> 'cancelled';

-- name: SetWantedPaused :many
-- Hold. Every instance that has not ended, whether or not its Stage has ended.
UPDATE stage SET engine_wanted = 'paused', engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND engine_ended_at IS NULL AND engine_wanted = 'running'
RETURNING id;

-- name: SetWantedRunning :many
-- Resume. Only instances that this Tender paused: the applied posture is paused, or the pause is still pending.
UPDATE stage SET engine_wanted = 'running', engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND engine_ended_at IS NULL AND engine_wanted = 'paused'
RETURNING id;

-- name: RecordEngineStartAccepted :exec
-- base_date_applied is the base date the start sent, which a move confirmed meanwhile may have overtaken.
UPDATE stage SET workflow_instance_id = sqlc.arg(workflow_instance_id), engine_applied = 'running',
                 base_date_applied = sqlc.narg(base_date_sent), started_at = now(), engine_attempts = 0
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND workflow_instance_id IS NULL;

-- name: RecordEngineBaseDateApplied :exec
-- The engine accepted a base-date move. A later confirmed move leaves base_date different, so the job sends again.
UPDATE stage SET base_date_applied = sqlc.arg(base_date_sent), engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: SetLiveStageBaseDates :exec
-- A confirmed deadline move, or the first submission deadline of the Tender. Every live Stage whose instance has not ended.
UPDATE stage SET base_date = sqlc.arg(base_date), engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND ended_at IS NULL AND engine_ended_at IS NULL AND base_date IS DISTINCT FROM sqlc.arg(base_date);

-- name: RecordEngineApplied :exec
UPDATE stage SET engine_applied = sqlc.arg(posture)::engine_posture, engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: RecordEngineAttemptFailed :one
UPDATE stage SET engine_attempts = engine_attempts + 1, engine_next_attempt_at = sqlc.arg(next_attempt_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING engine_attempts;

-- name: ParkEngineCall :exec
-- Sets the next attempt to infinity. Used after a terminal failure and when the engine reports a pause held by someone else.
UPDATE stage SET engine_next_attempt_at = 'infinity'
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: RearmEngineCall :exec
-- Replay of a terminal failure, and a resume event from the engine for an instance whose pause the Tender still wants.
UPDATE stage SET engine_attempts = 0, engine_next_attempt_at = now(),
                 engine_applied = COALESCE(sqlc.narg(engine_applied)::engine_posture, engine_applied)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND engine_ended_at IS NULL;

-- name: RecordEngineEnded :one
-- The engine reports that an instance ended on its own. engine_applied follows engine_wanted.
UPDATE stage SET engine_ended_at = now(), engine_applied = engine_wanted
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND workflow_instance_id IS NOT NULL AND engine_ended_at IS NULL
RETURNING *;

-- name: SetEngineStatus :exec
-- The instance status the engine reported. A status older than the one held changes nothing.
UPDATE stage SET engine_status = sqlc.arg(engine_status), engine_status_at = sqlc.arg(status_at)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
  AND (engine_status_at IS NULL OR engine_status_at < sqlc.arg(status_at));

-- name: SetStageAssigneeOverrides :exec
UPDATE stage SET assignee_overrides = assignee_overrides || sqlc.arg(overrides)::jsonb
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ListPackageRowsOfStageType :many
-- Stage-level completion of Subcontractor Procurement and Vendor Bid Evaluation.
SELECT id, state, ended_at FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND stage_type = sqlc.arg(stage_type) AND package_id IS NOT NULL;

-- name: GetBinding :one
SELECT * FROM stage_workflow_binding WHERE tenant_id = sqlc.arg(tenant_id) AND workflow_id = sqlc.arg(workflow_id);

-- name: ListBindings :many
SELECT * FROM stage_workflow_binding WHERE tenant_id = sqlc.arg(tenant_id) ORDER BY stage_type, workflow_id;

-- name: UpsertBinding :one
INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type, per_package)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(workflow_id), sqlc.arg(stage_type), sqlc.arg(per_package))
ON CONFLICT (tenant_id, workflow_id) DO UPDATE SET stage_type = EXCLUDED.stage_type, per_package = EXCLUDED.per_package,
  record_version = stage_workflow_binding.record_version + 1, updated_at = now()
RETURNING *;

-- name: DeleteBinding :execrows
DELETE FROM stage_workflow_binding WHERE tenant_id = sqlc.arg(tenant_id) AND workflow_id = sqlc.arg(workflow_id);

-- name: ListGenericBindings :many
SELECT workflow_id FROM stage_workflow_binding
WHERE tenant_id = sqlc.arg(tenant_id) AND stage_type = 'generic' ORDER BY workflow_id;

-- name: InsertHandover :one
-- A repeated delivery inserts nothing.
-- The hold time is read on the database's clock, which also expires it.
INSERT INTO handover (id, tenant_id, message_ref, state, received_at, hold_expires_at, decided_at, internet_message_id,
                      thread_refs, sender_check, mail_kind, mail_kind_source, mail_kind_confidence, unreadable,
                      hold_reasons, matched_tender_id, tender_id, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(message_ref), sqlc.arg(state)::handover_state, sqlc.arg(received_at),
        now() + make_interval(days => sqlc.arg(hold_days)::int),
        CASE WHEN sqlc.arg(state)::handover_state <> 'held' THEN now() END,
        sqlc.narg(internet_message_id), sqlc.arg(thread_refs)::text[], sqlc.arg(sender_check)::handover_sender_check,
        sqlc.arg(mail_kind)::handover_mail_kind, sqlc.arg(mail_kind_source)::handover_mail_kind_source,
        sqlc.narg(mail_kind_confidence), sqlc.arg(unreadable),
        sqlc.narg(hold_reasons)::text[]::handover_hold_reason[], sqlc.narg(matched_tender_id), sqlc.narg(tender_id),
        sqlc.arg(protected))
ON CONFLICT (tenant_id, message_ref) DO NOTHING
RETURNING *;

-- name: InsertHandoverFileLink :exec
INSERT INTO handover_file_link (tenant_id, handover_id, link_no, state, reason, state_changed_at)
VALUES (sqlc.arg(tenant_id), sqlc.arg(handover_id), sqlc.arg(link_no), sqlc.arg(state)::handover_link_state,
        sqlc.narg(reason)::handover_link_reason, now());

-- name: ListHandoverLinks :many
SELECT * FROM handover_file_link
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = ANY(sqlc.arg(handover_ids)::text[]::uuid[])
ORDER BY handover_id, link_no;

-- name: GetHandoverLinkForUpdate :one
SELECT * FROM handover_file_link
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id) AND link_no = sqlc.arg(link_no)
FOR UPDATE;

-- name: MoveHandoverLink :one
UPDATE handover_file_link SET state = sqlc.arg(state)::handover_link_state, state_changed_at = now(),
                              state_changed_by_subject_id = sqlc.arg(subject_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND handover_id = sqlc.arg(handover_id) AND link_no = sqlc.arg(link_no)
RETURNING *;

-- name: CountTenderMailLinks :many
-- The handovers of one Tender that have file links, each with its outstanding count (LLD §7.2.23 step 10).
SELECT h.id, count(*) FILTER (WHERE l.state = 'needs_download') AS outstanding
FROM handover h
JOIN handover_file_link l ON l.tenant_id = h.tenant_id AND l.handover_id = h.id
WHERE h.tenant_id = sqlc.arg(tenant_id) AND h.tender_id = sqlc.arg(tender_id)
GROUP BY h.id, h.received_at
ORDER BY h.received_at, h.id;

-- name: GetHandoverByMessageRef :one
SELECT * FROM handover WHERE tenant_id = sqlc.arg(tenant_id) AND message_ref = sqlc.arg(message_ref);

-- name: GetHandover :one
SELECT * FROM handover WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetHandoverForUpdate :one
SELECT * FROM handover WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: ListHeldHandovers :many
-- Held list. Newest first. The service decrypts the page in one batch call.
SELECT * FROM handover
WHERE tenant_id = sqlc.arg(tenant_id) AND state = 'held'
  AND (sqlc.narg(after_received_at)::timestamptz IS NULL
       OR (received_at, id) < (sqlc.narg(after_received_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListReopenableHandovers :many
-- Handovers closed by expiry whose documents are not purged.
SELECT * FROM handover
WHERE tenant_id = sqlc.arg(tenant_id) AND state = 'rejected' AND rejection_reason = 'expired' AND purged_at IS NULL
  AND (sqlc.narg(after_decided_at)::timestamptz IS NULL
       OR (decided_at, id) < (sqlc.narg(after_decided_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY decided_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: AttachHandover :one
UPDATE handover SET state = 'attached', tender_id = sqlc.arg(tender_id), decided_at = now(), decided_by_subject_id = sqlc.arg(subject_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'held'
RETURNING *;

-- name: RecordHandoverAsNewTender :one
UPDATE handover SET state = 'new_tender', tender_id = sqlc.arg(tender_id), decided_at = now(), decided_by_subject_id = sqlc.arg(subject_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'held'
RETURNING *;

-- name: RejectHandover :one
UPDATE handover SET state = 'rejected', rejection_reason = 'declined', decided_at = now(), decided_by_subject_id = sqlc.arg(subject_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'held'
RETURNING *;

-- name: ExpireHandover :one
-- Deadline job, one claimed handover per transaction with the tenant set. Matches only a held row after the hold time.
UPDATE handover SET state = 'rejected', rejection_reason = 'expired', decided_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND state = 'held' AND hold_expires_at <= now()
RETURNING *;

-- name: ClaimExpiredHandovers :many
SELECT tenant_id::uuid AS tenant_id, handover_id::uuid AS handover_id FROM claim_expired_handovers(sqlc.arg(batch)::int);

-- name: GetHandoverHoldDays :one
SELECT handover_hold_days FROM tenant_settings WHERE tenant_id = sqlc.arg(tenant_id);

-- name: SetHandoverProtected :exec
UPDATE handover SET protected = sqlc.arg(protected)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protected IS NOT NULL;

-- name: ReopenHandover :one
-- One statement moves the handover back to held and restores its documents, because the document trigger allows the
-- restore of an expired handover's versions only in the statement that reopens it. The hold time runs on the database's
-- clock, which also expires it.
WITH h AS (
  UPDATE handover SET state = 'held', rejection_reason = NULL, decided_at = NULL, decided_by_subject_id = NULL,
                      hold_expires_at = now() + make_interval(days => sqlc.arg(hold_days)::int)
  WHERE handover.tenant_id = sqlc.arg(tenant_id) AND handover.id = sqlc.arg(id) AND handover.state = 'rejected'
    AND handover.rejection_reason = 'expired'
  RETURNING handover.id
), d AS (
  UPDATE document_version v SET deleted_at = NULL, deleted_reason = NULL, purge_due_at = NULL
  FROM h
  WHERE v.tenant_id = sqlc.arg(tenant_id) AND v.handover_id = h.id AND v.deleted_reason = 'handover_expired'
    AND v.purged_at IS NULL
  RETURNING v.id
)
SELECT (SELECT count(*) FROM h) AS handovers_reopened, (SELECT count(*) FROM d) AS versions_restored;

-- name: ListHandoversReadyToClear :many
-- Retention purge role. A decided handover whose versions are all purged has its message text cleared. One with a file
-- link keeps it while the links can still be worked on: until its Tender is terminal, or, when rejected, for the
-- deleted-document retention (LLD §7.2.9 step 7).
SELECT h.id, h.tenant_id FROM handover h
LEFT JOIN tender t ON t.tenant_id = h.tenant_id AND t.id = h.tender_id
LEFT JOIN tenant_settings s ON s.tenant_id = h.tenant_id
WHERE h.purged_at IS NULL AND h.state <> 'held'
  AND NOT EXISTS (SELECT 1 FROM document_version v WHERE v.tenant_id = h.tenant_id AND v.handover_id = h.id AND v.purged_at IS NULL)
  AND (NOT EXISTS (SELECT 1 FROM handover_file_link l WHERE l.tenant_id = h.tenant_id AND l.handover_id = h.id)
       OR t.terminal_at IS NOT NULL
       OR (h.state = 'rejected' AND h.decided_at <= now() - make_interval(days => COALESCE(s.deleted_document_retention_days, 30))))
ORDER BY h.decided_at
LIMIT sqlc.arg(batch_limit);

-- name: ClearHandoverText :exec
UPDATE handover SET purged_at = now(), protected = NULL WHERE id = sqlc.arg(id) AND purged_at IS NULL;

-- name: InsertTerminalFailure :one
INSERT INTO terminal_failure (id, tenant_id, tender_id, operation, subject_id, inputs, attempts, error_code, last_attempt_at, protected)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.narg(tender_id), sqlc.arg(operation), sqlc.narg(subject_id), sqlc.arg(inputs),
        sqlc.arg(attempts), sqlc.arg(error_code), sqlc.arg(last_attempt_at), sqlc.narg(protected))
RETURNING *;

-- name: OpenFailureStats :many
-- The open terminal-failure records of every tenant by operation, with the age in seconds of the oldest. It runs
-- under the system role.
SELECT operation, count(*)::bigint AS open_count, EXTRACT(EPOCH FROM now() - min(created_at))::float8 AS oldest_age_seconds
FROM terminal_failure
WHERE resolved_at IS NULL
GROUP BY operation;

-- name: ListTerminalFailures :many
-- Open failures first by default. Newest first.
SELECT id, tender_id, operation, subject_id, attempts, error_code, last_attempt_at, resolved_at, resolution, resolved_by_subject_id, created_at, record_version
FROM terminal_failure
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(include_resolved)::boolean OR resolved_at IS NULL)
  AND (sqlc.narg(tender_id)::uuid IS NULL OR tender_id = sqlc.narg(tender_id))
  AND (sqlc.narg(operation)::text IS NULL OR operation = sqlc.narg(operation))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: GetTerminalFailure :one
SELECT * FROM terminal_failure WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetStartRefusal :one
-- The engine's code of a person's refused start and the nodes it named, which the refusal recorded (§7.1.21 step 16).
SELECT error_code, COALESCE(inputs -> 'node_keys', '[]'::jsonb)::jsonb AS node_keys FROM terminal_failure
WHERE tenant_id = sqlc.arg(tenant_id) AND operation = 'stage_start' AND subject_id = sqlc.arg(stage_id)
ORDER BY created_at DESC
LIMIT 1;

-- name: GetTerminalFailureForUpdate :one
SELECT * FROM terminal_failure WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: ResolveTerminalFailure :one
UPDATE terminal_failure SET resolved_at = now(), resolution = sqlc.arg(resolution)::failure_resolution,
  resolved_by_subject_id = sqlc.arg(subject_id)::uuid, record_version = record_version + 1, updated_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND resolved_at IS NULL
RETURNING *;

-- name: PostponeTerminalFailure :exec
-- A record the authoring runs job cannot resolve now is left out of its claim for a while (§7.3.26 item 8).
UPDATE terminal_failure SET job_lease_until = now() + make_interval(secs => sqlc.arg(seconds)::int)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND resolved_at IS NULL;

-- name: ListRestrictedTenderIds :many
SELECT id FROM tender
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[]) AND restricted;

-- name: ListRestrictedTendersForRepublish :many
-- Restriction republish: one page of the restricted Tenders of the tenant after a Tender id, with the sequence of
-- each chain.
SELECT t.id, h.last_seq AS chain_seq FROM tender t
JOIN chain_head h ON h.tenant_id = t.tenant_id AND h.chain_key = t.id
WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.restricted AND t.id > sqlc.arg(after_id)
ORDER BY t.id
LIMIT sqlc.arg(page_size);

-- name: CountOpenTerminalFailures :one
-- Failed-operations gauge source. Cross-tenant aggregate under the system role.
SELECT count(*) AS open_failures FROM terminal_failure WHERE resolved_at IS NULL;

-- name: SnapshotTime :one
-- Reporting export: the transaction's start time, read by the snapshot's first statement.
SELECT now()::timestamptz AS snapshot_at;

-- name: ExportTenders :many
-- Reporting export, Tenders: the fields of the TenderMoved payload with the last sequence of the Tender's chain.
SELECT t.id, t.state, t.held_from_state, t.client_id, t.sector, t.region, t.restricted, t.estimated_value, t.estimated_value_currency,
       t.received_at, t.submission_deadline, t.state_changed_at, t.terminal_at, t.bd_owner_user_id, t.shared_department_ids,
       t.departments_version, h.last_seq AS chain_seq
FROM tender t
JOIN chain_head h ON h.tenant_id = t.tenant_id AND h.chain_key = t.id
WHERE t.tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR t.id > sqlc.narg(cursor_id)::uuid)
ORDER BY t.id
LIMIT sqlc.arg(page_size);

-- name: MarkDocumentVersionsCited :exec
-- Sets cited on the named versions. Called in the transaction of the citing record, and by the Company Records consumer
-- for the documents of a library item version or a vendor's prequalification.
UPDATE document_version SET cited = true
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::text[]::uuid[]) AND NOT cited;

-- name: CountPendingEngineCalls :one
SELECT count(*) AS pending FROM stage
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND engine_ended_at IS NULL AND engine_wanted IS DISTINCT FROM engine_applied;

-- name: ClaimTenderEngineCalls :many
-- Inline calls after a hold or resume claim the Tender's due Stages with the lease, as the Stage retry job does.
UPDATE stage SET engine_next_attempt_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::int)
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id) AND workflow_instance_id IS NOT NULL
  AND engine_ended_at IS NULL AND engine_wanted IS DISTINCT FROM engine_applied AND engine_next_attempt_at <= now()
RETURNING id;

-- name: ClaimStageStart :many
-- A person's start is sent inline after its commit, under the lease the Stage retry job also honours (§7.1.21 step 13).
-- The send is recorded as claim_stage_engine_calls records it, so a later cancel stops a start the engine took
-- (§7.1.20 step 1).
UPDATE stage SET engine_next_attempt_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::int),
  engine_start_sent_at = COALESCE(engine_start_sent_at, now())
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND workflow_instance_id IS NULL
  AND engine_ended_at IS NULL AND engine_wanted <> 'cancelled' AND engine_next_attempt_at <= now()
  -- A start never sent waits for the resume of a paused Stage (§7.1.20 step 5).
  AND NOT (engine_wanted = 'paused' AND engine_start_sent_at IS NULL)
RETURNING id;

-- name: IsLiveDocumentVersionOfTender :one
SELECT EXISTS (SELECT 1 FROM document_version
               WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
                 AND tender_id = sqlc.arg(tender_id) AND deleted_at IS NULL) AS live;

-- name: ClaimStageEngineCalls :many
SELECT tenant_id::uuid AS tenant_id, stage_id::uuid AS stage_id
FROM claim_stage_engine_calls(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));


-- ---------- Key Tender Information extraction requests (§7.2.18) ----------

-- name: RequestKtiExtraction :one
-- Records the request and sets the due time when none is pending, no earlier than the window after the last call.
UPDATE tender SET kti_extraction_requested_at = now(),
  kti_extraction_due_at = COALESCE(kti_extraction_due_at,
                                   GREATEST(now(), kti_extraction_called_at + make_interval(secs => sqlc.arg(window_seconds)::float8)))
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING kti_extraction_due_at::timestamptz AS due_at;

-- name: ClaimKtiExtractions :many
SELECT tenant_id::uuid AS tenant_id, tender_id::uuid AS tender_id, claimed_due_at::timestamptz AS claimed_due_at,
       claimed_at::timestamptz AS claimed_at
FROM claim_kti_extractions(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(lease_seconds)::int));

-- name: RecordKtiExtractionCall :exec
-- A request made during the call keeps the extraction due one window after it; otherwise nothing is due.
UPDATE tender SET kti_extraction_called_at = now(), kti_extraction_attempts = 0,
  kti_extraction_source_version_id = sqlc.narg(source_version_id),
  kti_extraction_due_at = CASE WHEN kti_extraction_requested_at > sqlc.arg(claimed_at)::timestamptz
                               THEN now() + make_interval(secs => sqlc.arg(window_seconds)::float8) END
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: FailKtiExtraction :one
-- The wait starts at the base and doubles per failed call up to the cap.
UPDATE tender SET kti_extraction_attempts = kti_extraction_attempts + 1,
  kti_extraction_due_at = now() + make_interval(secs => LEAST(sqlc.arg(cap_seconds)::float8,
                                                              sqlc.arg(base_seconds)::float8 * power(2, kti_extraction_attempts)))
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
RETURNING kti_extraction_attempts;

-- name: ClearKtiExtraction :exec
UPDATE tender SET kti_extraction_due_at = NULL, kti_extraction_attempts = 0
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: GetKtiExtractionDue :one
SELECT kti_extraction_due_at FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);

-- name: ClaimUnansweredExtractions :many
SELECT tenant_id::uuid AS tenant_id, tender_id::uuid AS tender_id, called_at::timestamptz AS called_at
FROM claim_unanswered_extractions(sqlc.arg(batch)::int, make_interval(secs => sqlc.arg(age_seconds)::int));

-- name: SetUnsetLiveStageBaseDates :exec
-- A Tender's first submission deadline: the live Stages started without a base date (§7.2.14 step 8).
UPDATE stage SET base_date = sqlc.arg(base_date), engine_attempts = 0, engine_next_attempt_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND tender_id = sqlc.arg(tender_id)
  AND ended_at IS NULL AND engine_ended_at IS NULL AND base_date IS NULL;

-- name: GetKtiExtractionSource :one
SELECT kti_extraction_source_version_id FROM tender WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);
