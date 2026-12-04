//go:build integration

package postgres_test

import (
	"context"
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

func TestIngestionEvents(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	trigger := svclc.NewExtractionTrigger(lc, &fixedEntitlements{state: "active"}, 5*time.Minute)
	svc := svcdoc.NewIngestEvents(svclc.NewLockGate(lc), pgdoc.NewStore(pool), pgevidence.NewLog(), postgres.NewOutbox(), trigger,
		&unknownTypes{}, nopLog{})
	inbox, err := postgres.NewInbox(pool, "llm_document")
	require.NoError(t, err)
	cache := mocks.NewMockCache(gomock.NewController(t))
	d := consumer.NewDispatcher(consumer.Queue{Name: "llm-document-tender-q", Consumer: "llm_document", Handlers: consumer.IngestHandlers(svc)},
		inbox, cache, &mock.DLQPublisher{}, &unknownTypes{}, nopLog{})
	c := &mock.Consumer{}
	c.SetHandler(d.Handle)
	send := func(eventType string, data map[string]any) {
		t.Helper()
		require.NoError(t, c.Inject(envelope(e.id.TenantID.String(), eventType, data)))
	}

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

	send("DocumentIndexed", map[string]any{"document_version_id": v.ID, "role_version": 2})
	assert.Equal(t, 3, ingestOf(t, v.ID).Reindexed, "a move the table refuses changes nothing, and the role number never goes back")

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

	assert.Equal(t, []string{"TenderDocumentClassified", "TenderDocumentIndexed", "TenderDocumentQuarantined", "TenderDocumentIndexed"},
		filter(outboxTypes(t, tid.String()), "TenderDocumentClassified", "TenderDocumentIndexed", "TenderDocumentQuarantined"))
	var recipients string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT payload->'data'->>'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDocumentIndexed' LIMIT 1`, tid.String()).Scan(&recipients))
	assert.NotEmpty(t, recipients)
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
	svc := svcdoc.NewIngestEvents(
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewLockGate(lc)),
		faulty[portdoc.IngestStore](f, "Store", documentsmocks.NewMockIngestStore(c), portdoc.IngestStore(pgdoc.NewStore(pool))),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
		faulty[portlc.ExtractionTrigger](f, "Extractions", lifecyclemocks.NewMockExtractionTrigger(c), portlc.ExtractionTrigger(allowingExtractions{})),
		&countedMetrics{}, nopLog{})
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
		return inTx(func(ctx context.Context) error { return svc.Proposed(ctx, e.id.TenantID, v.ID, "drawings", 0.8) })
	})
	for _, call := range []string{"Tenders.Lock", "Store.SetRoleByProposal", "Evidence.Append", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		return inTx(func(ctx context.Context) error { return svc.Indexed(ctx, e.id.TenantID, v.ID, 3, true) })
	})
	for _, call := range []string{"Store.IngestMoveAllowed", "Store.MoveIngest", "Evidence.Append", "Store.RaiseRoleReindexed", "Tenders.WorkingDepartments",
		"Outbox.Enqueue", "Extractions.Ask"} {
		assert.Contains(t, failed, call)
	}
	reason, stage := "parse_failed", "parsing"
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		return inTx(func(ctx context.Context) error { return svc.Quarantined(ctx, e.id.TenantID, v.ID, &reason, &stage, 2) })
	})
	assert.Contains(t, failed, "Store.MoveIngest")
	r := ingestOf(t, v.ID)
	assert.Equal(t, "quarantined", r.State, "the runs no failure reached moved the version through each state")
	assert.Equal(t, 3, r.Reindexed)
	assert.True(t, svc.AllowExtraction(context.Background(), e.id.TenantID))
}
