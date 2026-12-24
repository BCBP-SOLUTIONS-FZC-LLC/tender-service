package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

type restoreObjectsRig struct {
	job         *RestoreObjects
	store       *sealingmocks.MockRestoreStore
	submissions *sealingmocks.MockSubmissionStore
	sealed      *mocks.MockSealedObjects
	listing     *mocks.MockSealedListing
	keys        *mocks.MockRecordKeys
	log         *mocks.MockEvidenceLog
	// issued is what the Audit Log holds; object adds the issue of the record it stores. auditErr fails the read.
	issued     []portlc.AuditEntry
	auditErr   error
	auditReads int
	tenant     uuid.UUID
	point      time.Time
	// src issues one data key per stored object: a key seals one content per part number (LLD §7.2.19).
	src *datakey.Source
}

func newRestoreObjectsRig(t *testing.T) *restoreObjectsRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &restoreObjectsRig{
		store: sealingmocks.NewMockRestoreStore(ctrl), submissions: sealingmocks.NewMockSubmissionStore(ctrl),
		sealed: mocks.NewMockSealedObjects(ctrl), listing: mocks.NewMockSealedListing(ctrl), keys: mocks.NewMockRecordKeys(ctrl),
		log: mocks.NewMockEvidenceLog(ctrl), tenant: uuid.New(), point: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC),
		src: datakey.NewSource(t),
	}
	audit := lifecyclemocks.NewMockAuditLog(ctrl)
	audit.EXPECT().TenantEntries(gomock.Any(), r.tenant, r.point.Add(-5*time.Minute), []string{"tender.submission.issued"}).DoAndReturn(
		func(context.Context, uuid.UUID, time.Time, []string) ([]portlc.AuditEntry, error) {
			r.auditReads++
			return r.issued, r.auditErr
		}).AnyTimes()
	r.job = NewRestoreObjects(RestoreDeps{Tx: tx, Store: r.store, Submissions: r.submissions, Sealed: r.sealed, Listing: r.listing, RecordKeys: r.keys, Evidence: r.log,
		Audit: audit})
	return r
}

// issue is the Audit Log's entry of one issued Submission.
func issue(t *testing.T, id uuid.UUID, sealedHash string) portlc.AuditEntry {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"submission_id": id, "sealed_hash": sealedHash})
	require.NoError(t, err)
	return portlc.AuditEntry{ID: uuid.NewString(), EntryType: "tender.submission.issued", Metadata: raw}
}

// list makes the artifact bucket hold the objects, each under its prefix.
func (r *restoreObjectsRig) list(artifacts, submissions []port.SealedObject) {
	for prefix, objects := range map[string][]port.SealedObject{"artifacts/": artifacts, "submissions/": submissions} {
		r.listing.EXPECT().ListSealed(gomock.Any(), "tenants/"+r.tenant.String()+"/"+prefix, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, fn func(port.SealedObject) error) error {
				for _, o := range objects {
					if err := fn(o); err != nil {
						return err
					}
				}
				return nil
			})
	}
}

func (r *restoreObjectsRig) after() time.Time  { return r.point.Add(time.Hour) }
func (r *restoreObjectsRig) before() time.Time { return r.point.Add(-time.Hour) }

func (r *restoreObjectsRig) submissionKey(id uuid.UUID) string {
	return "tenants/" + r.tenant.String() + "/submissions/" + id.String() + "/record.json"
}

// object stores a sealed Submission record the way the service writes it and lets the key service open its data key.
func (r *restoreObjectsRig) object(t *testing.T, id uuid.UUID, record map[string]any, hashOf string) {
	t.Helper()
	canonical, err := json.Marshal(record)
	require.NoError(t, err)
	body, err := json.Marshal(sealedObject{Record: canonical, RecordSHA256: "r", KeyVersion: 3, SealedAt: r.after()})
	require.NoError(t, err)
	sum := sha256.Sum256(body)
	plainHash := hex.EncodeToString(sum[:])
	if hashOf != "" {
		plainHash = hashOf
	}
	key := r.src.Key(id)
	stored, err := envelope.SealAll(key, body)
	require.NoError(t, err)
	wrapped := string(key.Wrapped())
	meta := map[string]string{
		metaWrappedKey: wrapped, metaTender: record["tender_id"].(uuid.UUID).String(), metaKeyVersion: "3",
		metaSealedAt: r.after().Format(time.RFC3339Nano), metaSealedHash: plainHash,
	}
	r.sealed.EXPECT().GetSealed(gomock.Any(), r.submissionKey(id)).Return(stored, meta, nil)
	r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, sealing.TableSubmission, id, wrapped).Return(key, nil)
	r.issued = append(r.issued, issue(t, id, plainHash))
}

// recordOf matches the Submission record rebuilt for the id.
func recordOf(id uuid.UUID) gomock.Matcher {
	return gomock.Cond(func(s sealing.Submission) bool { return s.ID == id })
}

func (r *restoreObjectsRig) record(id, tender uuid.UUID, kind string) map[string]any {
	return map[string]any{
		"tenant_id": r.tenant, "tender_id": tender, "submission_id": id, "kind": kind, "channel": "email",
		"sent_at": r.after().UTC(), "issuer_id": uuid.New(), "artifacts": []map[string]any{{"artifact_id": uuid.New(), "sealed_hash": "h"}},
	}
}

func TestRestoreObjectsRecreatesASubmissionRecordFromItsSealedRecord(t *testing.T) {
	r := newRestoreObjectsRig(t)
	r.job.d.Metrics = mocks.NewMockMetrics(gomock.NewController(t))
	id, tender := uuid.New(), uuid.New()
	rec := r.record(id, tender, "clarification")
	issuer := rec["issuer_id"].(uuid.UUID)
	artifact := rec["artifacts"].([]map[string]any)[0]["artifact_id"].(uuid.UUID)
	r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
	r.object(t, id, rec, "")
	r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), recordOf(id)).Return(nil, nil)
	var inserted sealing.Submission
	r.submissions.EXPECT().InsertSubmission(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, s sealing.Submission) error {
		inserted = s
		return nil
	})
	var entry evidence.Draft
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		entry = d
		return evidence.Entry{Draft: d}, nil
	})

	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Recreated)
	assert.Zero(t, got.NotRecreated)
	assert.Equal(t, id, inserted.ID)
	assert.Equal(t, tender, inserted.TenderID)
	assert.Equal(t, sealing.SubmissionKind("clarification"), inserted.Kind)
	assert.Equal(t, "email", inserted.Channel)
	assert.True(t, r.after().Equal(inserted.SentAt))
	assert.Equal(t, issuer, inserted.IssuedBy)
	assert.Equal(t, []uuid.UUID{artifact}, inserted.IncludedArtifactIDs)
	assert.Equal(t, r.submissionKey(id), inserted.SealedObjectKey)
	assert.Equal(t, 3, inserted.SealKeyVersion, "from the object's metadata")
	assert.Equal(t, sealing.SourceManual, inserted.Source)
	assert.NotEmpty(t, inserted.SealedHash)
	assert.Equal(t, sealing.EntrySubmissionRecorded, entry.EntryType)
	assert.Equal(t, tender, entry.ChainKey, "the entry joins the Tender's chain")
	assert.Equal(t, evidence.JobActor("restore_reconciliation"), entry.Actor, "under the system actor of the job")
	assert.Equal(t, inserted.SealedHash, entry.Payload["sealed_hash"])
}

func TestRestoreObjectsListsARecordTheAuditLogDoesNotConfirm(t *testing.T) {
	id := uuid.New()
	for name, tc := range map[string]struct {
		issued   func(t *testing.T) []portlc.AuditEntry
		corrects bool
		reason   string
	}{
		"no issue of any Submission": {func(*testing.T) []portlc.AuditEntry { return nil }, false, "Audit Log"},
		"the issue of another Submission": {func(t *testing.T) []portlc.AuditEntry {
			return []portlc.AuditEntry{issue(t, uuid.New(), "h")}
		}, false, "Audit Log"},
		"its issue under another sealed hash": {func(t *testing.T) []portlc.AuditEntry {
			return []portlc.AuditEntry{issue(t, id, "another-hash")}
		}, false, "Audit Log"},
		"an entry that cannot be read": {func(*testing.T) []portlc.AuditEntry {
			return []portlc.AuditEntry{{ID: "a1", EntryType: "tender.submission.issued", Metadata: json.RawMessage(`[]`)}}
		}, false, "Audit Log"},
		"a correction, which publishes no event": {nil, true, "correct"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreObjectsRig(t)
			rec := r.record(id, uuid.New(), "clarification")
			if tc.corrects {
				rec["corrects_submission_id"] = uuid.New()
			}
			r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
			r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
			r.object(t, id, rec, "")
			if tc.issued != nil {
				r.issued = tc.issued(t)
			}

			got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

			require.NoError(t, err, "no insert and no entry: gomock fails the test on one")
			assert.Zero(t, got.Recreated)
			require.Equal(t, 1, got.NotRecreated)
			assert.Equal(t, r.submissionKey(id), got.Listed[0].Key)
			assert.Contains(t, got.Listed[0].Reason, tc.reason)
		})
	}
}

func TestRestoreObjectsReadsTheAuditLogOnceAndOnlyForALostRecord(t *testing.T) {
	r := newRestoreObjectsRig(t)
	known, first, second := uuid.New(), uuid.New(), uuid.New()
	object := func(id uuid.UUID) port.SealedObject {
		return port.SealedObject{Key: r.submissionKey(id), ModifiedAt: r.after()}
	}
	r.list(nil, []port.SealedObject{object(known)})
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, known).Return(true, nil).Times(2)
	_, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
	require.NoError(t, err)
	assert.Zero(t, r.auditReads, "a tenant that lost nothing asks the Audit Log nothing")

	r.list(nil, []port.SealedObject{object(known), object(first), object(second)})
	for _, id := range []uuid.UUID{first, second} {
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
		r.object(t, id, r.record(id, uuid.New(), "clarification"), "")
		r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), recordOf(id)).Return(nil, nil)
		r.submissions.EXPECT().InsertSubmission(gomock.Any(), recordOf(id)).Return(nil)
	}
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil).Times(2)
	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Recreated)
	assert.Equal(t, 1, r.auditReads)
}

// recreated runs the recovery over one sealed record and answers the row rebuilt from it.
func (r *restoreObjectsRig) recreated(t *testing.T, id uuid.UUID, record map[string]any) sealing.Submission {
	t.Helper()
	r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
	r.object(t, id, record, "")
	r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), recordOf(id)).Return(nil, nil)
	var inserted sealing.Submission
	r.submissions.EXPECT().InsertSubmission(gomock.Any(), recordOf(id)).DoAndReturn(func(_ context.Context, s sealing.Submission) error {
		inserted = s
		return nil
	})
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)

	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

	require.NoError(t, err)
	require.Equal(t, 1, got.Recreated)
	return inserted
}

func TestRestoreObjectsRecreatesAConnectorRecordAsOne(t *testing.T) {
	r := newRestoreObjectsRig(t)
	id := uuid.New()
	rec := r.record(id, uuid.New(), "clarification")
	rec["source"] = sealing.SourceConnector

	assert.Equal(t, sealing.SourceConnector, r.recreated(t, id, rec).Source)
}

func TestRestoreObjectsKeepsTheSubmissionPackageOfAnOffer(t *testing.T) {
	r := newRestoreObjectsRig(t)
	id, pkg := uuid.New(), uuid.New()
	rec := r.record(id, uuid.New(), "main_offer")
	rec["proof_of_delivery"] = map[string]any{"document_version_id": uuid.New(), "content_hash": "h", "kind": sealing.ProofEmailWithReceipt}
	rec["submission_package_id"], rec["submission_package_hash"] = pkg, "package-hash"

	got := r.recreated(t, id, rec)

	assert.Equal(t, &pkg, got.SubmissionPackageID)
	assert.Equal(t, new("package-hash"), got.SubmissionPackageHash)
}

func TestRestoreObjectsTakesTheProofKindFromTheSealedRecord(t *testing.T) {
	r := newRestoreObjectsRig(t)
	id, tender, proof := uuid.New(), uuid.New(), uuid.New()
	rec := r.record(id, tender, "client_letter")
	rec["proof_of_delivery"] = map[string]any{"document_version_id": proof, "content_hash": "h", "kind": sealing.ProofEmailWithReceipt}
	r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
	r.object(t, id, rec, "")
	var checked sealing.Submission
	r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), gomock.Cond(func(s sealing.Submission) bool {
		checked = s
		return true
	})).Return(nil, nil)
	var inserted sealing.Submission
	r.submissions.EXPECT().InsertSubmission(gomock.Any(), gomock.Cond(func(s sealing.Submission) bool {
		inserted = s
		return true
	})).Return(nil)
	var entry evidence.Draft
	r.log.EXPECT().Append(gomock.Any(), gomock.Cond(func(d evidence.Draft) bool {
		entry = d
		return true
	})).Return(evidence.Entry{}, nil)

	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

	require.NoError(t, err)
	assert.Equal(t, 1, got.Recreated)
	assert.Equal(t, inserted.SealedHash, entry.Payload["sealed_hash"])
	assert.Equal(t, &proof, checked.ProofDocumentVersionID, "the references checked include the proof")
	assert.Equal(t, &proof, inserted.ProofDocumentVersionID)
	if assert.NotNil(t, inserted.ProofKind) {
		assert.Equal(t, sealing.ProofEmailWithReceipt, *inserted.ProofKind)
	}
}

func TestRestoreObjectsLeavesARecordWhoseProofKindIsMissingOrDoesNotFitItsChannel(t *testing.T) {
	r := newRestoreObjectsRig(t)
	tender := uuid.New()
	noKind, misfit := uuid.New(), uuid.New()
	r.list(nil, []port.SealedObject{{Key: r.submissionKey(noKind), ModifiedAt: r.after()}, {Key: r.submissionKey(misfit), ModifiedAt: r.after()}})
	for id, proof := range map[uuid.UUID]map[string]any{
		noKind: {"document_version_id": uuid.New(), "content_hash": "h"},
		misfit: {"document_version_id": uuid.New(), "content_hash": "h", "kind": sealing.ProofPortalReceipt},
	} {
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
		rec := r.record(id, tender, "client_letter")
		rec["proof_of_delivery"] = proof
		r.object(t, id, rec, "")
	}

	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

	require.NoError(t, err, "no insert and no entry: gomock fails the test on one")
	assert.Zero(t, got.Recreated)
	assert.Equal(t, 2, got.NotRecreated)
	for _, o := range got.Listed {
		assert.Contains(t, o.Reason, "kind of proof")
	}
}

func TestRestoreObjectsLeavesWhatItShouldNotRecreate(t *testing.T) {
	r := newRestoreObjectsRig(t)
	old, hasRow, revised, forged, orphaned := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tender := uuid.New()
	artifactWithRow, artifactLost := uuid.New(), uuid.New()
	r.list(
		[]port.SealedObject{
			{Key: sealing.SealedKey(r.tenant, artifactWithRow), ModifiedAt: r.after()},
			{Key: sealing.SealedKey(r.tenant, artifactLost), ModifiedAt: r.after()},
			{Key: sealing.EmbeddedKey(r.tenant, artifactLost), ModifiedAt: r.after()},
		},
		[]port.SealedObject{
			{Key: r.submissionKey(old), ModifiedAt: r.before()},
			{Key: r.submissionKey(hasRow), ModifiedAt: r.after()},
			{Key: r.submissionKey(revised), ModifiedAt: r.after()},
			{Key: r.submissionKey(forged), ModifiedAt: r.after()},
			{Key: r.submissionKey(orphaned), ModifiedAt: r.after()},
		})
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableArtifact, artifactWithRow).Return(true, nil)
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableArtifact, artifactLost).Return(false, nil)
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, hasRow).Return(true, nil)
	for _, id := range []uuid.UUID{revised, forged, orphaned} {
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
	}
	r.object(t, revised, r.record(revised, tender, "revised_offer"), "")
	r.object(t, forged, r.record(forged, tender, "clarification"), "not-the-hash")
	r.object(t, orphaned, r.record(orphaned, tender, "clarification"), "")
	r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), recordOf(orphaned)).Return([]string{"tender"}, nil)

	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
	require.NoError(t, err, "no insert and no entry: gomock fails the test on one")
	assert.Zero(t, got.Recreated)
	assert.Equal(t, 4, got.NotRecreated, "one artifact, and three records")
	reasons := map[string]string{}
	for _, o := range got.Listed {
		reasons[o.Key] = o.Reason
	}
	assert.Len(t, reasons, 4)
	assert.Contains(t, reasons[sealing.SealedKey(r.tenant, artifactLost)], "Deliverable")
	assert.Contains(t, reasons[r.submissionKey(revised)], "revises")
	assert.Contains(t, reasons[r.submissionKey(forged)], "hash")
	assert.Contains(t, reasons[r.submissionKey(orphaned)], "tender")
}

func TestRestoreObjectsListsAtMostTheCapButCountsEveryObject(t *testing.T) {
	r := newRestoreObjectsRig(t)
	r.job.listCap = 2
	var objects []port.SealedObject
	for range 3 {
		id := uuid.New()
		objects = append(objects, port.SealedObject{Key: sealing.SealedKey(r.tenant, id), ModifiedAt: r.after()})
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableArtifact, id).Return(false, nil)
	}
	r.list(objects, nil)
	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
	require.NoError(t, err)
	assert.Equal(t, 3, got.NotRecreated)
	assert.Len(t, got.Listed, 2)
}

func TestRestoreObjectsCountsATamperedObjectOnce(t *testing.T) {
	r := newRestoreObjectsRig(t)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().DecryptFailure("tampered").Times(1)
	r.job.d.Metrics = m
	id := uuid.New()
	key := r.src.Key(id)
	stored, err := envelope.SealAll(key, []byte("a sealed record"))
	require.NoError(t, err)
	stored[len(stored)-1] ^= 1
	r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
	r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
	r.sealed.EXPECT().GetSealed(gomock.Any(), r.submissionKey(id)).Return(stored, map[string]string{metaWrappedKey: "w"}, nil)
	r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, sealing.TableSubmission, id, "w").Return(key, nil)

	got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

	require.NoError(t, err)
	assert.Equal(t, 1, got.NotRecreated)
	assert.True(t, datakey.Closed(key), "the object's data key is closed once it was read")
}

func TestRestoreObjectsFailuresStopTheTenant(t *testing.T) {
	down := errors.New("object store down")
	t.Run("the listing fails", func(t *testing.T) {
		r := newRestoreObjectsRig(t)
		r.listing.EXPECT().ListSealed(gomock.Any(), gomock.Cond(func(prefix string) bool { return strings.HasPrefix(prefix, "tenants/"+r.tenant.String()+"/") }),
			gomock.Cond(func(fn func(port.SealedObject) error) bool { return fn != nil })).Return(down)
		_, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
		require.ErrorIs(t, err, down)
	})
	t.Run("the row lookup fails", func(t *testing.T) {
		r := newRestoreObjectsRig(t)
		id := uuid.New()
		r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, down)
		_, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
		require.ErrorIs(t, err, down)
	})
	t.Run("the insert fails", func(t *testing.T) {
		r := newRestoreObjectsRig(t)
		id, tender := uuid.New(), uuid.New()
		r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
		r.object(t, id, r.record(id, tender, "clarification"), "")
		r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), recordOf(id)).Return(nil, nil)
		r.submissions.EXPECT().InsertSubmission(gomock.Any(), recordOf(id)).Return(down)
		_, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
		require.ErrorIs(t, err, down)
	})
	t.Run("the reference check fails", func(t *testing.T) {
		r := newRestoreObjectsRig(t)
		id := uuid.New()
		r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
		r.object(t, id, r.record(id, uuid.New(), "clarification"), "")
		r.store.EXPECT().MissingSubmissionReferences(gomock.Any(), recordOf(id)).Return(nil, down)
		_, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
		require.ErrorIs(t, err, down)
	})
	t.Run("an Audit Log that cannot answer fails the run and recreates nothing", func(t *testing.T) {
		r := newRestoreObjectsRig(t)
		id := uuid.New()
		r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
		r.object(t, id, r.record(id, uuid.New(), "clarification"), "")
		r.auditErr = down

		got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

		require.ErrorIs(t, err, down)
		assert.Zero(t, got.Recreated)
		assert.Zero(t, got.NotRecreated, "the object is not reported as never issued")
	})
	t.Run("a key service that cannot answer fails the run", func(t *testing.T) {
		for _, reason := range []encerr.Reason{encerr.ReasonEngineUnavailable, encerr.ReasonTimeout, encerr.ReasonAccessDenied} {
			r := newRestoreObjectsRig(t)
			id := uuid.New()
			r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
			r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.submissionKey(id)).Return([]byte("x"), map[string]string{metaWrappedKey: "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, sealing.TableSubmission, id, "w").
				Return(nil, errcode.Wrap(errcode.EncryptionUnavailable, "", encerr.New(reason, nil)))

			got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)

			require.ErrorIs(t, err, encerr.ErrEncryptionUnavailable, reason)
			assert.Zero(t, got.NotRecreated, "the object is not reported as lost")
		}
	})

	t.Run("a key that no longer unwraps lists the object", func(t *testing.T) {
		r := newRestoreObjectsRig(t)
		id := uuid.New()
		r.list(nil, []port.SealedObject{{Key: r.submissionKey(id), ModifiedAt: r.after()}})
		r.store.EXPECT().SealedRowExists(gomock.Any(), r.tenant, sealing.TableSubmission, id).Return(false, nil)
		r.sealed.EXPECT().GetSealed(gomock.Any(), r.submissionKey(id)).Return([]byte("x"), map[string]string{metaWrappedKey: "w"}, nil)
		r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, sealing.TableSubmission, id, "w").Return(nil, errcode.Wrap(errcode.EncryptionUnavailable, "", encerr.New(encerr.ReasonKeyMissing, nil)))
		got, err := r.job.RecoverSealed(context.Background(), r.tenant, r.point)
		require.NoError(t, err, "a destroyed key is a finding, not a failure of the run")
		assert.Equal(t, 1, got.NotRecreated)
		assert.Contains(t, fmt.Sprint(got.Listed), "key")
	})
}
