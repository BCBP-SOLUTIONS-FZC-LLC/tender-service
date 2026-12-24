//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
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

	// A version recorded while no check runs leaves its gap open until a change of Regime reads the documents again.
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), e.tender, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	e.docs.WithAuthoring(nil)
	e.record(t, e.tender, "drawings-2.pdf", []byte("%PDF-1.7 drawings again"))
	require.Equal(t, 1, e.openGaps(t, "drawings"))
	resolved := len(lifecycleEvents(t, e.tender.String(), "TenderGapResolved"))
	private := "private"
	_, err = e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &private})
	require.NoError(t, err)
	assert.Equal(t, 0, e.openGaps(t, "drawings"))
	assert.Greater(t, len(lifecycleEvents(t, e.tender.String(), "TenderGapResolved")), resolved)

	// A gap already open for a role that is still missing is not raised twice.
	_, err = e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &public})
	require.NoError(t, err)
	var specification int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM gap WHERE tender_id = $1 AND subject_key = 'specification' AND state <> 'closed'`, e.tender).Scan(&specification))
	assert.Equal(t, 1, specification)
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

func TestAddendumConfirmationNamesTheMovedDeadlineRecipients(t *testing.T) {
	confirm := func(t *testing.T, acl func(actor uuid.UUID) *fakeACL, restrict bool) (*addendaEnv, uuid.UUID) {
		t.Helper()
		e := newAddendaEnv(t)
		e.tenders.WithGrantList(acl(e.id.UserID))
		department := workingDepartment(t, e.id.TenantID, e.tender)
		v := e.record(t, e.tender, "addendum.pdf", []byte("%PDF-1.7 a"))
		_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'] WHERE id = $1`, v.ID)
		require.NoError(t, err)
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = $2, restricted = $3 WHERE id = $1`,
			e.tender, time.Now().Add(30*24*time.Hour).UTC().Truncate(time.Second), restrict)
		require.NoError(t, err)
		_, _, err = e.addenda.Decide(e.ctx, e.id, e.key(), e.tender, v.DocumentID, v.ID, true, nil)
		require.NoError(t, err)
		return e, department
	}
	t.Run("an ordinary Tender names its working departments", func(t *testing.T) {
		e, department := confirm(t, func(uuid.UUID) *fakeACL { return &fakeACL{} }, false)
		assert.Equal(t, []string{"department:" + department.String()}, recipientsOf(t, e.tender, "TenderDeadlineMoved"))
	})
	t.Run("a restricted Tender names its grant holders but not the Tender Admin who confirmed", func(t *testing.T) {
		holder := uuid.New()
		e, _ := confirm(t, func(actor uuid.UUID) *fakeACL {
			return &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
				holder: {UserID: holder, Level: access.LevelView},
				actor:  {UserID: actor, Level: access.LevelApprove},
			}}
		}, true)
		assert.Equal(t, []string{"user:" + holder.String()}, recipientsOf(t, e.tender, "TenderDeadlineMoved"))
	})
	t.Run("a grant list that cannot be read names no one, and the confirmation commits", func(t *testing.T) {
		e, _ := confirm(t, func(uuid.UUID) *fakeACL { return &fakeACL{listErr: errors.New("tender ACL service down")} }, true)
		assert.Equal(t, []string{}, recipientsOf(t, e.tender, "TenderDeadlineMoved"))
	})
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
	lost := plain.id
	lost.Roles = nil
	_, _, err = plain.add.Decide(plain.ctx, lost, key, plain.tender, plain.confirmed.DocumentID, plain.confirmed.ID, true, nil)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "a caller who lost access does not get the stored decision")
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

// documentsAddendum is the decision route over the real generic-Stage planner: one tenant with an accepted Tender, and
// a generic workflow it binds.
type documentsAddendum struct {
	*addendaEnv
	plan *assignEnv
	api  *httpAPI
}

func newDocumentsAddendum(t *testing.T) *documentsAddendum {
	t.Helper()
	plan := newAssignEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage_workflow_binding SET stage_type = 'generic' WHERE workflow_id = $1`, plan.workflow)
	require.NoError(t, err)
	e := newAddendaEnv(t)
	e.id, e.ctx, e.tender = plan.id, plan.ctx, plan.tender
	x := &documentsAddendum{addendaEnv: e, plan: plan}
	x.api = x.routes(t, svclc.NewGate(plan.tenders), pgidem.NewStore())
	return x
}

func (x *documentsAddendum) routes(t *testing.T, gate portlc.TenderAccess, keys port.IdempotencyStore) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	add := svcdoc.NewAddenda(gate, store, store, store, x.plan.assign, svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()), pgevidence.NewLog(),
		write.NewRunner(postgres.NewTransactor(pool), keys))
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Addenda: add}))
}

func (x *documentsAddendum) flagged(t *testing.T, tender uuid.UUID, name string) documents.Version {
	t.Helper()
	v := x.record(t, tender, name, []byte("%PDF-1.7 "+name))
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['regime_or_structure_changed'] WHERE id = $1`, v.ID)
	require.NoError(t, err)
	return v
}

func (x *documentsAddendum) path(tender uuid.UUID, v documents.Version) string {
	return "/api/v1/tenders/" + tender.String() + "/documents/" + v.DocumentID.String() + "/versions/" + v.ID.String() + "/materiality"
}

func (x *documentsAddendum) stages(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM stage WHERE tender_id = $1`, x.tender).Scan(&n))
	return n
}

// untouched asserts a refused decision left no trace: the flag is still pending, no Stage exists and no decision is
// in the evidence log.
func (x *documentsAddendum) untouched(t *testing.T, v documents.Version) {
	t.Helper()
	var material *bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT addendum_material FROM document_version WHERE id = $1`, v.ID).Scan(&material))
	assert.Nil(t, material, "the flag is still pending")
	assert.Zero(t, x.stages(t), "no Stage was kept")
	assert.Zero(t, count(entryTypes(t, x.tender), "AddendumDecided"), "no decision was recorded")
}

type documentsAddendumGrants struct{ level access.Level }

func (g documentsAddendumGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: g.level}, nil
}

func (g documentsAddendumGrants) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, errors.New("a decision reads no batch of grants")
}

func documentsAddendumGate(t *testing.T, grants port.Grants) portlc.TenderAccess {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tenders := svclc.NewTenders(svclc.NewAccess(nil, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{})
	return svclc.NewGate(tenders)
}

// documentsKeys wraps the idempotency store with hooks a test sets; an unset hook does nothing.
type documentsKeys struct {
	port.IdempotencyStore
	lookup   func() error
	looked   func()
	claiming func()
	complete func()
}

func (k *documentsKeys) Lookup(ctx context.Context, tenantID uuid.UUID, key string) (*idempotency.Record, error) {
	if k.lookup != nil {
		if err := k.lookup(); err != nil {
			return nil, err
		}
	}
	rec, err := k.IdempotencyStore.Lookup(ctx, tenantID, key)
	if k.looked != nil {
		k.looked()
	}
	return rec, err
}

func (k *documentsKeys) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, leaseUntil *time.Time) (*idempotency.Record, error) {
	if k.claiming != nil {
		k.claiming()
	}
	return k.IdempotencyStore.Claim(ctx, tenantID, key, fingerprint, leaseUntil)
}

func (k *documentsKeys) Complete(ctx context.Context, tenantID uuid.UUID, key string, result idempotency.Result) error {
	if k.complete != nil {
		k.complete()
	}
	return k.IdempotencyStore.Complete(ctx, tenantID, key, result)
}

func TestAddendumDecisionRefusals(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		aim    func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string)
	}{
		{name: "a restricted Tender where the caller holds a view grant only", status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, x.tender)
				require.NoError(t, err)
				api := x.routes(t, documentsAddendumGate(t, documentsAddendumGrants{level: access.LevelView}), pgidem.NewStore())
				return api, x.id, x.path(x.tender, v)
			}},
		{name: "an unknown Tender", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				return x.api, x.id, x.path(uuid.New(), v)
			}},
		{name: "a Tender of another tenant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				other := x.id
				other.TenantID, other.UserID = uuid.New(), uuid.New()
				return x.api, other, x.path(x.tender, v)
			}},
		{name: "an unknown version", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				missing := v
				missing.ID = uuid.New()
				return x.api, x.id, x.path(x.tender, missing)
			}},
		{name: "a version of another tenant", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				y := newDocumentsAddendum(t)
				return x.api, x.id, x.path(x.tender, y.flagged(t, y.tender, "foreign.pdf"))
			}},
		{name: "a version of another document", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				other := x.flagged(t, x.tender, "other.pdf")
				return x.api, x.id, x.path(x.tender, documents.Version{ID: other.ID, DocumentID: v.DocumentID})
			}},
		{name: "a version of another Tender", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				return x.api, x.id, x.path(x.tender, x.flagged(t, x.versionsEnv.tender(t), "elsewhere.pdf"))
			}},
		{name: "a flagged version that was deleted", status: http.StatusConflict, code: "ADDENDUM_NOT_PENDING",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
					purge_due_at = now() + interval '1 day' WHERE id = $1`, v.ID)
				require.NoError(t, err)
				return x.api, x.id, x.path(x.tender, v)
			}},
		{name: "a closed Tender", status: http.StatusConflict, code: "TENDER_CLOSED",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				closeTender(t, x.tender)
				return x.api, x.id, x.path(x.tender, v)
			}},
		{name: "a Tender still in Received", status: http.StatusConflict, code: "TENDER_STATE_CONFLICT",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				asReplica(t, "UPDATE tender SET state = 'received' WHERE id = '"+x.tender.String()+"'")
				return x.api, x.id, x.path(x.tender, v)
			}},
		{name: "a tenant whose entitlements are not active", status: http.StatusForbidden, code: "TENANT_NOT_ACTIVE",
			aim: func(t *testing.T, x *documentsAddendum, v documents.Version) (*httpAPI, identity.Identity, string) {
				x.plan.inactive = true
				return x.api, x.id, x.path(x.tender, v)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newDocumentsAddendum(t)
			v := x.flagged(t, x.tender, "addendum.pdf")
			api, id, path := tc.aim(t, x, v)
			api.keyed(id, http.MethodPost, path, map[string]any{"material": true}).refused(t, tc.status, tc.code)
			x.untouched(t, v)
		})
	}
}

// unplannableGeneric cannot plan the generic Stage, as when the workflow or the domain profile cannot be read.
type unplannableGeneric struct {
	portlc.GenericStages
	err error
}

func (g unplannableGeneric) PlanGeneric(context.Context, identity.Identity, lifecycle.Tender, *uuid.UUID) (portlc.GenericPlan, error) {
	return portlc.GenericPlan{}, g.err
}

func TestAddendumConfirmationWhoseStageCannotBePlannedAnswersThePeerErrorAndClaimsNoKey(t *testing.T) {
	x := newDocumentsAddendum(t)
	v := x.flagged(t, x.tender, "addendum.pdf")
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	add := svcdoc.NewAddenda(svclc.NewGate(x.plan.tenders), store, store, store, unplannableGeneric{err: errcode.New(errcode.WorkflowEngineUnavailable, "")},
		svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()), pgevidence.NewLog(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	api := newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Addenda: add}))
	key := uuid.NewString()

	api.do(x.id, http.MethodPost, x.path(x.tender, v), map[string]any{"material": true}, "Idempotency-Key", key).
		refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")

	x.untouched(t, v)
	rows, _, _ := documentsKeyState(t, x.id.TenantID, key)
	assert.Zero(t, rows)
}

func TestAddendumDecisionDismissal(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, x *documentsAddendum)
		body    map[string]any
	}{
		{name: "a workflow_id on the request is ignored", body: map[string]any{"material": false, "workflow_id": uuid.NewString()}},
		{name: "a Tender on hold", body: map[string]any{"material": false}, prepare: func(t *testing.T, x *documentsAddendum) {
			asReplica(t, "UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = '"+x.tender.String()+"'")
		}},
		{name: "a closed Tender", body: map[string]any{"material": false}, prepare: func(t *testing.T, x *documentsAddendum) {
			closeTender(t, x.tender)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newDocumentsAddendum(t)
			v := x.flagged(t, x.tender, "addendum.pdf")
			if tc.prepare != nil {
				tc.prepare(t, x)
			}
			got := x.api.keyed(x.id, http.MethodPost, x.path(x.tender, v), tc.body).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, false, got["version"].(map[string]any)["addendum_material"], "the dismissal is recorded")
			assert.Nil(t, got["stage_id"])
			assert.Zero(t, x.stages(t), "a dismissal starts no Stage, whatever the Tender or the workflow_id")
			assert.Equal(t, 1, count(entryTypes(t, x.tender), "AddendumDecided"))
		})
	}
}

func TestAddendumDecisionSecondConfirmationStartsASecondGenericStage(t *testing.T) {
	x := newDocumentsAddendum(t)
	var ok error
	x.plan.engine.every = &ok
	first, second := x.flagged(t, x.tender, "first.pdf"), x.flagged(t, x.tender, "second.pdf")

	a := x.api.keyed(x.id, http.MethodPost, x.path(x.tender, first), map[string]any{"material": true}).ok(t, http.StatusOK).JSON(t)
	b := x.api.keyed(x.id, http.MethodPost, x.path(x.tender, second), map[string]any{"material": true}).ok(t, http.StatusOK).JSON(t)
	require.NotEmpty(t, a["stage_id"])
	require.NotEmpty(t, b["stage_id"])
	assert.NotEqual(t, a["stage_id"], b["stage_id"], "a live generic Stage does not block another")
	assert.Equal(t, 2, x.stages(t))
	for _, got := range []map[string]any{a, b} {
		row := readStage(t, uuid.MustParse(got["stage_id"].(string)))
		assert.Equal(t, "running", row.applied, "each Stage was started")
		assert.NotNil(t, row.instance)
	}
}

func TestAddendumDecisionEngineStartFailureAfterCommit(t *testing.T) {
	refused := error(&portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"})
	cases := []struct {
		name  string
		start *error
		check func(t *testing.T, id uuid.UUID)
	}{
		{name: "the engine is unreachable", check: func(t *testing.T, id uuid.UUID) {
			row := readStage(t, id)
			assert.NotEqual(t, "cancelled", row.state)
			assert.Nil(t, row.instance)
			assert.Equal(t, 1, row.attempts, "the failed attempt is counted")
			assert.False(t, row.parked)
			var later bool
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_next_attempt_at > now() FROM stage WHERE id = $1`, id).Scan(&later))
			assert.True(t, later, "the job retries the start later")
		}},
		{name: "the engine refuses the start", start: &refused, check: func(t *testing.T, id uuid.UUID) {
			row := readStage(t, id)
			assert.Equal(t, "cancelled", row.state, "a person's refused start ends the Stage (§7.1.20 step 15)")
			assert.Nil(t, row.instance)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newDocumentsAddendum(t)
			x.plan.engine.every = tc.start
			v := x.flagged(t, x.tender, "addendum.pdf")
			got := x.api.keyed(x.id, http.MethodPost, x.path(x.tender, v), map[string]any{"material": true}).ok(t, http.StatusOK).JSON(t)
			require.NotEmpty(t, got["stage_id"], "the decision is committed whatever the start did")
			assert.Equal(t, true, got["version"].(map[string]any)["addendum_material"])
			tc.check(t, uuid.MustParse(got["stage_id"].(string)))
		})
	}
}

func TestAddendumDecisionSameKeyAtOnceAnswersBothFromOneDecision(t *testing.T) {
	x := newDocumentsAddendum(t)
	v := x.flagged(t, x.tender, "addendum.pdf")
	watcher := admin(t)
	var lookups, claims atomic.Int32
	bothLooked, secondClaiming := make(chan struct{}), make(chan struct{})
	await := func(ch chan struct{}) {
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			t.Error("the other request did not reach its step")
		}
	}
	keys := &documentsKeys{IdempotencyStore: pgidem.NewStore()}
	keys.looked = func() {
		if lookups.Add(1) == 2 {
			close(bothLooked)
		}
		await(bothLooked)
	}
	keys.claiming = func() {
		if claims.Add(1) == 2 {
			close(secondClaiming)
		}
	}
	keys.complete = func() {
		await(secondClaiming)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var waiting int
			err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
				AND wait_event_type = 'Lock' AND query LIKE '%INSERT INTO idempotency_key%'`).Scan(&waiting)
			if err == nil && waiting > 0 {
				return
			}
			runtime.Gosched()
		}
		t.Error("the second request never waited on the key claim")
	}
	api := x.routes(t, svclc.NewGate(x.plan.tenders), keys)

	path, body, key := x.path(x.tender, v), map[string]any{"material": true}, uuid.NewString()
	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = api.do(x.id, http.MethodPost, path, body, "Idempotency-Key", key)
		}()
	}
	wg.Wait()
	first, second := answers[0].ok(t, http.StatusOK).JSON(t), answers[1].ok(t, http.StatusOK).JSON(t)
	require.NotEmpty(t, first["stage_id"])
	assert.Equal(t, first, second, "the second request replays the first answer")
	assert.Equal(t, int32(2), claims.Load(), "both requests claimed the key")
	assert.Equal(t, 1, x.stages(t))
	assert.Equal(t, 1, count(entryTypes(t, x.tender), "AddendumDecided"))
}

func TestAddendumDecisionKeyLookupFailure(t *testing.T) {
	x := newDocumentsAddendum(t)
	v := x.flagged(t, x.tender, "addendum.pdf")
	keys := &documentsKeys{IdempotencyStore: pgidem.NewStore(), lookup: func() error { return errors.New("the key table is unreachable") }}
	api := x.routes(t, svclc.NewGate(x.plan.tenders), keys)

	api.keyed(x.id, http.MethodPost, x.path(x.tender, v), map[string]any{"material": true}).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	x.untouched(t, v)
}
