//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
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
	var flaggedTraces []string
	flagRows, err := admin(t).Query(ctx, `SELECT COALESCE(trace_id, '') FROM evidence_log WHERE chain_key = $1 AND entry_type = $2`, tid, documents.EntryAddendumFlagged)
	require.NoError(t, err)
	for flagRows.Next() {
		var trace string
		require.NoError(t, flagRows.Scan(&trace))
		flaggedTraces = append(flaggedTraces, trace)
	}
	flagRows.Close()
	assert.Equal(t, []string{""}, flaggedTraces, "an extraction handler has no request, so the entry carries no trace id")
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

// reportedDependents answers whether Sections depend on a key version and keeps the field lists it is given.
type reportedDependents struct {
	depends          bool
	missing, present []string
}

func (d *reportedDependents) SectionsDependOn(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error) {
	return d.depends, nil
}

func (d *reportedDependents) KeyFieldsExtracted(_ context.Context, _, _ uuid.UUID, missing, present []string) error {
	d.missing, d.present = missing, present
	return nil
}

// unreadable answers every pinned profile with the refusal of a version the tenant has not got.
type unreadable struct{ fixedProfile }

func (unreadable) Pinned(context.Context, uuid.UUID, string) (profile.Profile, error) {
	return profile.Profile{}, errcode.New(errcode.ProfileVersionNotFound, "")
}

type completionEnv struct {
	*versionsEnv
	svc     *svcdoc.Completions
	tx      port.Transactor
	reader  fakeReader
	deps    *reportedDependents
	tender  uuid.UUID
	source  documents.Version
	pool    *pgcommon.Pool
	lcStore *pglc.Store
}

func newCompletionEnv(t *testing.T, f *armedFaults, profiles port.ProfileSource) *completionEnv {
	t.Helper()
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleLoop)
	lc, store := pglc.NewStore(pool), pgdoc.NewStore(pool)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"},
		"extraction_schemas":{"tender_kti":{"fields":[{"field_key":"bid_bond","group":"returnables"},{"field_key":"insurance","group":"returnables","gap_on_missing":true},{"field_key":"closing_date","group":"dates"}]}}}`))
	require.NoError(t, err)
	if profiles == nil {
		profiles = fixedProfile{prof}
	}
	reader := fakeReader{}
	deps := &reportedDependents{depends: true}
	c := f.ctrl
	tx := postgres.NewTransactor(pool)
	svc := svcdoc.NewCompletions(svcdoc.CompletionDeps{
		Tx:       faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(tx)),
		Tenders:  faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewLockGate(lc)),
		Dates:    faulty[portlc.KeyDates](f, "Dates", lifecyclemocks.NewMockKeyDates(c), portlc.KeyDates(svclc.NewDates(lc, postgres.NewOutbox()))),
		Keys:     faulty[portdoc.KeyStore](f, "Keys", documentsmocks.NewMockKeyStore(c), portdoc.KeyStore(store)),
		Reader:   faulty[portdoc.ExtractionReader](f, "Reader", documentsmocks.NewMockExtractionReader(c), portdoc.ExtractionReader(reader)),
		Profiles: faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), profiles),
		Crypto:   faulty[port.Encrypter](f, "Crypto", mocks.NewMockEncrypter(c), port.Encrypter(openCrypto{})),
		Evidence: faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		Outbox:   faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
		Metrics:  &countedMetrics{}, Log: nopLog{},
	}).WithDependents(faulty[portdoc.KeyDependents](f, "Dependents", documentsmocks.NewMockKeyDependents(c), portdoc.KeyDependents(deps)))
	tid := e.tender(t)
	insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
	return &completionEnv{versionsEnv: e, svc: svc, tx: tx, reader: reader, deps: deps, tender: tid,
		source: e.record(t, tid, "itt.pdf", []byte("invitation")), pool: pool, lcStore: lc}
}

func (x *completionEnv) completed(ref string) svcdoc.Completed {
	return svcdoc.Completed{TenderID: &x.tender, ArtefactID: "a1", ArtefactVersionID: ref, SchemaVersion: "7", TriggerVersionID: &x.source.ID,
		Recipients: json.RawMessage(`[{"kind":"department","id":"` + uuid.NewString() + `"}]`)}
}

// complete reads the extraction and applies it in one transaction, as the inbox handler does.
func (x *completionEnv) complete(ref string) error {
	e := x.completed(ref)
	p, err := x.svc.Prepare(context.Background(), x.id.TenantID, e)
	if err != nil {
		return err
	}
	return x.tx.RunInTenantTx(context.Background(), x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, p, e.Recipients) })
}

func (x *completionEnv) versions(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM kti_version WHERE tender_id = $1`, x.tender).Scan(&n))
	return n
}

func TestExtractionCompletionFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	x := newCompletionEnv(t, f, nil)
	x.reader["v1"] = extracted("2027-01-15T12:00:00Z", "2%")
	x.reader["v2"] = extracted("2027-01-22T12:00:00Z", "2%")

	failed := failEveryDependency(t, f, x.id.TenantID, func(int) error { return x.complete("v1") })
	for _, call := range []string{"Reader.ReadExtraction", "Profiles.Pinned", "Tx.RunInTenantTx", "Keys.LatestKey", "Crypto.Encrypt", "Tenders.Lock",
		"Keys.InsertKey", "Evidence.Append", "Dates.Extracted", "Dependents.KeyFieldsExtracted", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, 1, x.versions(t))
	assert.Equal(t, []string{"insurance"}, x.deps.missing, "a field with no supporting evidence that the profile marks raises a gap")
	assert.ElementsMatch(t, []string{"closing_date", "bid_bond"}, x.deps.present)

	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET kti_extraction_source_version_id = $2 WHERE id = $1`, x.tender, x.source.ID)
	require.NoError(t, err)
	failed = failEveryDependency(t, f, x.id.TenantID, func(int) error { return x.complete("v2") })
	assert.Contains(t, failed, "Crypto.Decrypt")
	assert.Contains(t, failed, "Dependents.SectionsDependOn")
	assert.Equal(t, 2, x.versions(t), "the run no failure recorded the second version")
}

func TestExtractionCompletionRefusals(t *testing.T) {
	f := newArmedFaults(t)
	x := newCompletionEnv(t, f, nil)
	ctx := context.Background()
	x.reader["v1"] = extracted("2027-01-15T12:00:00Z", "2%")
	x.reader["v2"] = extracted("2027-01-22T12:00:00Z", "2%")

	p, err := x.svc.Prepare(ctx, x.id.TenantID, svcdoc.Completed{ArtefactID: "a1", ArtefactVersionID: "v1"})
	require.NoError(t, err)
	assert.Nil(t, p, "an event that names no Tender is acknowledged")
	require.NoError(t, x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, nil, nil) }),
		"and applies nothing")

	unknown := x.completed("v1")
	missing := uuid.New()
	unknown.TenderID = &missing
	p, err = x.svc.Prepare(ctx, x.id.TenantID, unknown)
	require.NoError(t, err)
	require.NoError(t, x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, p, nil) }),
		"a completion for a Tender that is gone is acknowledged")
	assert.Zero(t, x.versions(t))

	// Another completion lands between the reads and the transaction.
	first, err := x.svc.Prepare(ctx, x.id.TenantID, x.completed("v1"))
	require.NoError(t, err)
	stale, err := x.svc.Prepare(ctx, x.id.TenantID, x.completed("v1"))
	require.NoError(t, err)
	require.NoError(t, x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, first, nil) }))
	err = x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, stale, nil) })
	require.Error(t, err, "a read made before the first version was recorded no longer fits")
	assert.Equal(t, 1, x.versions(t), "and records nothing")

	moving, err := x.svc.Prepare(ctx, x.id.TenantID, x.completed("v2"))
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE kti_version SET record_version = record_version + 1 WHERE tender_id = $1`, x.tender)
	require.NoError(t, err)
	err = x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, moving, nil) })
	require.Error(t, err, "a version changed since the read is not built on")
	assert.Equal(t, 1, x.versions(t))

	vanishing, err := x.svc.Prepare(ctx, x.id.TenantID, x.completed("v2"))
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `DELETE FROM kti_version WHERE tender_id = $1`, x.tender)
	require.NoError(t, err)
	err = x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error { return x.svc.Apply(ctx, vanishing, nil) })
	require.Error(t, err, "a version that disappeared since the read is not built on")
	assert.Zero(t, x.versions(t))

	gone := newCompletionEnv(t, f, unreadable{})
	gone.reader["v1"] = extracted("2027-01-15T12:00:00Z", "2%")
	_, err = gone.svc.Prepare(ctx, gone.id.TenantID, gone.completed("v1"))
	assert.ErrorIs(t, err, svcdoc.ErrUnreadableResult, "a profile version the tenant has not got makes the result unreadable")
}

func TestExtractedOfferValidityFollowsTheSubmissionDeadline(t *testing.T) {
	f := newArmedFaults(t)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date","offer_validity":"validity","clarification_deadline":"clarifications"}}`))
	require.NoError(t, err)
	x := newCompletionEnv(t, f, fixedProfile{prof})
	info := extracted("2027-01-15T12:00:00Z", "2%")
	info.Fields = append(info.Fields,
		documents.KeyField{Key: "validity", Outcome: documents.OutcomeFound, Extracts: []documents.Extract{{ID: "v", Text: "90 days"}}, Interpretation: map[string]any{"duration_days": float64(90)}},
		documents.KeyField{Key: "clarifications", Outcome: documents.OutcomeFound, Extracts: []documents.Extract{{ID: "q", Text: "by 2027-01-05"}}, Interpretation: map[string]any{"value": "2027-01-05"}})
	x.reader["v1"] = info
	require.NoError(t, x.complete("v1"))

	var submission, validUntil, clarification time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT submission_deadline, offer_valid_until, clarification_deadline FROM tender WHERE id = $1`,
		x.tender).Scan(&submission, &validUntil, &clarification))
	assert.True(t, submission.AddDate(0, 0, 90).Equal(validUntil), "a validity given in days runs from the submission deadline")
	assert.True(t, time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC).Equal(clarification))
}
