//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (r *e2eResponse) refused(t *testing.T, status int, code string) {
	t.Helper()
	require.Equal(t, status, r.Status, "body: %s", r.Body)
	assert.Equal(t, code, r.JSON(t)["errorCode"])
}

// e2eFileProfile makes the compiled offer a native-file Deliverable: it names no outline skeleton.
func e2eFileProfile() string {
	return strings.Replace(e2eProfile, `"skeletons":{"design_build":"offer_db"}`, `"skeletons":{}`, 1)
}

type e2eDeliverableFile struct {
	tn *e2eTenant
	f  e2eFlow
	id string
}

// filed uploads a file of the offer Deliverable to its staging URL and records it, as its preparator does.
func (tn *e2eTenant) filed(f e2eFlow, content []byte) e2eDeliverableFile {
	tn.t.Helper()
	prep := f.team.preparator
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	slot := tn.keyed(prep, http.MethodPost, f.path("deliverables", f.deliverable, "file-upload-urls"), map[string]any{
		"file_name": "offer.pdf", "media_type": "application/pdf", "size_bytes": len(content), "sha256": digest,
	}).ok(tn.t, http.StatusCreated).JSON(tn.t)
	h := http.Header{}
	for k, v := range slot["headers"].(map[string]any) {
		h.Set(k, fmt.Sprint(v))
	}
	put := e2eSend(tn.t, h, http.MethodPut, slot["url"].(string), content)
	require.Equal(tn.t, http.StatusOK, put.Status, "staging put: %s", put.Body)
	got := tn.keyed(prep, http.MethodPut, f.path("deliverables", f.deliverable, "file"), map[string]any{
		"upload_id": slot["upload_id"], "sha256": digest, "section_record_version": tn.version(prep, f.path("sections", f.section)),
	}).ok(tn.t, http.StatusCreated).JSON(tn.t)
	return e2eDeliverableFile{tn: tn, f: f, id: got["id"].(string)}
}

func (d e2eDeliverableFile) path(parts ...string) string {
	return d.f.path(append([]string{"sections", d.f.section, "versions", d.id}, parts...)...)
}

func (d e2eDeliverableFile) content() *e2eResponse {
	d.tn.t.Helper()
	return d.tn.call(d.f.team.preparator, http.MethodGet, d.path("content"), nil)
}

func (d e2eDeliverableFile) column(name string) string {
	d.tn.t.Helper()
	return e2eSuite.db.text(d.tn.t, `SELECT coalesce(`+name+`::text, '') FROM content_version WHERE tenant_id = $1 AND id = $2`, d.tn.id, d.id)
}

func (d e2eDeliverableFile) waits(state string) {
	d.tn.t.Helper()
	e2eEventually(d.tn.t, 3*time.Minute, "the file version is "+state, func() bool { return d.column("scan_state") == state })
}

func (d e2eDeliverableFile) opens(content []byte) {
	d.tn.t.Helper()
	d.waits("clean")
	got := d.content().ok(d.tn.t, http.StatusOK)
	assert.Equal(d.tn.t, content, got.Body)
	assert.Equal(d.tn.t, "application/pdf", got.Header.Get("Content-Type"))
	assert.Equal(d.tn.t, "attachment; filename=offer.pdf", got.Header.Get("Content-Disposition"))
}

func (d e2eDeliverableFile) refused(code string) {
	d.tn.t.Helper()
	d.content().refused(d.tn.t, http.StatusConflict, code)
	d.tn.call(d.f.team.preparator, http.MethodGet, d.path(), nil).refused(d.tn.t, http.StatusConflict, code)
}

// storedSealed asserts that the object at the version's key is not the plain file.
func (d e2eDeliverableFile) storedSealed(plain []byte) {
	d.tn.t.Helper()
	out, err := e2eSuite.infra.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e2eDocuments), Key: aws.String(d.column("object_key"))})
	require.NoError(d.tn.t, err)
	stored, err := io.ReadAll(out.Body)
	require.NoError(d.tn.t, err)
	require.NoError(d.tn.t, out.Body.Close())
	assert.False(d.tn.t, bytes.Contains(stored, plain), "the stored object holds no plain bytes")
}

// noPlainCopy waits until no version of any object is left under the tenant's staging prefix.
func (tn *e2eTenant) noPlainCopy() {
	tn.t.Helper()
	e2eEventually(tn.t, time.Minute, "nothing is left in staging", func() bool {
		out, err := e2eSuite.infra.s3.ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{
			Bucket: aws.String(e2eDocuments), Prefix: aws.String("staging/tenants/" + tn.id.String() + "/"),
		})
		require.NoError(tn.t, err)
		return len(out.Versions) == 0
	})
}

// TestADeliverableFileIsUsedOnlyOnceScannedCleanAndEncrypted walks a clean file of a native-file Deliverable through the
// scan, the encryption, the download, the review and the render, twice with the same bytes (LLD §7.2.19, §7.2.22, §7.3.7).
func TestADeliverableFileIsUsedOnlyOnceScannedCleanAndEncrypted(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eFileProfile())
	f := tn.prepared("Deliverable file " + uuid.NewString())
	content := []byte("%PDF-1.7 a signed offer " + uuid.NewString())

	first := tn.filed(f, content)
	first.opens(content)
	first.storedSealed(content)
	again := tn.filed(f, content)
	again.opens(content)
	again.storedSealed(content)
	tn.noPlainCopy()

	other := e2eNewTenant(t, e2eFileProfile())
	got := other.call(other.admin, http.MethodGet, again.path("content"), nil)
	assert.Equal(t, http.StatusNotFound, got.Status, "%s", got.Body)

	prep := f.team.preparator
	moved := tn.keyed(prep, http.MethodPost, f.path("deliverables", f.deliverable, "review-submission"),
		map[string]any{"record_version": tn.version(prep, f.path("deliverables", f.deliverable))}).ok(t, http.StatusOK).JSON(t)
	require.Equal(t, "in_review", moved["state"])
	tn.reviewed(f, again.id)
	rendered := tn.keyed(f.team.approver, http.MethodPost, f.path("deliverables", f.deliverable, "artifacts"), nil).ok(t, http.StatusCreated).JSON(t)
	sealedFrom := tn.call(tn.admin, http.MethodGet, f.path("artifacts", rendered["id"].(string), "content"), nil).ok(t, http.StatusOK)
	assert.Equal(t, content, sealedFrom.Body, "the native artifact is served decrypted")
}

// TestABlockedDeliverableFileIsNeverServed covers an infected and a password-protected file (LLD §7.2.22 step 7).
func TestABlockedDeliverableFileIsNeverServed(t *testing.T) {
	t.Parallel()
	mark := uuid.NewString()
	for state, content := range map[string]string{
		"infected":    e2eEicar + mark,
		"unscannable": "SCAN-STUB:unscannable:password_protected " + mark,
	} {
		t.Run(state, func(t *testing.T) {
			tn := e2eNewTenant(t, e2eFileProfile())
			f := tn.prepared("Blocked " + state + " " + mark)
			d := tn.filed(f, []byte(content))
			d.waits(state)
			d.refused("DOCUMENT_BLOCKED")
			prep := f.team.preparator
			tn.keyed(prep, http.MethodPost, f.path("deliverables", f.deliverable, "review-submission"),
				map[string]any{"record_version": tn.version(prep, f.path("deliverables", f.deliverable))}).refused(t, http.StatusConflict, "DOCUMENT_BLOCKED")
			tn.published("TenderDocumentQuarantined")
			tn.noPlainCopy()
		})
	}
}

// TestAnInfectedAnswerClosesADeliverableFileThatWasClean sends the late answer only an infected verdict may give
// (LLD §7.2.22 steps 6 and 9).
func TestAnInfectedAnswerClosesADeliverableFileThatWasClean(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eFileProfile())
	content := []byte("a signature found later " + uuid.NewString())
	d := tn.filed(tn.prepared("Late signature on a Deliverable"), content)
	d.opens(content)

	request := d.column("scan_request_id")
	// The request names the staging key of the upload, not of the version.
	objectKey := e2eSuite.db.text(t, `SELECT object_key FROM scan_request WHERE tenant_id = $1 AND request_id = $2`, tn.id, request)
	tn.event("QUEUE_URL_DOCUMENTSCAN", "DocumentScanCompleted", uuid.MustParse(request), map[string]any{
		"request_id": request, "object_key": objectKey,
		"object_version_id": d.column("scan_object_version_id"), "sha256": d.column("content_hash"), "verdict": "infected",
		"reason": "malware_found", "threats": []string{"Late.Test"}, "engine": "stub", "scanned_at": e2eDBNow(t),
	})

	d.waits("infected")
	d.refused("DOCUMENT_BLOCKED")
}

// TestADeliverableFileWaitsThroughAScanServiceOutage takes the scan service down and brings it back. It does not run
// in parallel, since the switch is the stack's.
func TestADeliverableFileWaitsThroughAScanServiceOutage(t *testing.T) {
	outage := func(down bool) {
		got := e2eSend(t, http.Header{}, http.MethodPut, e2eSuite.scanStub.base+"/control/unavailable",
			[]byte(map[bool]string{true: `{"unavailable":true}`, false: `{"unavailable":false}`}[down]))
		require.Equal(t, http.StatusNoContent, got.Status, "%s", got.Body)
	}
	tn := e2eNewTenant(t, e2eFileProfile())
	f := tn.prepared("Scan outage on a Deliverable")
	content := []byte("filed during an outage " + uuid.NewString())
	outage(true)
	t.Cleanup(func() { outage(false) })
	d := tn.filed(f, content)
	e2eEventually(t, 30*time.Second, "the job has tried to send the request", func() bool {
		return d.column("scan_next_attempt_at") != ""
	})
	d.refused("DOCUMENT_SCAN_PENDING")
	prep := f.team.preparator
	tn.keyed(prep, http.MethodPost, f.path("deliverables", f.deliverable, "review-submission"),
		map[string]any{"record_version": tn.version(prep, f.path("deliverables", f.deliverable))}).refused(t, http.StatusConflict, "DOCUMENT_SCAN_PENDING")

	outage(false)

	d.opens(content)
}
