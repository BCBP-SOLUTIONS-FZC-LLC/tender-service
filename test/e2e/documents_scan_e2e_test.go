//go:build e2e

package e2e_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// e2eEicar is the antivirus test file, in two parts so that no scanner of this repository reads it as a threat.
const e2eEicar = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-` + `ANTIVIRUS-TEST-FILE!$H+H*`

type e2eFile struct {
	tn                        *e2eTenant
	tender, document, version string
}

func (tn *e2eTenant) received(tender, name string, content []byte) e2eFile {
	tn.t.Helper()
	v := tn.uploaded(tender, name, content, "")
	return e2eFile{tn: tn, tender: tender, document: v["document_id"].(string), version: v["version_id"].(string)}
}

func (f e2eFile) content() *e2eResponse {
	f.tn.t.Helper()
	return f.tn.call(f.tn.admin, http.MethodGet,
		"/api/v1/tenders/"+f.tender+"/documents/"+f.document+"/versions/"+f.version+"/content", nil)
}

// waits asserts, on every read until the file reaches the state, that the route serves nothing that is not clean.
func (f e2eFile) waits(state string) {
	f.tn.t.Helper()
	e2eEventually(f.tn.t, 3*time.Minute, "the version is "+state, func() bool {
		got := e2eSuite.db.text(f.tn.t, `SELECT scan_state::text FROM document_version WHERE tenant_id = $1 AND id = $2`, f.tn.id, f.version)
		if got == "pending" {
			assert.Equal(f.tn.t, http.StatusConflict, f.content().Status)
		}
		return got == state
	})
}

// opens waits for the file to be served: it is clean and then encrypted.
func (f e2eFile) opens(content []byte) {
	f.tn.t.Helper()
	f.waits("clean")
	var got *e2eResponse
	e2eEventually(f.tn.t, 30*time.Second, "the clean version is served", func() bool {
		got = f.content()
		return got.Status == http.StatusOK
	})
	assert.Equal(f.tn.t, content, got.Body)
}

func (f e2eFile) isBlocked() {
	f.tn.t.Helper()
	got := f.content()
	require.Equal(f.tn.t, http.StatusConflict, got.Status, "%s", got.Body)
	assert.Equal(f.tn.t, "DOCUMENT_BLOCKED", got.JSON(f.tn.t)["errorCode"])
}

// TestAReceivedFileIsServedOnlyOnceItIsScannedClean drives the worker's scan job and the queue of the answers against the
// scan stub: a clean file is served, the same file again with it, an infected and a password-protected one never, and
// another tenant sees none of them (LLD §7.2.22).
func TestAReceivedFileIsServedOnlyOnceItIsScannedClean(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	tender := tn.accepted("Scanned files")
	mark := uuid.NewString()

	clean := []byte("a plain drawing " + mark)
	first := tn.received(tender, "drawing.pdf", clean)
	again := tn.received(tender, "drawing-copy.pdf", clean)
	infected := tn.received(tender, "offer.pdf", []byte(e2eEicar+mark))
	locked := tn.received(tender, "locked.pdf", []byte("SCAN-STUB:unscannable:password_protected "+mark))

	first.opens(clean)
	again.opens(clean)
	infected.waits("infected")
	infected.isBlocked()
	locked.waits("unscannable")
	locked.isBlocked()
	tn.published("TenderDocumentQuarantined")

	other := e2eNewTenant(t, e2eProfile)
	got := other.call(other.admin, http.MethodGet,
		"/api/v1/tenders/"+tender+"/documents/"+first.document+"/versions/"+first.version+"/content", nil)
	assert.Equal(t, http.StatusNotFound, got.Status, "%s", got.Body)
}

// TestAnInfectedAnswerClosesAFileThatWasClean sends the late answer that only an infected verdict may still give
// (LLD §7.2.22 steps 6 and 9).
func TestAnInfectedAnswerClosesAFileThatWasClean(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	content := []byte("a signature found later " + uuid.NewString())
	f := tn.received(tn.accepted("Late signature"), "late.pdf", content)
	f.opens(content)
	read := func(column string) string {
		return e2eSuite.db.text(t, `SELECT `+column+`::text FROM document_version WHERE tenant_id = $1 AND id = $2`, tn.id, f.version)
	}

	request := read("scan_request_id")
	tn.event("QUEUE_URL_DOCUMENTSCAN", "DocumentScanCompleted", uuid.MustParse(request), map[string]any{
		"request_id": request, "object_key": "staging/tenants/" + tn.id.String() + "/" + f.version,
		"object_version_id": read("scan_object_version_id"), "sha256": read("content_hash"), "verdict": "infected",
		"reason": "malware_found", "threats": []string{"Late.Test"}, "engine": "stub", "scanned_at": e2eDBNow(t),
	})

	f.waits("infected")
	f.isBlocked()
}

// TestAFileWaitsThroughAScanServiceOutage takes the scan service down and brings it back: the file stays closed and
// is scanned by the repeated request (LLD §7.2.22 step 4). It does not run in parallel, since the switch is the stack's.
func TestAFileWaitsThroughAScanServiceOutage(t *testing.T) {
	outage := func(down bool) {
		got := e2eSend(t, http.Header{}, http.MethodPut, e2eSuite.scanStub.base+"/control/unavailable",
			[]byte(map[bool]string{true: `{"unavailable":true}`, false: `{"unavailable":false}`}[down]))
		require.Equal(t, http.StatusNoContent, got.Status, "%s", got.Body)
	}
	tn := e2eNewTenant(t, e2eProfile)
	tender := tn.accepted("Scan outage")
	content := []byte("uploaded during an outage " + uuid.NewString())
	outage(true)
	t.Cleanup(func() { outage(false) })
	f := tn.received(tender, "outage.pdf", content)
	e2eEventually(t, 30*time.Second, "the job has tried to send the request", func() bool {
		return e2eSuite.db.count(t, `SELECT count(*) FROM document_version
			WHERE tenant_id = $1 AND id = $2 AND scan_state = 'pending' AND scan_next_attempt_at IS NOT NULL`, tn.id, f.version) == 1
	})
	assert.Equal(t, http.StatusConflict, f.content().Status)

	outage(false)

	f.opens(content)
}
