//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestAbandonFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review", "Ops/Next")
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", e.reviewer.UserID)}
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)

	var got svcauth.Forced
	failed := sweepInSubtest(t, "abandon", f, tenant, func(attempt int) error {
		var err error
		got, _, err = svc.Abandon(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("ab-%d", attempt), Fingerprint: "a"}, e.tender, e.deliverable, "Not needed.", e.recordVersion(t))
		return err
	})
	for _, call := range []string{"Store.StageWorkflow", "Steps.InstanceView", "Catalog.Nodes", "Crypto.Encrypt", "Steps.ForceForward", "Store.DeleteDrafts", "Store.MoveDeliverable",
		"Store.MoveSection", "Store.LiveRun", "Artifacts.Void", "Evidence.Append", "Outbox.Enqueue", "Tenders.DepartmentsChanged"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, authoring.DeliverableAbandoned, got.State)

	// A repeat of the key answers from the stored move.
	fr := newArmedFaults(t)
	svcR := e.failing(fr)
	failed = sweepInSubtest(t, "replay", fr, tenant, func(int) error {
		_, replayed, err := svcR.Abandon(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("ab-%d", len(failed)+1), Fingerprint: "a"}, e.tender, e.deliverable, "Not needed.", 1)
		assert.True(t, replayed || err != nil)
		return err
	})
	assert.Contains(t, failed, "Reads.Deliverable")
}

// Abandoning moves every Section that is not abandoned already, keeps the tier each reached, deletes the drafts and
// records the move once (§7.3.13 steps 6 to 9).
func TestAbandonMovesTheSectionsDeletesTheDraftsAndRecordsTheMove(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review", "Ops/Next")
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", e.reviewer.UserID)}
	gone := uuid.New()
	authoringAbandonExec(t, `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers)
		VALUES ($1, $2, $3, $4, 90, 'Extra', '{1}')`, gone, e.id.TenantID, e.deliverable, e.tender)
	authoringAbandonExec(t, `UPDATE section SET state = 'abandoned' WHERE id = $1`, gone)
	authoringAbandonExec(t, `INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected) VALUES ($1, $2, $3, 'sealed')
		ON CONFLICT (section_id) DO NOTHING`, e.id.TenantID, e.section(t, "scope"), e.preparator.UserID)
	sections := func(where string) int {
		return authoringAbandonCount(t, `SELECT count(*) FROM section WHERE deliverable_id = $1 AND `+where, e.deliverable)
	}
	others := sections(`state <> 'abandoned'`)
	require.Positive(t, others)
	reached := sections(`tier_reached > 0`)
	require.Positive(t, reached)
	version := authoringAbandonRV(t, e)

	authoringAbandonAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(version)).
		ok(t, http.StatusOK)

	assert.Zero(t, sections(`state <> 'abandoned'`))
	assert.Equal(t, reached, sections(`tier_reached > 0`), "the tier reached is kept")
	assert.Zero(t, authoringAbandonCount(t, `SELECT count(*) FROM section_draft d JOIN section s ON s.id = d.section_id WHERE s.deliverable_id = $1`, e.deliverable))
	assert.Equal(t, "abandoned", authoringAbandonState(t, e))
	assert.Greater(t, authoringAbandonRV(t, e), version)
	var seq float64
	moved := authoringIssueJSONRows(t, `SELECT (payload || jsonb_build_object('seq', seq))::text FROM evidence_log WHERE chain_key = $1
		AND entry_type = 'DeliverableMoved' AND payload ->> 'cause' = 'abandoned'`, e.tender)
	require.Len(t, moved, 1)
	seq, _ = moved[0]["seq"].(float64)
	assert.Len(t, moved[0]["section_ids"], others)
	events := func(kind string) []map[string]any {
		return authoringIssueJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
			AND event_type = $2 ORDER BY ordering_seq`, e.tender.String(), kind)
	}
	abandoned := events("TenderDeliverableAbandoned")
	require.Len(t, abandoned, 1)
	assert.Subset(t, abandoned[0], map[string]any{"deliverable_id": e.deliverable.String(), "abandoned_by": e.id.UserID.String(),
		"section_count": float64(others), "artifact_voided": false, "cause": "by_user", "chain_seq": seq,
		"reason_hash": moved[0]["reason_hash"]})
	changed := events("TenderDeliverableChanged")
	assert.Equal(t, "abandoned", changed[len(changed)-1]["state"])
	assert.NotEmpty(t, events("TenderDepartmentsChanged"))
}

func TestAbandonOfADeliverableWithNoLiveNodeForcesNothing(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review")
	e.prepared(t)
	e.engine.steps = nil
	forced := e.engine.state()

	_, _, err := e.svc.Abandon(e.ctx, e.id, &write.Key{Value: "ab-none", Fingerprint: "a"}, e.tender, e.deliverable, "No live step.", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, forced, e.engine.state(), "no node of the Deliverable is live, so the workflow is not moved")
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableAbandoned, d.State)
}

func TestAbandonRefusals(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review")
	e.prepared(t)
	tenant := e.id.TenantID
	before := tenantRows(t, tenant)

	_, _, err := e.svc.Abandon(e.ctx, e.id, &write.Key{Value: "ab-last", Fingerprint: "a"}, e.tender, e.deliverable, "Nothing follows.", e.recordVersion(t))
	assert.Equal(t, "WORKFLOW_STEP_CONFLICT", codeName(t, err), "a Deliverable whose node is the last of the workflow has no node to force to")
	_, _, err = e.svc.Abandon(e.ctx, e.preparator, &write.Key{Value: "ab-role", Fingerprint: "r"}, e.tender, e.deliverable, "Not an admin.", e.recordVersion(t))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	after := tenantRows(t, tenant)
	assert.Equal(t, before["deliverable"], after["deliverable"])
	assert.Equal(t, before["section"], after["section"])
}

// authoringAbandonStore wraps the Authoring store with hooks at the calls an abandon makes before and inside its effect.
type authoringAbandonStore struct {
	portauth.Store
	beforeStageWorkflow func() error
	moveSectionErr      error
	moveDeliverableErr  error
}

func (s authoringAbandonStore) StageWorkflow(ctx context.Context, tenantID, stageID uuid.UUID) (uuid.UUID, uuid.UUID, *uuid.UUID, error) {
	if s.beforeStageWorkflow != nil {
		if err := s.beforeStageWorkflow(); err != nil {
			return uuid.Nil, uuid.Nil, nil, err
		}
	}
	return s.Store.StageWorkflow(ctx, tenantID, stageID)
}

func (s authoringAbandonStore) MoveSection(ctx context.Context, sec authoring.Section, to authoring.SectionState, tier authoring.Tier) (authoring.Section, error) {
	if s.moveSectionErr != nil {
		return authoring.Section{}, s.moveSectionErr
	}
	return s.Store.MoveSection(ctx, sec, to, tier)
}

func (s authoringAbandonStore) MoveDeliverable(ctx context.Context, d authoring.Deliverable, to authoring.DeliverableState) (authoring.Deliverable, error) {
	if s.moveDeliverableErr != nil {
		return authoring.Deliverable{}, s.moveDeliverableErr
	}
	return s.Store.MoveDeliverable(ctx, d, to)
}

// authoringAbandonBarrier holds each caller until all of them have arrived, so that the requests under test pass their
// pre-checks before any of them takes the Tender lock.
type authoringAbandonBarrier struct {
	arrived atomic.Int32
	want    int32
	ready   chan struct{}
}

func newAuthoringAbandonBarrier(want int32) *authoringAbandonBarrier {
	return &authoringAbandonBarrier{want: want, ready: make(chan struct{})}
}

func (b *authoringAbandonBarrier) wait() error {
	if b.arrived.Add(1) == b.want {
		close(b.ready)
	}
	select {
	case <-b.ready:
		return nil
	case <-time.After(30 * time.Second):
		return errors.New("the other request never arrived")
	}
}

// authoringAbandonEnv is the review environment with no live task, so an abandon forces nothing in the engine.
func authoringAbandonEnv(t *testing.T) *reviewEnv {
	t.Helper()
	e := newReviewEnv(t)
	e.engine.steps = nil
	return e
}

func authoringAbandonAPI(t *testing.T, e *reviewEnv, mutate func(*svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	if mutate != nil {
		mutate(&d)
	}
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

func authoringAbandonPath(tender, deliverable uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/deliverables/" + deliverable.String() + "/abandon"
}

func authoringAbandonBody(rv int64) map[string]any {
	return map[string]any{"reason": "Not needed.", "record_version": rv}
}

func authoringAbandonExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func authoringAbandonCount(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func authoringAbandonRV(t *testing.T, e *reviewEnv) int64 {
	t.Helper()
	var rv int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM deliverable WHERE id = $1`, e.deliverable).Scan(&rv))
	return rv
}

func authoringAbandonState(t *testing.T, e *reviewEnv) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&s))
	return s
}

func authoringAbandonEntries(t *testing.T, e *reviewEnv, entryType string) int {
	t.Helper()
	n := 0
	for _, got := range entryTypes(t, e.tender) {
		if got == entryType {
			n++
		}
	}
	return n
}

// authoringAbandonGate is the Tender gate of the environment over a grant source of the test's own.
func authoringAbandonGate(t *testing.T, e *reviewEnv, grants *mocks.MockGrants) svclc.Gate {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	depts := mocks.NewMockSystemDepartments(gomock.NewController(t))
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(pool)
	return svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
}

// authoringAbandonRestricted restricts the Tender and has the gate answer the Admin's grant check with the grant and error.
func authoringAbandonRestricted(t *testing.T, e *reviewEnv, d *svcauth.Deps, grant access.Grant, err error) {
	t.Helper()
	authoringAbandonExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	grants := mocks.NewMockGrants(gomock.NewController(t))
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, true).Return(grant, err)
	d.Tenders = authoringAbandonGate(t, e, grants)
}

func TestAbandonRoute_Refused_AnswersTheProblemAndChangesNothing(t *testing.T) {
	type request struct {
		tender, deliverable uuid.UUID
	}
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request
	}{
		{"a restricted Tender the Admin holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			authoringAbandonRestricted(t, e, d, access.Grant{}, nil)
			return request{e.tender, e.deliverable}
		}},
		{"a restricted Tender the Admin holds a grant below edit on", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			authoringAbandonRestricted(t, e, d, access.Grant{Level: access.LevelView}, nil)
			return request{e.tender, e.deliverable}
		}},
		{"an unknown Tender", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{uuid.New(), e.deliverable}
		}},
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			tenant, tender := uuid.New(), uuid.New()
			require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
			return request{tender, e.deliverable}
		}},
		{"an unknown Deliverable", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.tender, uuid.New()}
		}},
		{"a Deliverable of another Tender of the tenant", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			var tender uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
				VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&tender))
			stage := insertStage(t, e.id.TenantID, tender, "generic", false)
			foreign := uuid.New()
			authoringAbandonExec(t, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, title,
				skeleton_key, profile_version, eligibility, native_file, owning_department_id, contributing_department_ids, prepare_node_key,
				review_node_key, approve_node_key, state)
				SELECT $2, tenant_id, $3, $4, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility, native_file,
				       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key, state
				FROM deliverable WHERE id = $1`, e.deliverable, foreign, tender, stage)
			return request{e.tender, foreign}
		}},
		{"a Deliverable of another tenant", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.tender, newReadsEnv(t).deliverable}
		}},
		{"a Tender withdrawn", http.StatusConflict, "TENDER_CLOSED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringAbandonExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
			return request{e.tender, e.deliverable}
		}},
		{"a Tender lost", http.StatusConflict, "TENDER_CLOSED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringAbandonExec(t, `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
			return request{e.tender, e.deliverable}
		}},
		{"a Tender on hold", http.StatusConflict, "TENDER_ON_HOLD", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringAbandonExec(t, `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
			return request{e.tender, e.deliverable}
		}},
		{"a Deliverable that belongs to a Package", http.StatusConflict, "DELIVERABLE_BELONGS_TO_PACKAGE", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			pkg := uuid.New()
			authoringAbandonExec(t, `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
				VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, pkg, e.id.TenantID, e.tender, engDept)
			authoringAbandonExec(t, `UPDATE deliverable SET package_id = $2 WHERE id = $1`, e.deliverable, pkg)
			return request{e.tender, e.deliverable}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringAbandonEnv(t)
			d := e.deps
			req := tc.arrange(t, e, &d)
			before := tenantRows(t, e.id.TenantID)
			entriesBefore := len(entryTypes(t, e.tender))
			api := authoringAbandonAPI(t, e, func(out *svcauth.Deps) { *out = d })

			api.keyed(e.id, http.MethodPost, authoringAbandonPath(req.tender, req.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))).
				refused(t, tc.status, tc.code)

			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "nothing is written for the tenant")
			assert.Len(t, entryTypes(t, e.tender), entriesBefore, "no evidence entry is written")
		})
	}
}

func TestAbandonRoute_TenderAccessReadFails_AnswersTheErrorBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"the access lookup is down", errcode.New(errcode.TenderACLUnavailable, ""), http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE"},
		{"the access read fails for another reason", errors.New("grants store failed"), http.StatusInternalServerError, "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringAbandonEnv(t)
			d := e.deps
			authoringAbandonRestricted(t, e, &d, access.Grant{}, tc.err)
			before := tenantRows(t, e.id.TenantID)
			api := authoringAbandonAPI(t, e, func(out *svcauth.Deps) { *out = d })

			api.keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))).
				refused(t, tc.status, tc.code)

			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "nothing is written and no key is claimed")
		})
	}
}

func TestAbandonRoute_RecordVersionMissing_Returns400NamingTheField(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []any
	}{
		{"record_version absent", `{"reason":"Not needed."}`, []any{
			map[string]any{"field": "record_version", "message": "is required"},
		}},
		{"record_version null", `{"reason":"Not needed.","record_version":null}`, []any{
			map[string]any{"field": "record_version", "message": "is required"},
		}},
		{"reason and record_version both missing", `{}`, []any{
			map[string]any{"field": "reason", "message": "is required"},
			map[string]any{"field": "record_version", "message": "is required"},
		}},
		{"both missing and a profile_version that abandon does not ask for", `{"profile_version":"v8"}`, []any{
			map[string]any{"field": "reason", "message": "is required"},
			map[string]any{"field": "record_version", "message": "is required"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringAbandonEnv(t)
			before := tenantRows(t, e.id.TenantID)

			resp := authoringAbandonAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), tc.body)

			resp.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Equal(t, tc.want, resp.JSON(t)["validationErrors"])
			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "nothing is written")
		})
	}
}

func TestAbandonRoute_ChangedRowDuringTheMove_Returns409WithNoCurrentVersion(t *testing.T) {
	cases := []struct {
		name  string
		store func(portauth.Store) portauth.Store
	}{
		{"a Section gone between the lock and its move", func(s portauth.Store) portauth.Store {
			return authoringAbandonStore{Store: s, moveSectionErr: authoring.ErrNotFound}
		}},
		{"the Deliverable row gone between the lock and its move", func(s portauth.Store) portauth.Store {
			return authoringAbandonStore{Store: s, moveDeliverableErr: authoring.ErrNotFound}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringAbandonEnv(t)
			before := tenantRows(t, e.id.TenantID)
			api := authoringAbandonAPI(t, e, func(d *svcauth.Deps) { d.Store = tc.store(d.Store) })

			resp := api.keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e)))

			resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
			assert.NotContains(t, resp.JSON(t), "current_record_version")
			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "the sections moved ahead of the failure are rolled back")
		})
	}
}

func TestAbandonRoute_LiveAutomationRun_EndsOneWithNoGenerationAndLeavesOneWithAGeneration(t *testing.T) {
	cases := []struct {
		name      string
		generated bool
	}{
		{"a run still Starting", false},
		{"a run with a generation", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringAbandonEnv(t)
			tenant := e.id.TenantID
			// A run left live would be claimed by a later test that passes the run job over every tenant's rows.
			t.Cleanup(func() { endLiveRuns(tenant) })
			run := uuid.New()
			authoringAbandonExec(t, `INSERT INTO automation_run (id, tenant_id, deliverable_id, started_by_subject_id, starter_tenant_roles,
				starter_departments, plan, residency_mode, principal_id, recipients, auto_release_outline)
				VALUES ($1, $2, $3, $4, '{}', '[]', 'standard', 'eu', $5, '[]', false)`, run, tenant, e.deliverable, e.preparator.UserID, uuid.New())
			if tc.generated {
				authoringAbandonExec(t, `UPDATE automation_run SET generation_id = $2, artefact_id = 'art-1' WHERE id = $1`, run, "gen-"+run.String())
			}

			authoringAbandonAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))).
				ok(t, http.StatusOK)

			var ended bool
			var reason string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT ended_at IS NOT NULL, coalesce(end_reason::text, '') FROM automation_run WHERE id = $1`, run).
				Scan(&ended, &reason))
			if tc.generated {
				assert.False(t, ended, "a started run is left to the reconciliation job (§7.3.13 step 6)")
				assert.Zero(t, authoringAbandonEntries(t, e, "AutomationRunEnded"))
				return
			}
			assert.True(t, ended)
			assert.Equal(t, "cancelled", reason)
			assert.Equal(t, 1, authoringAbandonCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'AutomationRunEnded'
				AND payload->>'run_id' = $2 AND payload->>'end_reason' = 'cancelled' AND payload->>'source' = 'person'`, e.tender, run.String()))
		})
	}
}

func TestAbandonRoute_RenderedArtifact_IsVoidedAndReported(t *testing.T) {
	cases := []struct {
		name   string
		build  func(t *testing.T) *reviewEnv
		voided bool
	}{
		{"an approved Deliverable with a rendered artifact", func(t *testing.T) *reviewEnv {
			e, d := awaitingApproval(t)
			require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
				_, err := e.svc.Approved(ctx, e.approver, d)
				return err
			}))
			require.Positive(t, authoringAbandonCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
			e.engine.steps = nil
			return e
		}, true},
		{"a Deliverable with no artifact", authoringAbandonEnv, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.build(t)
			artifacts := authoringAbandonCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1`, e.deliverable)

			got := authoringAbandonAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))).
				ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, tc.voided, got["artifact_voided"])
			assert.Equal(t, "abandoned", got["state"])
			assert.Zero(t, authoringAbandonCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
			assert.Equal(t, artifacts, authoringAbandonCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1`, e.deliverable), "an artifact is voided, never deleted")
			wantEntries := 0
			if tc.voided {
				wantEntries = 1
				assert.Equal(t, 1, authoringAbandonCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'voided'`, e.deliverable))
			}
			assert.Equal(t, wantEntries, authoringAbandonEntries(t, e, "ArtifactVoided"))
		})
	}
}

func TestAbandonRoute_NoContributingDepartments_AnswersAnEmptyArrayAndNoSectionCounts(t *testing.T) {
	e := authoringAbandonEnv(t)
	authoringAbandonExec(t, `UPDATE deliverable SET contributing_department_ids = '{}' WHERE id = $1`, e.deliverable)

	got := authoringAbandonAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))).
		ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, []any{}, got["contributing_department_ids"], "no department contributes, and the list is not null")
	assert.NotContains(t, got, "section_counts")
	assert.Nil(t, got["package_id"])
	assert.Equal(t, "abandoned", got["state"])
}

func TestAbandonRoute_TwoRequestsOnTheSameVersion_OneAbandonsAndTheOtherIsRefusedByVersion(t *testing.T) {
	e := authoringAbandonEnv(t)
	barrier := newAuthoringAbandonBarrier(2)
	api := authoringAbandonAPI(t, e, func(d *svcauth.Deps) {
		d.Store = authoringAbandonStore{Store: d.Store, beforeStageWorkflow: barrier.wait}
	})
	rv := authoringAbandonRV(t, e)
	movesBefore := authoringAbandonEntries(t, e, "DeliverableMoved")

	// Each request passes its pre-checks against the same open Deliverable before either takes the Tender lock.
	var wg sync.WaitGroup
	answers := make([]*apiResponse, 2)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = api.keyed(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(rv))
		}()
	}
	wg.Wait()

	require.EqualValues(t, 2, barrier.arrived.Load(), "both requests reached the lock")
	var won, lost *apiResponse
	for _, a := range answers {
		switch a.Status {
		case http.StatusOK:
			won = a
		case http.StatusConflict:
			lost = a
		}
	}
	require.NotNil(t, won, "one request abandons: %s / %s", answers[0].Body, answers[1].Body)
	require.NotNil(t, lost, "the other is refused: %s / %s", answers[0].Body, answers[1].Body)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", lost.Code())
	assert.Equal(t, won.JSON(t)["record_version"], lost.JSON(t)["current_record_version"], "the loser is told the version the winner left")
	assert.Equal(t, "abandoned", authoringAbandonState(t, e))
	assert.Equal(t, movesBefore+1, authoringAbandonEntries(t, e, "DeliverableMoved"), "one abandon is recorded")
}

// authoringAbandonSteps counts the force-forwards an abandon sends to the engine.
type authoringAbandonSteps struct {
	portlc.StepActions
	forwards atomic.Int32
}

func (s *authoringAbandonSteps) ForceForward(ctx context.Context, id identity.Identity, view portlc.InstanceView, node, key string) error {
	s.forwards.Add(1)
	return s.StepActions.ForceForward(ctx, id, view, node, key)
}

func authoringAbandonApproved(t *testing.T) *reviewEnv {
	t.Helper()
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	e.engine.steps = nil
	return e
}

func TestAbandonRoute_ReplayOfAnAbandonThatVoidedAnArtifact_ReportsTheArtifactAsVoided(t *testing.T) {
	e := authoringAbandonApproved(t)
	api := authoringAbandonAPI(t, e, nil)
	path, body := authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))

	first := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", "voided-replay").ok(t, http.StatusOK).JSON(t)
	again := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", "voided-replay").ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, true, first["artifact_voided"])
	assert.Equal(t, true, again["artifact_voided"], "the replay answers the first result")
}

func TestAbandonRoute_KeyCompletedByAnotherRequestBeforeTheClaim_ReportsTheArtifactAsVoided(t *testing.T) {
	e := authoringAbandonApproved(t)
	path, body := authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(authoringAbandonRV(t, e))
	var api *httpAPI
	var inner *apiResponse
	hooks := 0
	api = authoringAbandonAPI(t, e, func(d *svcauth.Deps) {
		d.Store = authoringAbandonStore{Store: d.Store, beforeStageWorkflow: func() error {
			hooks++
			if hooks == 1 {
				inner = api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", "voided-race")
			}
			return nil
		}}
	})

	got := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", "voided-race").ok(t, http.StatusOK).JSON(t)

	require.Equal(t, 2, hooks, "the second request ran its whole abandon between the first one's checks and its claim")
	inner.ok(t, http.StatusOK)
	assert.Equal(t, true, got["artifact_voided"], "the loser answers the result the winner stored")
}

func TestAbandonRoute_StaleRecordVersion_AnswersTheConflictBeforeTheKeyIsClaimedOrTheEngineMoved(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review", "Ops/Next")
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", e.reviewer.UserID)}
	steps := &authoringAbandonSteps{StepActions: e.engine}
	api := authoringAbandonAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	rv := authoringAbandonRV(t, e)

	resp := api.do(e.id, http.MethodPost, authoringAbandonPath(e.tender, e.deliverable), authoringAbandonBody(rv-1), "Idempotency-Key", "stale-version")

	resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.EqualValues(t, rv, resp.JSON(t)["current_record_version"])
	assert.Zero(t, steps.forwards.Load(), "the workflow is not moved for a request that cannot abandon")
	assert.Zero(t, authoringAbandonCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'stale-version'`, e.id.TenantID))
	assert.Equal(t, "in_review", authoringAbandonState(t, e))
}

func TestAbandon_TakeoverOfAKeyWhileANodeOfTheDeliverableIsStillLive_ForcesTheWorkflowForward(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review", "Ops/Next")
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", e.reviewer.UserID)}
	steps := &authoringAbandonSteps{StepActions: e.engine}
	d := e.deps
	d.Steps = steps
	svc := svcauth.New(d)
	authoringAbandonExec(t, `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
		VALUES ($1, 'takeover-abandon', 'a', to_timestamp(0), now() + interval '1 day')`, e.id.TenantID)

	got, _, err := svc.Abandon(e.ctx, e.id, &write.Key{Value: "takeover-abandon", Fingerprint: "a"}, e.tender, e.deliverable, "Not needed.", e.recordVersion(t))

	require.NoError(t, err)
	assert.EqualValues(t, 1, steps.forwards.Load(), "the first holder may have died before the engine call, so the takeover sends it")
	assert.Equal(t, authoring.DeliverableAbandoned, got.State)
}
