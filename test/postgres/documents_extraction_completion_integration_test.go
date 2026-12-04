//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// fakeReader answers each artefact version with the extraction stored for it.
type fakeReader map[string]documents.KeyInformation

func (f fakeReader) ReadExtraction(_ context.Context, _ uuid.UUID, _, versionID string) (documents.KeyInformation, error) {
	return f[versionID], nil
}

func extracted(deadline string, bond string) documents.KeyInformation {
	return documents.KeyInformation{EvidenceGrade: "SUPPORTED", Fields: []documents.KeyField{
		{Key: "closing_date", Outcome: documents.OutcomeFound, Extracts: []documents.Extract{{ID: "c", Text: deadline}},
			Interpretation: map[string]any{"value": deadline}},
		{Key: "bid_bond", Outcome: documents.OutcomeFound, Extracts: []documents.Extract{{ID: "b", Text: bond}},
			Interpretation: map[string]any{"value": bond}},
		{Key: "insurance", Outcome: documents.OutcomeNoSupport, Extracts: []documents.Extract{}},
	}}
}

func TestExtractionCompletion(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleLoop)
	lc, store := pglc.NewStore(pool), pgdoc.NewStore(pool)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"},
		"extraction_schemas":{"tender_kti":{"fields":[{"field_key":"bid_bond","group":"returnables"},{"field_key":"closing_date","group":"dates"}]}}}`))
	require.NoError(t, err)
	reader := fakeReader{
		"v1": extracted("2027-01-15T12:00:00Z", "2%"),
		"v2": extracted("2027-01-22T12:00:00Z", "2%"),
	}
	svc := svcdoc.NewCompletions(svcdoc.CompletionDeps{
		Tx: postgres.NewTransactor(pool), Tenders: svclc.NewLockGate(lc), Dates: svclc.NewDates(lc, postgres.NewOutbox()), Keys: store,
		Reader: reader, Profiles: fixedProfile{prof}, Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Metrics: &unknownTypes{}, Log: nopLog{},
	})
	inbox, err := postgres.NewInbox(pool, "llm_generation")
	require.NoError(t, err)
	d := consumer.NewDispatcher(consumer.Queue{Name: "llm-generation-tender-q", Consumer: "llm_generation", Handlers: consumer.CompletionHandlers(svc)},
		inbox, mocks.NewMockCache(gomock.NewController(t)), &mock.DLQPublisher{}, &unknownTypes{}, nopLog{})
	c := &mock.Consumer{}
	c.SetHandler(d.Handle)

	tid := e.tender(t)
	stage := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
	source := e.record(t, tid, "itt.pdf", []byte("invitation"))
	recipients := []map[string]string{{"kind": "department", "id": uuid.NewString()}}
	complete := func(versionRef string) {
		t.Helper()
		env := envelope(e.id.TenantID.String(), "ExtractionCompleted", map[string]any{
			"tender_id": tid, "artefact_id": "a1", "artefact_version_id": versionRef, "schema_version": "7",
			"trigger_document_version_id": source.ID, "recipients": recipients, "generation_id": "g", "principal_id": "p", "evidence_tier": "SUPPORTED",
		})
		require.NoError(t, c.Inject(env))
	}

	complete("v1")
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewLockGate(lc), svclc.NewDates(lc, postgres.NewOutbox()), store,
		fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	view, err := keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{})
	require.NoError(t, err)
	assert.Equal(t, 1, view.Version.VersionNo)
	bond, _ := view.Info.Field("bid_bond")
	assert.Equal(t, documents.ReturnablesGroup, bond.Group, "the group comes from the profile's extraction schema")
	var deadline, base time.Time
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT submission_deadline FROM tender WHERE id = $1`, tid).Scan(&deadline))
	assert.True(t, time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC).Equal(deadline))
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT base_date FROM stage WHERE id = $1`, stage).Scan(&base))
	assert.True(t, deadline.Equal(base), "a first deadline sets the base date of the live Stages without one")

	_, err = keys.Change(e.ctx, e.id, tid, "bid_bond", svcdoc.KeyChange{VersionNo: 1, Change: documents.FieldChange{Kind: documents.ChangeConfirm}})
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE tender SET kti_extraction_source_version_id = $2 WHERE id = $1`, tid, source.ID)
	require.NoError(t, err)

	complete("v2")
	complete("v2")
	view, err = keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{})
	require.NoError(t, err)
	assert.Equal(t, 2, view.Version.VersionNo, "a repeated completion records one version")
	bond, _ = view.Info.Field("bid_bond")
	assert.Equal(t, documents.Verified, bond.Verification, "an unchanged extract keeps its verification")
	closing, _ := view.Info.Field("closing_date")
	assert.Equal(t, documents.Unverified, closing.Verification)

	var reasons []string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT addendum_reasons::text[] FROM document_version WHERE id = $1`, source.ID).Scan(&reasons))
	assert.Equal(t, []string{"deadline_moved"}, reasons, "a moved deadline flags the extraction's source version")
	types := filter(outboxTypes(t, tid.String()), "TenderKeyInformationExtracted", "TenderKeyInformationReExtracted", "TenderDeadlineMoved", "TenderDetailsChanged")
	assert.Equal(t, []string{"TenderDetailsChanged", "TenderKeyInformationExtracted", "TenderDetailsChanged", "TenderKeyInformationReExtracted"}, types,
		"each new deadline changes the reported details, and an extracted deadline announces no deadline move")
	var echoed string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT payload->'data'->>'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderKeyInformationReExtracted'`, tid.String()).Scan(&echoed))
	want, _ := json.Marshal(recipients)
	assert.JSONEq(t, string(want), echoed, "the recipients of the generation event are echoed")
	assert.Equal(t, []string{documents.EntryKeyExtracted, documents.EntryKeyExtracted}, filter(entryTypes(t, tid), documents.EntryKeyExtracted))
}
