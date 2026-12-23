//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type ingestRow struct {
	State, Role, Source string
	Reindexed, Failures int
	Reason              *string
}

func ingestOf(t *testing.T, id uuid.UUID) ingestRow {
	t.Helper()
	var r ingestRow
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT ingest_state::text, document_role, role_source::text,
		role_reindexed_version, ingest_failure_count, quarantine_reason FROM document_version WHERE id = $1`, id).
		Scan(&r.State, &r.Role, &r.Source, &r.Reindexed, &r.Failures, &r.Reason))
	return r
}

func ingestEvents(t *testing.T, acl portlc.SystemGrantList) *svcdoc.IngestEvents {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	trigger := svclc.NewExtractionTrigger(lc, &fixedEntitlements{state: "active"}, 5*time.Minute)
	return svcdoc.NewIngestEvents(postgres.NewTransactor(pool), svclc.NewLockGate(lc), pgdoc.NewStore(pool), acl, pgevidence.NewLog(),
		postgres.NewOutbox(), trigger, &unknownTypes{}, nopLog{})
}

// ingestSender builds the llm_document consumer over the real services and a fake grant list, and returns a function
// that delivers one event to it.
func ingestSender(t *testing.T, e *versionsEnv, acl portlc.SystemGrantList) func(eventType string, data map[string]any) {
	t.Helper()
	return ingestSenderOver(t, e, ingestEvents(t, acl))
}

func ingestSenderOver(t *testing.T, e *versionsEnv, svc *svcdoc.IngestEvents) func(eventType string, data map[string]any) {
	t.Helper()
	inbox, err := postgres.NewInbox(tenantPool(t, postgres.RoleLoop), "llm_document")
	require.NoError(t, err)
	cache := mocks.NewMockCache(gomock.NewController(t))
	d := consumer.NewDispatcher(consumer.Queue{Name: "llm-document-tender-q", Consumer: "llm_document", Handlers: consumer.IngestHandlers(svc)},
		inbox, cache, &mock.DLQPublisher{}, &unknownTypes{}, nopLog{})
	c := &mock.Consumer{}
	c.SetHandler(d.Handle)
	return func(eventType string, data map[string]any) {
		t.Helper()
		require.NoError(t, c.Inject(envelope(e.id.TenantID.String(), eventType, data)))
	}
}

func TestIngestionEvents(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	send := ingestSender(t, e, &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}})

	tid := e.tender(t)
	slots, err := e.docs.UploadURLs(e.ctx, e.id, tid, []documents.Upload{upload("boq.xlsx", []byte("quantities"))}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), []byte("quantities"))
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tid, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.xlsx", []byte("quantities"))}})
	require.NoError(t, err)
	v := got[0]
	person := e.record(t, tid, "site.pdf", []byte("site plan"))
	collection := uuid.New()

	send("DocumentReceived", map[string]any{"document_version_id": v.ID, "collection_id": collection})
	var stored uuid.UUID
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT collection_id FROM tender WHERE id = $1`, tid).Scan(&stored))
	assert.Equal(t, collection, stored)

	send("DocumentClassificationProposed", map[string]any{"document_version_id": v.ID, "document_role": "drawings", "role_confidence": 0.8})
	r := ingestOf(t, v.ID)
	assert.Equal(t, ingestRow{State: "classified", Role: "drawings", Source: "proposal", Reindexed: 1}, r)
	send("DocumentClassificationProposed", map[string]any{"document_version_id": person.ID, "document_role": "unknown", "role_confidence": 0.9})
	assert.Equal(t, "drawings", ingestOf(t, person.ID).Role, "a role a person set stays")

	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 3})
	r = ingestOf(t, v.ID)
	assert.Equal(t, "indexed", r.State)
	assert.Equal(t, 3, r.Reindexed)
	assert.NotNil(t, extractionOf(t, tid).Due, "an indexed version on a live Tender asks for an extraction")

	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 5})
	r = ingestOf(t, v.ID)
	assert.Equal(t, "indexed", r.State, "an echo on an Indexed version moves no state")
	assert.Equal(t, 5, r.Reindexed, "an echo on an Indexed version raises the role number")
	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 2})
	assert.Equal(t, 5, ingestOf(t, v.ID).Reindexed, "the role number never goes back")
	var moves int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DocumentIngestMoved'`, tid).Scan(&moves))
	assert.Equal(t, 2, moves, "an echo writes no DocumentIngestMoved entry: only the move to classified and the move to indexed")

	send("DocumentQuarantined", map[string]any{"document_version_id": v.ID, "reason": "parse_failed", "stage": "parsing", "failure_count": 2})
	r = ingestOf(t, v.ID)
	assert.Equal(t, "quarantined", r.State)
	assert.Equal(t, 2, r.Failures)
	require.NotNil(t, r.Reason)
	assert.Equal(t, "parse_failed", *r.Reason)
	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 3})
	assert.Equal(t, "indexed", ingestOf(t, v.ID).State, "a retried re-index moves a quarantined version to Indexed")

	send("DocumentIndexed", map[string]any{"document_version_id": uuid.New(), "role_version": 1})
	send("DocumentPurged", map[string]any{"document_version_id": uuid.New()})
	send("DocumentSuperseded", map[string]any{"document_version_id": v.ID})

	assert.Equal(t, []string{"TenderDocumentClassified", "TenderDocumentIndexed", "TenderDocumentIndexed", "TenderDocumentIndexed", "TenderDocumentQuarantined", "TenderDocumentIndexed"},
		filter(outboxTypes(t, tid.String()), "TenderDocumentClassified", "TenderDocumentIndexed", "TenderDocumentQuarantined"))
	var recipients string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT payload->'data'->>'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDocumentIndexed' LIMIT 1`, tid.String()).Scan(&recipients))
	assert.NotEmpty(t, recipients)
}

// recipientsOf reads the recipients of the first event of the type on the Tender as "kind:id" strings.
func recipientsOf(t *testing.T, tender uuid.UUID, eventType string) []string {
	t.Helper()
	var raw []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->'data'->'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = $2 ORDER BY ordering_seq LIMIT 1`, tender.String(), eventType).Scan(&raw))
	var entries []struct{ Kind, ID string }
	require.NoError(t, json.Unmarshal(raw, &entries))
	out := []string{}
	for _, r := range entries {
		out = append(out, r.Kind+":"+r.ID)
	}
	return out
}

// workingDepartment makes a department work on the Tender through a Deliverable it owns.
func workingDepartment(t *testing.T, tenant, tender uuid.UUID) uuid.UUID {
	t.Helper()
	department := uuid.New()
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, native_file, owning_department_id) VALUES ($1, $2, $3, $4, 'bond', 'Bid bond', 'v7', 'not_generatable', true, $5)`,
		uuid.New(), tenant, tender, stage, department)
	require.NoError(t, err)
	return department
}

// beforeLock runs a hook before each Tender lock, as another writer that committed while the caller waited for it.
type beforeLock struct {
	portlc.TenderAccess
	hook func()
}

func (g beforeLock) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	g.hook()
	return g.TenderAccess.Lock(ctx, tenantID, tenderID)
}

func TestIngestionEventAfterALockWaitActsOnTheStateTheVersionThenHas(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	tid := e.tender(t)
	for _, c := range []struct {
		name, event, meanwhile, want string
		data                         map[string]any
		reindexed                    int
	}{
		{name: "indexed, classified meanwhile", event: "DocumentIndexed", meanwhile: "classified", want: "indexed",
			data: map[string]any{"role_version": 4}, reindexed: 4},
		{name: "indexed, indexed meanwhile", event: "DocumentIndexed", meanwhile: "indexed", want: "indexed",
			data: map[string]any{"role_version": 4}, reindexed: 4},
		{name: "quarantined, classified meanwhile", event: "DocumentQuarantined", meanwhile: "classified", want: "quarantined",
			data: map[string]any{"reason": "parse_failed", "stage": "parsing", "failure_count": 1}},
	} {
		v := e.record(t, tid, c.name+".pdf", []byte(c.name))
		locks, moved := 0, false
		gate := beforeLock{TenderAccess: svclc.NewLockGate(lc), hook: func() {
			// The first lock reads the audience before the event's own transaction, which takes the second.
			if locks++; locks != 2 {
				return
			}
			moved = true
			_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = $2::ingest_state WHERE id = $1`, v.ID, c.meanwhile)
			require.NoError(t, err)
		}}
		send := ingestSenderOver(t, e, svcdoc.NewIngestEvents(postgres.NewTransactor(pool), gate, pgdoc.NewStore(pool),
			&fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}, pgevidence.NewLog(), postgres.NewOutbox(),
			svclc.NewExtractionTrigger(lc, &fixedEntitlements{state: "active"}, 5*time.Minute), &unknownTypes{}, nopLog{}))
		c.data["document_version_id"] = v.ID

		send(c.event, c.data)

		require.True(t, moved, "%s: the other writer ran before the lock", c.name)
		r := ingestOf(t, v.ID)
		assert.Equal(t, c.want, r.State, c.name)
		if c.reindexed > 0 {
			assert.Equal(t, c.reindexed, r.Reindexed, c.name)
		}
		rows, err := admin(t).Query(context.Background(), `SELECT payload->>'from_state' FROM evidence_log
			WHERE chain_key = $1 AND entry_type = $2 AND payload->>'document_version_id' = $3`, tid, documents.EntryIngestMoved, v.ID.String())
		require.NoError(t, err)
		from, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		if c.meanwhile == c.want {
			assert.Empty(t, from, "%s: a version already in the state moves no further", c.name)
		} else {
			assert.Equal(t, []string{c.meanwhile}, from, "%s: the entry names the state the version had under the lock", c.name)
		}
	}
}

func TestIngestionEventsOnARestrictedTenderNameOnlyGrantHolders(t *testing.T) {
	e := newVersionsEnv(t)
	holder, viewer, expired, none := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	past := time.Now().Add(-time.Hour)
	acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
		holder:  {UserID: holder, Level: access.LevelEdit},
		viewer:  {UserID: viewer, Level: access.LevelView},
		expired: {UserID: expired, Level: access.LevelEdit, ExpiresAt: &past},
		none:    {UserID: none, Level: access.LevelNone},
	}}
	send := ingestSender(t, e, acl)
	tid := e.tender(t)
	workingDepartment(t, e.id.TenantID, tid)
	v := e.record(t, tid, "boq.xlsx", []byte("quantities"))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)

	send("DocumentQuarantined", map[string]any{"document_version_id": v.ID, "reason": "parse_failed", "stage": "parsing", "failure_count": 1})
	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 1})

	want := []string{"user:" + holder.String(), "user:" + viewer.String()}
	assert.ElementsMatch(t, want, recipientsOf(t, tid, "TenderDocumentQuarantined"), "a restricted Tender names the users with a live grant, no department (§6.2.2.7)")
	assert.ElementsMatch(t, want, recipientsOf(t, tid, "TenderDocumentIndexed"), "§6.2.2.8")
	listers, systemLists := acl.personListers()
	assert.Empty(t, listers, "no person acts on a document event")
	assert.Equal(t, 2, systemLists, "each event reads the grant list on the internal route as the system caller")
}

func TestRoleProposalRunsTheRequiredDocumentCheck(t *testing.T) {
	e := newAddendaEnv(t)
	public := "public"
	_, err := e.tenders.Classify(e.ctx, e.id, e.tender, svclc.Classification{Regime: &public})
	require.NoError(t, err)
	body := []byte("%PDF-1.7 sheet")
	slots, err := e.docs.UploadURLs(e.ctx, e.id, e.tender, []documents.Upload{upload("sheet.pdf", body)}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), body)
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), e.tender, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("sheet.pdf", body)}})
	require.NoError(t, err)
	require.Equal(t, 1, e.openGaps(t, "drawings"), "the claimed role unknown leaves the gap open")

	svc := ingestEvents(t, lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t))).WithAuthoring(e.auth)
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleLoop))
	propose := func(role string) {
		t.Helper()
		in, err := svc.PrepareProposed(context.Background(), e.id.TenantID, got[0].ID, role)
		require.NoError(t, err)
		require.NoError(t, tx.RunInTenantTx(context.Background(), e.id.TenantID, func(ctx context.Context) error {
			return svc.Proposed(ctx, e.id.TenantID, got[0].ID, role, 0.8, in)
		}))
	}
	propose("drawings")
	assert.Equal(t, 0, e.openGaps(t, "drawings"), "a proposed role closes its required-document gap (§7.2.20 steps 2 and 5)")
	assert.Equal(t, 1, e.openGaps(t, "specification"))
	var actor string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT actor_kind::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GapClosed'`, e.tender).Scan(&actor))
	assert.Equal(t, "system", actor, "ingestion's consumer closes it, no person")

	propose("specification")
	assert.Equal(t, 1, e.openGaps(t, "drawings"), "a later proposal that moves the role away raises the gap again")
	assert.Equal(t, 0, e.openGaps(t, "specification"))
}

func TestRoleProposalRunsTheStageTriggerCheckAfterTheCommit(t *testing.T) {
	e := newVersionsEnv(t)
	send := ingestSenderOver(t, e, ingestEvents(t, lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t))).WithStageTriggers(stageTriggers(t)))
	tid := e.tender(t)
	startedTender(t, tid)
	body := []byte("%PDF-1.7 sheet")
	slots, err := e.docs.UploadURLs(e.ctx, e.id, tid, []documents.Upload{upload("sheet.pdf", body)}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), body)
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tid, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("sheet.pdf", body)}})
	require.NoError(t, err)
	v := got[0]

	send("DocumentClassificationProposed", map[string]any{"document_version_id": v.ID, "document_role": "addendum", "role_confidence": 0.7})
	assert.Empty(t, triggerNotices(t, tid), "a role no stage type names tells no one")
	send("DocumentClassificationProposed", map[string]any{"document_version_id": v.ID, "document_role": "drawings", "role_confidence": 0.9})
	assert.Equal(t, []triggerNotice{{"bid_no_bid", "document_role", v.ID.String()}, {"bid_preparation", "document_role", v.ID.String()}},
		triggerNotices(t, tid), "a proposed role that a stage type names as its trigger tells the Tender Admin (§7.2.12)")
	send("DocumentClassificationProposed", map[string]any{"document_version_id": uuid.New(), "document_role": "drawings", "role_confidence": 0.9})
	assert.Len(t, triggerNotices(t, tid), 2, "a proposal for an unknown version checks nothing")
}

func TestIngestionEventOnATenderRestrictedSinceTheAudienceWasReadNamesNoOne(t *testing.T) {
	e := newVersionsEnv(t)
	svc := ingestEvents(t, lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t)))
	tid := e.tender(t)
	workingDepartment(t, e.id.TenantID, tid)
	v := e.record(t, tid, "boq.xlsx", []byte("quantities"))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)

	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleLoop))
	require.NoError(t, tx.RunInTenantTx(context.Background(), e.id.TenantID, func(ctx context.Context) error {
		return svc.Indexed(ctx, e.id.TenantID, v.ID, 1, false, nil)
	}))
	assert.Empty(t, recipientsOf(t, tid, "TenderDocumentIndexed"), "an audience read before the restriction names no one on the restricted Tender")
}

func TestIngestionEventsOnAnOrdinaryTenderNameTheOwnerAndTheWorkingDepartments(t *testing.T) {
	e := newVersionsEnv(t)
	send := ingestSender(t, e, lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t)))
	tid := e.tender(t)
	owner := uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET bd_owner_user_id = $2 WHERE id = $1`, tid, owner)
	require.NoError(t, err)
	department := workingDepartment(t, e.id.TenantID, tid)
	v := e.record(t, tid, "boq.xlsx", []byte("quantities"))

	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 1})

	got := recipientsOf(t, tid, "TenderDocumentIndexed")
	assert.Contains(t, got, "user:"+owner.String(), "the business-development owner is named")
	assert.Contains(t, got, "department:"+department.String(), "and the working departments; the grant list mock fails the test if it is read")
}

func TestIngestionEventsOnAnOrdinaryTenderNameTheSharedDepartments(t *testing.T) {
	e := newVersionsEnv(t)
	send := ingestSender(t, e, lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t)))
	tid := e.tender(t)
	working := workingDepartment(t, e.id.TenantID, tid)
	shared := uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = $2 WHERE id = $1`, tid, []uuid.UUID{shared, working})
	require.NoError(t, err)
	v := e.record(t, tid, "boq.xlsx", []byte("quantities"))

	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 1})

	got := recipientsOf(t, tid, "TenderDocumentIndexed")
	assert.Contains(t, got, "department:"+shared.String(), "a department that holds a share is named")
	assert.Equal(t, 1, occurrences(got, "department:"+working.String()), "a department that works and holds a share is named once")
}

// claimed records a file with no chosen role, so that its role is a claim from the file name.
func claimed(t *testing.T, e *versionsEnv, tender uuid.UUID, name string, content []byte) documents.Version {
	t.Helper()
	slots, err := e.docs.UploadURLs(e.ctx, e.id, tender, []documents.Upload{upload(name, content)}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), content)
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tender, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload(name, content)}})
	require.NoError(t, err)
	return got[0]
}

// entriesOfVersion counts the evidence entries of the type that name the version.
func entriesOfVersion(t *testing.T, tender uuid.UUID, entryType string, version uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log
		WHERE chain_key = $1 AND entry_type = $2 AND payload->>'document_version_id' = $3`, tender, entryType, version.String()).Scan(&n))
	return n
}

func TestRoleProposalMovesTheVersionToClassifiedWithAnEntry(t *testing.T) {
	e := newVersionsEnv(t)
	send := ingestSender(t, e, lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t)))
	tid := e.tender(t)
	changed := claimed(t, e, tid, "boq.xlsx", []byte("quantities"))
	same := claimed(t, e, tid, "boq-2.xlsx", []byte("more quantities"))

	send("DocumentClassificationProposed", map[string]any{"document_version_id": changed.ID, "document_role": "drawings", "role_confidence": 0.8})
	send("DocumentClassificationProposed", map[string]any{"document_version_id": same.ID, "document_role": "bill_of_quantities", "role_confidence": 0.8})

	for _, v := range []documents.Version{changed, same} {
		assert.Equal(t, "classified", ingestOf(t, v.ID).State)
		assert.Equal(t, 1, entriesOfVersion(t, tid, documents.EntryIngestMoved, v.ID), "the move is recorded once")
	}
	assert.Equal(t, 1, entriesOfVersion(t, tid, documents.EntryRoleChanged, changed.ID))
	assert.Zero(t, entriesOfVersion(t, tid, documents.EntryRoleChanged, same.ID), "a proposal that keeps the role records no role change")
	var from, to string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'from_state', payload->>'to_state' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = $2 AND payload->>'document_version_id' = $3`, tid, documents.EntryIngestMoved, changed.ID.String()).Scan(&from, &to))
	assert.Equal(t, []string{"received", "classified"}, []string{from, to})
}

// refusedClassification answers that the move table has no move from Received to Classified.
type refusedClassification struct{ portdoc.IngestStore }

func (refusedClassification) IngestMoveAllowed(context.Context, documents.IngestState, documents.IngestState) (bool, error) {
	return false, nil
}

func TestRoleProposalKeepsTheStateTheMoveTableRefuses(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	svc := svcdoc.NewIngestEvents(postgres.NewTransactor(pool), svclc.NewLockGate(lc), refusedClassification{pgdoc.NewStore(pool)},
		lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t)), pgevidence.NewLog(), postgres.NewOutbox(), nil, &unknownTypes{}, nopLog{})
	tid := e.tender(t)
	v := claimed(t, e, tid, "boq.xlsx", []byte("quantities"))

	require.NoError(t, postgres.NewTransactor(pool).RunInTenantTx(context.Background(), e.id.TenantID, func(ctx context.Context) error {
		return svc.Proposed(ctx, e.id.TenantID, v.ID, "drawings", 0.8, profile.RequiredDocumentsInput{})
	}))

	r := ingestOf(t, v.ID)
	assert.Equal(t, ingestRow{State: "received", Role: "drawings", Source: "proposal", Reindexed: 1}, r, "the role is proposed and the state stays")
	assert.Zero(t, entriesOfVersion(t, tid, documents.EntryIngestMoved, v.ID))
}

func filter(all []string, keep ...string) []string {
	var out []string
	for _, s := range all {
		for _, k := range keep {
			if s == k {
				out = append(out, s)
			}
		}
	}
	return out
}

func TestIngestionEventsFailWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	c := f.ctrl
	holder := uuid.New()
	acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{holder: {UserID: holder, Level: access.LevelView}}}
	svc := svcdoc.NewIngestEvents(
		faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(tx)),
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewLockGate(lc)),
		faulty[portdoc.IngestStore](f, "Store", documentsmocks.NewMockIngestStore(c), portdoc.IngestStore(pgdoc.NewStore(pool))),
		faulty[portlc.SystemGrantList](f, "Grants", lifecyclemocks.NewMockSystemGrantList(c), portlc.SystemGrantList(acl)),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
		faulty[portlc.ExtractionTrigger](f, "Extractions", lifecyclemocks.NewMockExtractionTrigger(c), portlc.ExtractionTrigger(allowingExtractions{})),
		&countedMetrics{}, nopLog{})
	svc.WithAuthoring(faulty[portdoc.AuthoringHooks](f, "Hooks", documentsmocks.NewMockAuthoringHooks(c), portdoc.AuthoringHooks(permissiveHooks{})))
	tid := e.tender(t)
	slots, err := e.docs.UploadURLs(e.ctx, e.id, tid, []documents.Upload{upload("boq.xlsx", []byte("quantities"))}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), []byte("quantities"))
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tid, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.xlsx", []byte("quantities"))}})
	require.NoError(t, err)
	v := got[0]
	inTx := func(fn func(ctx context.Context) error) error {
		return tx.RunInTenantTx(context.Background(), e.id.TenantID, fn)
	}
	collection := uuid.New()

	failed := failEveryDependency(t, f, e.id.TenantID, func(int) error {
		return inTx(func(ctx context.Context) error { return svc.Received(ctx, e.id.TenantID, v.ID, collection) })
	})
	for _, call := range []string{"Store.Get", "Tenders.SetCollection"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		return inTx(func(ctx context.Context) error {
			return svc.Proposed(ctx, e.id.TenantID, v.ID, "drawings", 0.8, profile.RequiredDocumentsInput{})
		})
	})
	for _, call := range []string{"Tenders.Lock", "Store.SetRoleByProposal", "Evidence.Append", "Outbox.Enqueue", "Hooks.CheckRequiredDocuments"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		return inTx(func(ctx context.Context) error { return svc.Indexed(ctx, e.id.TenantID, v.ID, 3, true, nil) })
	})
	for _, call := range []string{"Store.IngestMoveAllowed", "Store.MoveIngest", "Evidence.Append", "Store.RaiseRoleReindexed", "Tenders.WorkingDepartments",
		"Outbox.Enqueue", "Extractions.Ask"} {
		assert.Contains(t, failed, call)
	}
	reason, stage := "parse_failed", "parsing"
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		return inTx(func(ctx context.Context) error {
			return svc.Quarantined(ctx, e.id.TenantID, v.ID, &reason, &stage, 2, nil)
		})
	})
	assert.Contains(t, failed, "Store.MoveIngest")
	r := ingestOf(t, v.ID)
	assert.Equal(t, "quarantined", r.State, "the runs no failure reached moved the version through each state")
	assert.Equal(t, 3, r.Reindexed)
	assert.True(t, svc.AllowExtraction(context.Background(), e.id.TenantID))

	restricted := e.tender(t)
	rv := e.record(t, restricted, "site.pdf", []byte("site plan"))
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, restricted)
	require.NoError(t, err)
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		users, err := svc.Audience(context.Background(), e.id.TenantID, rv.ID)
		if err == nil {
			assert.Equal(t, []uuid.UUID{holder}, users)
		}
		return err
	})
	for _, call := range []string{"Tx.RunInTenantTx", "Tenders.Lock", "Grants.SystemGrants"} {
		assert.Contains(t, failed, call)
	}
}

// pagedACL answers a grant list one grant per page and records the offsets it was asked for.
type pagedACL struct {
	pages   [][]lifecycle.AccessGrant
	offsets []int
}

func (p *pagedACL) SystemGrants(_ context.Context, _, _ uuid.UUID, _, offset int) ([]lifecycle.AccessGrant, bool, error) {
	p.offsets = append(p.offsets, offset)
	i := len(p.offsets) - 1
	return p.pages[i], i < len(p.pages)-1, nil
}

func TestAudienceReadsEveryPageOfTheGrantList(t *testing.T) {
	e := newVersionsEnv(t)
	first, second := uuid.New(), uuid.New()
	acl := &pagedACL{pages: [][]lifecycle.AccessGrant{{{UserID: first, Level: access.LevelView}}, {{UserID: second, Level: access.LevelEdit}}}}
	svc := ingestEvents(t, acl)
	tid := e.tender(t)
	v := e.record(t, tid, "site.pdf", []byte("site plan"))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)

	users, err := svc.Audience(context.Background(), e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{first, second}, users)
	assert.Equal(t, []int{0, 500}, acl.offsets, "the next page starts after the page size")

	users, err = svc.Audience(context.Background(), e.id.TenantID, uuid.New())
	require.NoError(t, err, "an event for an unknown version has no audience and is not an error here")
	assert.Empty(t, users)
}
