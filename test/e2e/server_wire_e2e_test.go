//go:build e2e

package e2e_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTenderLifeFromReceiptToWonThenPurgeAndRestore takes one Tender through its whole life on the running processes:
// filed, accepted, given the bid-preparation workflow and its Deliverable, drafted, reviewed, approved and sealed, the
// bid decision, the main offer's Submission record and the client's award, which makes it Won. A deleted document
// version is restored, deleted again and purged by the reconciler, and the restore reconciliation then records the
// restore point on the tenant's chain. It is not parallel: the restore reconciliation reads every tenant.
func TestTenderLifeFromReceiptToWonThenPurgeAndRestore(t *testing.T) {
	tn := e2eNewTenant(t, e2eProfile)
	f := tn.prepared("Metro line extension")
	version := tn.drafted(f, "Scope: six stations and the depot.")
	tn.reviewed(f, version)
	approved := tn.approved(f)
	require.Equal(t, "sealed", approved["state"])
	artifact := approved["artifact_id"].(string)
	tn.keyed(tn.admin, http.MethodPost, f.path("decisions"), map[string]any{
		"kind": "bid", "outcome": "bid", "rationale": "Within our rail capacity.",
	}).ok(t, http.StatusCreated)
	assert.Equal(t, "active", tn.state(f.tender))

	proof := tn.uploaded(f.tender, "portal-receipt.pdf", []byte("%PDF-1.4 portal receipt"), "proof_of_delivery")["version_id"].(string)
	pkg := tn.assembledPackage(f, artifact)
	submission := tn.keyed(tn.admin, http.MethodPost, f.path("submissions"), map[string]any{
		"kind": "main_offer", "channel": "portal", "sent_at": e2eDBNow(t), "proof_document_version_id": proof, "proof_kind": "portal_receipt",
		"included_artifact_ids": []any{artifact}, "submission_package_id": pkg,
		"external_inputs": []any{map[string]any{"name": "Price book", "hash": strings.Repeat("0", 64)}},
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Len(t, submission["sealed_hash"], 64, "the Submission record is sealed")
	assert.Equal(t, "submitted", tn.state(f.tender))
	// The award moves the Tender to Won, which needs all four bid cost categories and the currency (LLD §7.6.12 rule 8).
	detail := tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+f.tender, nil).ok(t, http.StatusOK).JSON(t)
	tn.call(tn.admin, http.MethodPut, "/api/v1/tenders/"+f.tender+"/bid-cost", map[string]any{
		"record_version": detail["record_version"], "currency": "AED",
		"categories": map[string]any{"staff_time": "1000.00", "consultants": "0", "printing_courier": "50.00", "bonds": "200.00"},
	}).ok(t, http.StatusOK)
	award := tn.keyed(tn.admin, http.MethodPost, f.path("counterparty-responses"), map[string]any{
		"kind": "award", "received_at": e2eDBNow(t), "favourable": true, "award_kind": "letter_of_award", "awarded_on": "2026-12-03",
		"contract_value": "48000000.00", "currency": "AED", "reason_category": "best_value",
		"competitors":         []any{map[string]any{"name": "Rival LLC", "price": "51000000.00", "currency": "AED", "rank": 2}},
		"counterparty_reason": "Best technical score.",
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "award", award["kind"])
	assert.Equal(t, "won", tn.state(f.tender), "a favourable award makes the submitted Tender Won")
	tn.published("TenderSubmissionIssued", "TenderSubmitted", "TenderSubmissionResponseReceived", "TenderWon")

	restorePoint := e2eDBNow(t)
	tn.purgedAndRestored(f)

	out := e2eRunJob(t, "restore_reconciliation", map[string]string{"RESTORE_HOLD": "true", "RESTORE_POINT": restorePoint})
	assert.Contains(t, out, "restore reconciliation finished")
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'RestoreApplied'`,
		tn.id), "the restore point is recorded once on the tenant's chain")
	e2eRunJob(t, "restore_reconciliation", map[string]string{"RESTORE_HOLD": "true", "RESTORE_POINT": restorePoint})
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'RestoreApplied'`,
		tn.id), "a second run for the same restore point appends nothing")
	assert.Empty(t, tn.fake.unhandledCalls())
}

// reviewerWithComment drafts a Section, has the reviewer comment on it and store a drafting preference, and answers the
// reviewer, the comment id and the flow. The evidence log then knows the reviewer, who authored one protected text.
func (tn *e2eTenant) reviewerWithComment(body string) (e2eUser, string, e2eFlow) {
	t := tn.t
	t.Helper()
	f := tn.prepared("Privacy subject Tender")
	version := tn.drafted(f, "Scope: two stations.")
	rev := f.team.reviewer
	comment := tn.keyed(rev, http.MethodPost, f.path("sections", f.section, "comments"), map[string]any{
		"content_version_id": version, "body": body,
	}).ok(t, http.StatusCreated).JSON(t)
	tn.call(rev, http.MethodPut, "/api/v1/drafting-preferences/offer_db", map[string]any{"automation": true}).ok(t, http.StatusOK)
	return rev, comment["id"].(string), f
}

// TestErasureJobTombstonesTheSubjectsTextsThroughTheBuiltReconciler files the erasure of a reviewer and runs the
// reconciler's erasure job: the reviewer's comment is replaced, the drafting preference is deleted, the request
// completes with its row counts and ErasureApplied lands on the tenant chain (LLD §3.9, §19.4).
func TestErasureJobTombstonesTheSubjectsTextsThroughTheBuiltReconciler(t *testing.T) {
	tn := e2eNewTenant(t, e2eProfile)
	rev, _, f := tn.reviewerWithComment("Name the membrane supplier.")

	filed := tn.keyed(tn.admin, http.MethodPost, "/api/v1/privacy/erasure-requests", map[string]any{
		"subject_kind": "user", "user_id": rev.id, "basis": "data_subject_request", "reference": "TICKET-ERASE-1",
	}).ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, "pending", filed["state"])
	id := filed["id"].(string)

	out := e2eRunJob(t, "erasure", nil)
	assert.Contains(t, out, "erasure finished")

	done := tn.call(tn.admin, http.MethodGet, "/api/v1/privacy/erasure-requests/"+id, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "completed", done["state"])
	counts, _ := done["row_counts"].(map[string]any)
	assert.EqualValues(t, 1, counts["comment"], "the reviewer's one comment is replaced")
	assert.EqualValues(t, 1, counts["drafting_preference"], "the reviewer's preference is deleted")
	comments := tn.call(tn.admin, http.MethodGet, f.path("sections", f.section, "comments"), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, comments, 1)
	assert.NotContains(t, comments[0]["body"], "membrane", "the comment text is replaced by its tombstone")
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'ErasureApplied'`,
		tn.id), "ErasureApplied is on the tenant chain")
	assert.Empty(t, tn.fake.unhandledCalls())
}

// TestSubjectAccessJobBuildsAndExpiresTheExportThroughTheBuiltReconciler files the subject access request of a reviewer
// and runs the reconciler's subject access job with its own export period: the encrypted export lands in the bucket and
// the filing admin downloads it, and once the export is past its expiry a second run deletes the object and expires the
// request (LLD §3.9, §19.5 steps 8 and 9).
func TestSubjectAccessJobBuildsAndExpiresTheExportThroughTheBuiltReconciler(t *testing.T) {
	tn := e2eNewTenant(t, e2eProfile)
	rev, _, _ := tn.reviewerWithComment("Name the membrane supplier.")

	filed := tn.keyed(tn.admin, http.MethodPost, "/api/v1/privacy/subject-access-requests", map[string]any{
		"user_id": rev.id, "reference": "TICKET-ACCESS-1",
	}).ok(t, http.StatusAccepted).JSON(t)
	id := filed["id"].(string)

	out := e2eRunJob(t, "subject_access", map[string]string{"SUBJECT_ACCESS_EXPORT_DAYS": "7"})
	assert.Contains(t, out, "subject access finished")

	done := tn.call(tn.admin, http.MethodGet, "/api/v1/privacy/subject-access-requests/"+id, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "completed", done["state"])
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM privacy_request WHERE tenant_id = $1 AND id = $2 AND export_expires_at - completed_at = interval '7 days'`,
		tn.id, id), "the export period is SUBJECT_ACCESS_EXPORT_DAYS")
	export := tn.call(tn.admin, http.MethodGet, "/api/v1/privacy/subject-access-requests/"+id+"/export", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, id, export["request_id"])
	assert.Equal(t, rev.id.String(), export["subject_id"])
	texts, _ := export["texts"].([]any)
	require.Len(t, texts, 1, "the reviewer's comment is in the export")
	assert.Equal(t, "comment", texts[0].(map[string]any)["kind"])
	assert.Equal(t, map[string]any{"body": "Name the membrane supplier."}, texts[0].(map[string]any)["text"])
	assert.Len(t, export["drafting_preferences"], 1)
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'SubjectAccessCompleted'`,
		tn.id))

	var key string
	e2eSuite.db.scan(t, `SELECT export_object_key FROM privacy_request WHERE tenant_id = $1 AND id = $2`, []any{tn.id, id}, &key)
	_, err := e2eSuite.infra.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e2eDocuments), Key: aws.String(key)})
	require.NoError(t, err, "the export object is in the bucket")

	e2eSuite.db.exec(t, `UPDATE privacy_request SET export_expires_at = now() - interval '1 minute' WHERE tenant_id = $1 AND id = $2`, tn.id, id)
	e2eRunJob(t, "subject_access", nil)
	assert.Equal(t, "expired", e2eSuite.db.text(t, `SELECT state::text FROM privacy_request WHERE tenant_id = $1 AND id = $2`, tn.id, id))
	_, err = e2eSuite.infra.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e2eDocuments), Key: aws.String(key)})
	var refused *awshttp.ResponseError
	require.ErrorAs(t, err, &refused, "the expiry removes the export object")
	assert.Contains(t, []int{http.StatusNotFound, http.StatusBadRequest}, refused.HTTPStatusCode())
	assert.Empty(t, tn.fake.unhandledCalls())
}

// assembledPackage sets the Tender's packaging rules, requests the main offer's submission package and runs the
// reconciler's packaging job until the package is assembled. The rules ask for PDF, which the sealed artifact already
// is, so no file goes to the converter (LLD §7.4.24 to §7.4.26).
func (tn *e2eTenant) assembledPackage(f e2eFlow, artifact string) string {
	t := tn.t
	t.Helper()
	detail := tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+f.tender, nil).ok(t, http.StatusOK).JSON(t)
	tn.call(tn.admin, http.MethodPut, f.path("packaging-rules"), map[string]any{
		"record_version": detail["record_version"],
		"rules":          map[string]any{"entries": []any{map[string]any{"source": "deliverable:offer", "folder": "offer", "format": "pdf"}}},
	}).ok(t, http.StatusOK)
	requested := tn.keyed(tn.admin, http.MethodPost, f.path("submission-packages"), map[string]any{
		"kind": "main_offer", "artifact_ids": []any{artifact},
	}).ok(t, http.StatusAccepted).JSON(t)
	id := requested["id"].(string)
	e2eRunJob(t, "packaging", nil)
	got := tn.call(tn.admin, http.MethodGet, f.path("submission-packages", id), nil).ok(t, http.StatusOK).JSON(t)
	require.Equal(t, "assembled", got["state"], "the packaging job builds the package: %v", got["failure_reason"])
	assert.EqualValues(t, 0, got["failed_check_count"])
	return id
}

// purgedAndRestored deletes a document version, restores it inside its retention, deletes it again, makes its purge
// due and runs the reconciler's document purge, which removes the encrypted object and marks the version purged.
func (tn *e2eTenant) purgedAndRestored(f e2eFlow) {
	t := tn.t
	t.Helper()
	v := tn.uploaded(f.tender, "superseded-drawing.pdf", []byte("%PDF-1.4 drawing rev A"), "drawings")
	id, doc := v["version_id"].(string), v["document_id"].(string)
	path := f.path("documents", doc, "versions", id)
	e2eEventually(t, 30*time.Second, "the worker's encryption loop encrypts the version", func() bool {
		return e2eSuite.db.count(t, `SELECT count(*) FROM document_version WHERE tenant_id = $1 AND id = $2 AND encrypted_at IS NOT NULL`,
			tn.id, id) == 1
	})

	tn.keyed(tn.admin, http.MethodDelete, path, map[string]any{"reason": "filed in error"}).ok(t, http.StatusOK)
	tn.keyed(tn.admin, http.MethodPost, path+"/restore", nil).ok(t, http.StatusOK)
	assert.Equal(t, 0, e2eSuite.db.count(t, `SELECT count(*) FROM document_version WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NOT NULL`,
		tn.id, id), "the restore undoes the deletion")
	tn.keyed(tn.admin, http.MethodDelete, path, map[string]any{"reason": "superseded"}).ok(t, http.StatusOK)

	var key, objectVersion string
	e2eSuite.db.scan(t, `SELECT object_key, object_version_id FROM document_version WHERE tenant_id = $1 AND id = $2`,
		[]any{tn.id, id}, &key, &objectVersion)
	e2eSuite.db.exec(t, `UPDATE document_version SET deleted_at = now() - interval '2 minutes', purge_due_at = now() - interval '1 minute' WHERE tenant_id = $1 AND id = $2`, tn.id, id)
	e2eRunJob(t, "document_purge", nil)
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM document_version WHERE tenant_id = $1 AND id = $2 AND purged_at IS NOT NULL`,
		tn.id, id), "the reconciler purges the version whose retention ended")
	_, err := e2eSuite.infra.s3.HeadObject(context.Background(), &s3.HeadObjectInput{
		Bucket: aws.String(e2eDocuments), Key: aws.String(key), VersionId: aws.String(objectVersion),
	})
	var refused *awshttp.ResponseError
	require.ErrorAs(t, err, &refused, "the purge removes the encrypted object version")
	assert.Contains(t, []int{http.StatusNotFound, http.StatusBadRequest}, refused.HTTPStatusCode(), "the store no longer knows the version")
	assert.Subset(t, e2eSuite.db.strings(t, `SELECT entry_type FROM evidence_log WHERE tenant_id = $1 ORDER BY entry_type`, tn.id),
		[]string{"DocumentVersionDeleted", "DocumentVersionRestored", "DocumentVersionPurged"})
	tn.published("TenderDocumentDeleted", "TenderDocumentRestored", "TenderDocumentPurged")
}

// state reads a Tender's state through the API.
func (tn *e2eTenant) state(tender string) string {
	tn.t.Helper()
	return tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+tender, nil).ok(tn.t, http.StatusOK).JSON(tn.t)["state"].(string)
}

// e2eDBNow is the database's clock as RFC 3339, so a time the server checks against a row's time comes from one clock.
func e2eDBNow(t *testing.T) string {
	t.Helper()
	return e2eSuite.db.text(t, `SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`)
}
