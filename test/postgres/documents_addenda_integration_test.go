//go:build integration

package postgres_test

import (
	"context"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const regimeProfile = `{"version":"7","taxonomy":{"document_roles":["drawings","specification"]},
	"classification_rules":{"regimes":[{"key":"public","expected_roles":["drawings","specification"]},{"key":"private","expected_roles":[]}],
	"structures":[{"key":"design_build"}]}}`

// fakeGeneric stands in for the generic Stage start: it inserts the Stage row a confirmation names and counts starts.
type fakeGeneric struct {
	t      *testing.T
	starts int
}

func (f *fakeGeneric) PlanGeneric(context.Context, identity.Identity, lifecycle.Tender, *uuid.UUID) (portlc.GenericPlan, error) {
	return portlc.GenericPlan{}, nil
}

func (f *fakeGeneric) InsertGeneric(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, _ portlc.GenericPlan) error {
	_, err := pglc.NewStore(tenantPool(f.t, postgres.RoleApp)).InsertStage(ctx, lifecycle.NewStage{
		ID: stageID, TenantID: id.TenantID, TenderID: tenderID, Type: lifecycle.StageGeneric, WorkflowID: uuid.New(),
		WorkflowVersionID: uuid.New(), AssigneeOverrides: []byte("{}"), StartedBy: id.UserID,
	})
	return err
}

func (f *fakeGeneric) Start(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) { f.starts++ }

type addendaEnv struct {
	*versionsEnv
	auth    *svcauth.Authoring
	addenda *svcdoc.Addenda
	generic *fakeGeneric
	tender  uuid.UUID
}

func newAddendaEnv(t *testing.T) *addendaEnv {
	t.Helper()
	e := newVersionsEnv(t)
	prof, err := profile.Parse([]byte(regimeProfile))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	store := pgauth.NewStore(pool)
	auth := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewGate(e.tenders), Profiles: fixedProfile{prof},
		Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	})
	docStore := pgdoc.NewStore(pool)
	generic := &fakeGeneric{t: t}
	addenda := svcdoc.NewAddenda(svclc.NewGate(e.tenders), docStore, docStore, docStore, generic,
		svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()), pgevidence.NewLog(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	e.docs.WithAuthoring(auth)
	e.vers.WithAuthoring(auth)
	e.tenders.WithClassification(fixedProfile{prof}, addenda, auth)
	return &addendaEnv{versionsEnv: e, auth: auth, addenda: addenda, generic: generic, tender: e.tender(t)}
}

func (e *addendaEnv) openGaps(t *testing.T, role string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE tender_id = $1 AND source = 'required_document'
		AND subject_key = $2 AND state <> 'closed'`, e.tender, role).Scan(&n))
	return n
}

// leaveReceived moves the Tender out of Received with the TenderMoved entry the flag reads (§7.1.7 step 6).
func (e *addendaEnv) leaveReceived(t *testing.T) {
	t.Helper()
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := pgevidence.NewLog().Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: e.id.TenantID, ChainKey: e.tender, OccurredAt: time.Now(), EntryType: lifecycle.EntryTenderMoved,
			Actor:   evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.id.UserID},
			Payload: map[string]any{"tender_id": e.tender, "from_state": "received", "to_state": "assessing", "cause": "acceptance"},
		})
		return err
	}))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, e.tender)
	require.NoError(t, err)
}

func TestRequiredDocumentCheckFollowsTheVersions(t *testing.T) {
	e := newAddendaEnv(t)
	_, err := e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{})
	assert.Equal(t, "CLASSIFICATION_EMPTY", codeName(t, err))
	unknown := "military"
	_, err = e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &unknown})
	assert.Equal(t, "PROFILE_CLASSIFICATION_UNKNOWN", codeName(t, err), "§7.1.7 step 2")
	public := "public"
	got, err := e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &public})
	require.NoError(t, err)
	assert.Equal(t, "public", *got.Regime)
	assert.Equal(t, 1, e.openGaps(t, "drawings"), "a Regime change runs the required-document check (§7.2.20 step 2)")
	assert.Equal(t, 1, e.openGaps(t, "specification"))
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderClassified")

	v := e.record(t, e.tender, "drawings.pdf", []byte("%PDF-1.7 drawings"))
	assert.Equal(t, 0, e.openGaps(t, "drawings"), "a recorded version of the role closes its gap (§7.2.20 step 5)")
	assert.Equal(t, 1, e.openGaps(t, "specification"), "and leaves the other open, raised once (§7.2.20 step 4)")

	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), e.tender, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	assert.Equal(t, 1, e.openGaps(t, "drawings"), "a deletion re-runs the check without the version (§7.2.5 step 6)")
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), e.tender, v.DocumentID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, e.openGaps(t, "drawings"), "a restore closes it again (§7.2.6)")
	var reExtracted int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE tender_id = $1 AND subject_key = 'drawings'
		AND resolution = 're_extracted'`, e.tender).Scan(&reExtracted))
	assert.Equal(t, 2, reExtracted)
}

func TestClassificationChangeFlagsTheLatestVersion(t *testing.T) {
	e := newAddendaEnv(t)
	early := e.record(t, e.tender, "early.pdf", []byte("%PDF-1.7 early"))
	public := "public"
	_, err := e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &public})
	require.NoError(t, err)
	assert.NotContains(t, entryTypes(t, e.tender), "AddendumFlagged", "a Tender in Received flags nothing (§7.1.7 step 6)")

	e.leaveReceived(t)
	late := e.record(t, e.tender, "late.pdf", []byte("%PDF-1.7 late"))
	_, err = e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &public})
	require.NoError(t, err)
	assert.NotContains(t, entryTypes(t, e.tender), "AddendumFlagged", "a confirmation changes nothing")
	private := "private"
	note := "The client re-issued the enquiry as a private tender."
	_, err = e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &private, Note: &note})
	require.NoError(t, err)
	assert.Equal(t, 1, count(entryTypes(t, e.tender), "AddendumFlagged"), "a correction after Received flags the latest version")
	var reasons []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT addendum_reasons FROM document_version WHERE id = $1`, late.ID).Scan(&reasons))
	assert.Equal(t, []string{"regime_or_structure_changed"}, reasons)
	var earlyReasons []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT COALESCE(addendum_reasons, '{}') FROM document_version WHERE id = $1`, early.ID).Scan(&earlyReasons))
	assert.Empty(t, earlyReasons, "a version received before the Tender left Received is not flagged")
}

func TestAddendumDecision(t *testing.T) {
	e := newAddendaEnv(t)
	dismissed := e.record(t, e.tender, "addendum1.pdf", []byte("%PDF-1.7 a1"))
	confirmed := e.record(t, e.tender, "addendum2.pdf", []byte("%PDF-1.7 a2"))
	plain := e.record(t, e.tender, "letter.pdf", []byte("%PDF-1.7 letter"))
	deadline := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['regime_or_structure_changed'] WHERE id = $1`, dismissed.ID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'] WHERE id = $1`, confirmed.ID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = $2 WHERE id = $1`, e.tender, deadline)
	require.NoError(t, err)
	decide := func(id identity.Identity, v uuid.UUID, doc uuid.UUID, material bool) (svcdoc.Decided, error) {
		d, _, err := e.addenda.Decide(e.ctx, id, e.key(), e.tender, doc, v, material, nil)
		return d, err
	}

	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
	_, err = decide(member, dismissed.ID, dismissed.DocumentID, false)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Tender Admin decides (§7.2.13 step 3)")
	_, err = decide(e.id, plain.ID, plain.DocumentID, false)
	assert.Equal(t, "ADDENDUM_NOT_PENDING", codeName(t, err), "§7.2.13 step 4")

	d, err := decide(e.id, dismissed.ID, dismissed.DocumentID, false)
	require.NoError(t, err)
	assert.False(t, *d.Version.AddendumMaterial, "a dismissal records material false and starts nothing (§7.2.13 step 5)")
	assert.Nil(t, d.StageID)
	_, err = decide(e.id, dismissed.ID, dismissed.DocumentID, true)
	assert.Equal(t, "ADDENDUM_ALREADY_DECIDED", codeName(t, err), "a decided assessment is never changed (§7.2.13 step 10)")

	c, err := decide(e.id, confirmed.ID, confirmed.DocumentID, true)
	require.NoError(t, err)
	require.NotNil(t, c.StageID, "a confirmation starts the generic Stage (§7.2.13 step 9)")
	assert.True(t, *c.Version.AddendumMaterial)
	assert.Equal(t, 1, e.generic.starts, "the start is sent after the commit")
	assert.Equal(t, 2, count(entryTypes(t, e.tender), "AddendumDecided"))
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDeadlineMoved", "a moved deadline is announced on confirmation (§7.2.13 step 9)")
	var stageOf uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT addendum_stage_id FROM document_version WHERE id = $1`, confirmed.ID).Scan(&stageOf))
	assert.Equal(t, *c.StageID, stageOf)
}

func TestSourceRemovedNotifiesTheCitingSections(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	got, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	removed := uuid.New()
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+removed.String()+`'::uuid] WHERE id = '`+got.Version.ID.String()+`'`)
	notice := removalNotice(t, e, e.svc, removed)
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.SourceRemoved(ctx, e.id, e.tender, removed, svcauth.SourceDeleted, notice)
	}))
	var section, cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'section_id', payload::jsonb -> 'data' ->> 'cause'
		FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderSectionSourceRemoved'`, e.tender.String()).Scan(&section, &cause))
	assert.Equal(t, scope.String(), section, "one notice per citing Section (§6.2.3.17)")
	assert.Equal(t, "deleted", cause)
}

type addendaFixture struct {
	*addendaEnv
	add       *svcdoc.Addenda
	confirmed documents.Version
	tx        port.Transactor
	docStore  *pgdoc.Store
}

// newAddendaFixture builds the Addenda service on dependencies that fail at the armed call, with one flagged version
// whose confirmation moves the deadline.
func newAddendaFixture(t *testing.T, f *armedFaults, wrap func(portdoc.AddendumStore) portdoc.AddendumStore) addendaFixture {
	t.Helper()
	e := newAddendaEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	docStore := pgdoc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	c := f.ctrl
	var addenda portdoc.AddendumStore = docStore
	if wrap != nil {
		addenda = wrap(docStore)
	}
	add := svcdoc.NewAddenda(
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		faulty[portdoc.Store](f, "Store", documentsmocks.NewMockStore(c), docStore),
		faulty[portdoc.AddendumStore](f, "Addenda", documentsmocks.NewMockAddendumStore(c), addenda),
		faulty[portdoc.KeyStore](f, "Keys", documentsmocks.NewMockKeyStore(c), portdoc.KeyStore(docStore)),
		faulty[portlc.GenericStages](f, "Stages", lifecyclemocks.NewMockGenericStages(c), portlc.GenericStages(e.generic)),
		faulty[portlc.KeyDates](f, "Dates", lifecyclemocks.NewMockKeyDates(c), portlc.KeyDates(svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()))),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		write.NewRunner(tx, pgidem.NewStore()))
	confirmed := e.record(t, e.tender, "addendum.pdf", []byte("%PDF-1.7 a2"))
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'] WHERE id = $1`, confirmed.ID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = now() + interval '30 days' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	return addendaFixture{addendaEnv: e, add: add, confirmed: confirmed, tx: tx, docStore: docStore}
}

func TestAddendumDecisionFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	x := newAddendaFixture(t, f, nil)
	// The read of the version after the commit is covered by its own run below.
	f.spare("Store.Get")
	failed := failEveryDependency(t, f, x.id.TenantID, func(attempt int) error {
		_, _, err := x.add.Decide(x.ctx, x.id, x.keyOf(attempt, "decide"), x.tender, x.confirmed.DocumentID, x.confirmed.ID, true, nil)
		return err
	})
	for _, call := range []string{"Tenders.Load", "Stages.PlanGeneric", "Tenders.Lock", "Stages.InsertGeneric", "Addenda.DecideAddendum", "Evidence.Append",
		"Dates.Confirmed"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, 1, x.generic.starts, "only the run no failure reached started the Stage")
	var material bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT addendum_material FROM document_version WHERE id = $1`, x.confirmed.ID).Scan(&material))
	assert.True(t, material)
}

func TestAddendumDecisionReadsTheVersionBeforeAndAfter(t *testing.T) {
	f := newArmedFaults(t)
	decide := func(t *testing.T) func() error {
		x := newAddendaFixture(t, f, nil)
		return func() error {
			_, _, err := x.add.Decide(x.ctx, x.id, x.keyOf(1, "decide"), x.tender, x.confirmed.DocumentID, x.confirmed.ID, true, nil)
			return err
		}
	}
	name, err := failCall(t, f, 2, 0, decide)
	assert.Equal(t, "Store.Get", name, "the second call reads the flagged version")
	assert.ErrorIs(t, err, f.err)
	name, err = failCall(t, f, 0, 1, decide)
	assert.Equal(t, "Store.Get", name, "the last call reads the decided version after the commit")
	assert.ErrorIs(t, err, f.err)
}

// decidedFirst records a decision of another person just before the one under test writes its own.
type decidedFirst struct {
	portdoc.AddendumStore
	by uuid.UUID
}

func (d decidedFirst) DecideAddendum(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, material bool, _ uuid.UUID, stageID *uuid.UUID) (documents.Version, error) {
	if _, err := d.AddendumStore.DecideAddendum(ctx, tenantID, tenderID, versionID, false, d.by, nil); err != nil {
		return documents.Version{}, err
	}
	return d.AddendumStore.DecideAddendum(ctx, tenantID, tenderID, versionID, material, d.by, stageID)
}

func TestAddendumDecisionReplayAndRaces(t *testing.T) {
	f := newArmedFaults(t)
	x := newAddendaFixture(t, f, func(s portdoc.AddendumStore) portdoc.AddendumStore {
		return decidedFirst{AddendumStore: s, by: uuid.New()}
	})
	v := x.confirmed

	_, _, err := x.add.Decide(x.ctx, x.id, x.keyOf(1, "race"), x.tender, v.DocumentID, v.ID, true, nil)
	assert.Equal(t, "ADDENDUM_ALREADY_DECIDED", codeName(t, err), "a decision another request recorded first is not overwritten (§7.2.13 step 10)")
	var stages int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM stage WHERE tender_id = $1`, x.tender).Scan(&stages))
	assert.Zero(t, stages, "and the Stage the refused confirmation inserted is rolled back")

	plain := newAddendaFixture(t, f, nil)
	key := plain.keyOf(1, "decide")
	first, _, err := plain.add.Decide(plain.ctx, plain.id, key, plain.tender, plain.confirmed.DocumentID, plain.confirmed.ID, true, nil)
	require.NoError(t, err)
	again, _, err := plain.add.Decide(plain.ctx, plain.id, key, plain.tender, plain.confirmed.DocumentID, plain.confirmed.ID, true, nil)
	require.NoError(t, err)
	require.NotNil(t, first.StageID)
	assert.Equal(t, first.StageID, again.StageID, "the same key answers the stored decision")
	assert.Equal(t, 1, plain.generic.starts, "a replay starts nothing")
	_, _, err = plain.add.Decide(plain.ctx, plain.id, &write.Key{Value: key.Value, Fingerprint: "another body"}, plain.tender,
		plain.confirmed.DocumentID, plain.confirmed.ID, true, nil)
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err), "a key used with another body is refused")
}

func TestLatestVersionFlagFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	x := newAddendaFixture(t, f, nil)
	x.leaveReceived(t)
	late := x.record(t, x.tender, "late.pdf", []byte("%PDF-1.7 late"))
	tender, err := svclc.NewGate(x.tenders).Load(x.ctx, x.id, x.tender, access.LevelView, false)
	require.NoError(t, err)

	failed := failEveryDependency(t, f, x.id.TenantID, func(int) error {
		return x.tx.RunInTx(x.ctx, func(ctx context.Context) error {
			return x.add.FlagLatest(ctx, x.id, tender, documents.ReasonRegimeChanged)
		})
	})
	for _, call := range []string{"Addenda.LatestSinceReceived", "Keys.FlagAddendum", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	var reasons []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT addendum_reasons FROM document_version WHERE id = $1`, late.ID).Scan(&reasons))
	assert.Equal(t, []string{"regime_or_structure_changed"}, reasons, "the run no failure flagged the latest version")
}
