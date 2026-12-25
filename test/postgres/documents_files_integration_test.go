//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// onceFailingUploads refuses the first multipart upload, as an object store does for a moment.
type onceFailingUploads struct {
	*memObjects
	failed bool
}

func (o *onceFailingUploads) StartUpload(ctx context.Context, key string, metadata map[string]string) (string, error) {
	if !o.failed {
		o.failed = true
		return "", errors.New("the object store refused the upload")
	}
	return o.memObjects.StartUpload(ctx, key, metadata)
}

// §7.3.7 steps 8 to 15: the scan job and the encryption job carry a Deliverable file version through an outage, a
// rejected request and a failed upload, and it is clean only once its encrypted object is stored.
func TestAFileVersionIsScannedAndEncryptedByTheWorkerJobs(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, section := e.fileDeliverable(t)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	body := []byte("%PDF a signed bond")
	u, err := e.svc.FileUploadURL(e.ctx, member, &write.Key{Value: "u", Fingerprint: "u"}, e.tender, deliverable,
		svcauth.FileUpload{FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: int64(len(body)), SHA256: hexSum(body)})
	require.NoError(t, err)
	e.stageUpload(section, u.ID, body)
	filed, _, err := e.svc.ConfirmFile(e.ctx, member, &write.Key{Value: "c", Fingerprint: "c"}, e.tender, deliverable,
		svcauth.FileConfirm{UploadID: u.ID, SHA256: hexSum(body), SectionRecordVersion: 1})
	require.NoError(t, err)
	version := filed.Version.ID
	ref := portdoc.VersionRef{TenantID: e.id.TenantID, VersionID: version, Kind: documents.TargetContentVersion}

	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleLoop)
	tx := postgres.NewTransactor(pool)
	gate := svclc.NewLockGate(pglc.NewStore(pool))
	store := pgdoc.NewStore(pool)
	authStore := pgauth.NewStore(pool)
	authoring := svcauth.New(svcauth.Deps{Tx: tx, Store: authStore, Reads: authStore, Tenders: gate, Engine: &fakeEngine{},
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog())})
	tags := &scanTags{set: map[string]bool{}}
	client := &fakeScan{tags: tags}
	verdicts := svcdoc.NewScanVerdicts(tx, store, gate, pgevidence.NewLog(), postgres.NewOutbox(), &scanMetrics{}, nopLog{}, scanMaxAttempts).
		WithFiles(store.Files(), authoring)
	refs := []portdoc.VersionRef{ref}
	scan := func() {
		t.Helper()
		job := svcdoc.NewScanJob(svcdoc.ScanJobConfig{Batch: 1, Lease: time.Minute, StatusAfter: time.Hour, AttemptTimeout: time.Hour,
			Policy: lifecycle.RetryPolicy{Base: time.Minute, Cap: time.Hour}, Bucket: "documents"},
			tx, ownedScans{ScanStore: store, refs: &refs}, e.objects, tags, client, verdicts, nopLog{}).WithFiles(store.Files())
		_, err := job.RunOnce(ctx)
		require.NoError(t, err)
	}
	column := func(expr string) string {
		return schemaScalar(t, `SELECT coalesce((`+expr+`)::text, '') FROM content_version WHERE id = $1`, version)
	}

	client.onSend = func(portdoc.ScanRequest) (portdoc.ScanReport, error) {
		return portdoc.ScanReport{}, portdoc.ErrScanUnavailable
	}
	scan()
	assert.Equal(t, "true", column("scan_next_attempt_at IS NOT NULL"), "an outage waits and counts nothing")
	assert.Equal(t, "0", column("scan_attempts"))
	client.onSend = func(portdoc.ScanRequest) (portdoc.ScanReport, error) {
		return portdoc.ScanReport{}, portdoc.ErrScanRejected
	}
	scan()
	assert.Equal(t, "1", column("scan_attempts"), "a rejected request is a counted attempt")
	client.onSend = nil
	scan()
	assert.Equal(t, "true", column("scan_accepted_at IS NOT NULL"))
	sent := client.requests[len(client.requests)-1]
	(&scanEnv{verdicts: verdicts}).deliver(t, sent, report(sent, documents.ScanClean, ""))
	assert.Equal(t, "pending", column("scan_state"), "a clean answer alone opens nothing")

	objects := &onceFailingUploads{memObjects: e.objects}
	encrypt := func() {
		t.Helper()
		job := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 1, Lease: time.Minute,
			Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
			tx, ownedClaims{EncryptionStore: store, refs: refs}, gate, objects, newKeyBook(t), postgres.NewOutbox(),
			svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "document_encryption"), nopLog{}).WithFiles(store.Files(), authoring)
		_, err := job.RunOnce(ctx)
		require.NoError(t, err)
	}
	encrypt()
	assert.Equal(t, "1", column("encryption_attempts"))
	require.NoError(t, svcdoc.NewEncryptionReplay(store).WithFiles(store.Files()).Replay(asTenant(e.id.TenantID), e.id.TenantID, version))
	assert.Equal(t, "0", column("encryption_attempts"))
	encrypt()

	assert.Equal(t, "clean", column("scan_state"))
	assert.Equal(t, "true", column("wrapped_data_key IS NOT NULL"))
	assert.Contains(t, entryTypes(t, e.tender), "ContentVersionCleared")
	assert.Equal(t, "approved", schemaScalar(t, `SELECT state::text FROM section WHERE id = $1`, section))
}
