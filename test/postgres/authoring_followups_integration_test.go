//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// dependentKeys reports every Key Tender Information version as one Sections were written against.
type dependentKeys struct{ *svcauth.Authoring }

func (dependentKeys) SectionsDependOn(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error) {
	return true, nil
}

func keyGapStates(t *testing.T, tender uuid.UUID, field string) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT state::text FROM gap WHERE tender_id = $1 AND source = 'key_information_field'
		AND subject_key = $2 ORDER BY created_at`, tender, field)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestExtractionRaisesAndClosesKeyFieldGaps(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleLoop)
	lc, store := pglc.NewStore(pool), pgdoc.NewStore(pool)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"},
		"extraction_schemas":{"tender_kti":{"fields":[{"field_key":"bid_bond","group":"returnables"},{"field_key":"closing_date","group":"dates"},
		{"field_key":"insurance","group":"returnables","gap_on_missing":true}]}}}`))
	require.NoError(t, err)
	found := extracted("2027-01-15T12:00:00Z", "3%")
	found.Fields[2] = documents.KeyField{Key: "insurance", Outcome: documents.OutcomeFound, Extracts: []documents.Extract{{ID: "i", Text: "CAR"}},
		Interpretation: map[string]any{"value": "CAR"}}
	reader := fakeReader{"v1": extracted("2027-01-15T12:00:00Z", "2%"), "v2": found, "v3": extracted("2027-01-15T12:00:00Z", "3%")}
	authStore := pgauth.NewStore(pool)
	auth := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: authStore, Reads: authStore, Tenders: svclc.NewLockGate(lc), Crypto: openCrypto{},
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	})
	svc := svcdoc.NewCompletions(svcdoc.CompletionDeps{
		Tx: postgres.NewTransactor(pool), Tenders: svclc.NewLockGate(lc), Dates: svclc.NewDates(lc, postgres.NewOutbox()), Keys: store,
		Reader: reader, Profiles: fixedProfile{prof}, Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Metrics: &unknownTypes{}, Log: nopLog{},
	}).WithDependents(dependentKeys{auth})
	inbox, err := postgres.NewInbox(pool, "llm_generation")
	require.NoError(t, err)
	d := consumer.NewDispatcher(consumer.Queue{Name: "llm-generation-tender-q", Consumer: "llm_generation", Handlers: consumer.CompletionHandlers(svc)},
		inbox, mocks.NewMockCache(gomock.NewController(t)), &mock.DLQPublisher{}, &unknownTypes{}, nopLog{})
	c := &mock.Consumer{}
	c.SetHandler(d.Handle)
	tid := e.tender(t)
	source := e.record(t, tid, "itt.pdf", []byte("invitation"))
	complete := func(ref string) {
		t.Helper()
		require.NoError(t, c.Inject(envelope(e.id.TenantID.String(), "ExtractionCompleted", map[string]any{
			"tender_id": tid, "artefact_id": "a1", "artefact_version_id": ref, "schema_version": "7", "trigger_document_version_id": source.ID,
			"recipients": []any{}, "generation_id": "g", "principal_id": "p", "evidence_tier": "SUPPORTED",
		})))
	}

	complete("v1")
	assert.Equal(t, []string{"open"}, keyGapStates(t, tid, "insurance"), "a field with no supporting evidence raises a gap (§7.2.14 step 10)")
	assert.Empty(t, keyGapStates(t, tid, "bid_bond"), "a field the profile does not mark gap_on_missing raises none")

	complete("v2")
	assert.Equal(t, []string{"closed"}, keyGapStates(t, tid, "insurance"), "a later extraction that finds the field closes the gap")
	var reasons []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT COALESCE(addendum_reasons, '{}') FROM document_version WHERE id = $1`,
		source.ID).Scan(&reasons))
	assert.Equal(t, []string{"key_field_changed"}, reasons, "a changed field that Sections depend on flags the trigger version (§7.2.13 step 1)")
	assert.Contains(t, entryTypes(t, tid), "AddendumFlagged")

	closeTender(t, tid)
	complete("v3")
	assert.Equal(t, []string{"closed"}, keyGapStates(t, tid, "insurance"), "a terminal Tender skips the gaps (§7.2.14 step 11)")
	var versions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM kti_version WHERE tender_id = $1`, tid).Scan(&versions))
	assert.Equal(t, 3, versions, "and still records the version")
}

func TestKeyTermsReportSupportedFields(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{}, openCrypto{}, pgevidence.NewLog())
	tid := e.tender(t)
	bond, insurance := "bid_bond", "insurance"
	gaps := []authoring.Gap{
		{ID: uuid.New(), Source: authoring.GapKeyInformationField, SubjectKey: &bond},
		{ID: uuid.New(), Source: authoring.GapKeyInformationField, SubjectKey: &insurance},
		{ID: uuid.New(), Source: authoring.GapRequiredDocument, SubjectKey: &bond},
	}
	none, err := keys.Present(e.ctx, e.id.TenantID, tid, gaps)
	require.NoError(t, err)
	assert.Empty(t, none, "a Tender with no Key Tender Information supports no field")
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	present, err := keys.Present(e.ctx, e.id.TenantID, tid, gaps)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{gaps[0].ID}, present, "only a key-information gap whose field has an outcome (§7.3.20 step 11)")
}

func TestMembershipRevokedLeavesRunRecipients(t *testing.T) {
	e := newAutomationEnv(t, nil)
	revoked, kept := uuid.New(), uuid.New()
	v, _, err := e.svc.StartRun(e.ctx, e.preparator, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, e.deliverable, svcauth.RunStart{
		Recipients: []authoring.Recipient{{Kind: "user", ID: revoked}, {Kind: "user", ID: kept}, {Kind: "department", ID: revoked}},
	})
	require.NoError(t, err)
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.MembershipRevoked(ctx, e.id.TenantID, revoked)
	}))
	r, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, []authoring.Recipient{{Kind: "user", ID: kept}, {Kind: "department", ID: revoked}}, r.Recipients,
		"the user leaves the recipients of every live run (§6.2.1.32)")
}

// grantsFor allows the users it holds and no one else.
type grantsFor map[uuid.UUID]bool

func (g grantsFor) Check(_ context.Context, _, _, userID uuid.UUID, _ bool) (access.Grant, error) {
	if g[userID] {
		return access.Grant{Level: access.LevelEdit}, nil
	}
	return access.Grant{}, nil
}

func (g grantsFor) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, nil
}

func TestGrantChecksAfterReassignAndRevoke(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	stage := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	allowed, lacking := uuid.New(), uuid.New()
	step := uuid.New()
	engine := &fakeEngine{steps: []portlc.Step{{ID: step, InstanceID: instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{lacking}}}}
	pool := tenantPool(t, postgres.RoleApp)
	checks := svclc.NewGrantChecks(postgres.NewTransactor(pool), pglc.NewStore(pool), grantsFor{allowed: true}, engine, postgres.NewOutbox())
	ctx := context.Background()

	require.NoError(t, checks.Reassigned(ctx, e.id.TenantID, tid, stage, step, lacking))
	assert.NotContains(t, outboxTypes(t, tid.String()), "TenderGrantRequired", "an ordinary Tender needs no grant check")
	_, err := admin(t).Exec(ctx, `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)
	require.NoError(t, checks.Reassigned(ctx, e.id.TenantID, tid, stage, step, allowed))
	assert.NotContains(t, outboxTypes(t, tid.String()), "TenderGrantRequired", "an assignee with a grant at the step's level")
	require.NoError(t, checks.Reassigned(ctx, e.id.TenantID, tid, stage, step, lacking))
	require.NoError(t, checks.MembershipRevoked(ctx, e.id.TenantID, lacking))
	rows, err := admin(t).Query(ctx, `SELECT payload::jsonb -> 'data' ->> 'reason' FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderGrantRequired' ORDER BY id`, tid.String())
	require.NoError(t, err)
	defer rows.Close()
	var reasons []string
	for rows.Next() {
		var r string
		require.NoError(t, rows.Scan(&r))
		reasons = append(reasons, r)
	}
	assert.ElementsMatch(t, []string{"reassigned_without_grant", "membership_revoked"}, reasons, "§6.2.1.30, §6.2.1.32")
}
