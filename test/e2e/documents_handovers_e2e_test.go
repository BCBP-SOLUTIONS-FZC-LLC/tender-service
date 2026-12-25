//go:build e2e

package e2e_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// intake calls an internal route as the email intake service.
func (tn *e2eTenant) intake(path string, body any) *e2eResponse {
	tn.t.Helper()
	h := http.Header{}
	h.Set("x-tenant-id", tn.id.String())
	h.Set("x-user-id", "iam-system")
	h.Set("x-tenant-roles", "iam-system")
	h.Set("x-forwarded-client-cert", "URI=spiffe://tender-app/email-ingestion-service")
	return e2eSend(tn.t, h, http.MethodPost, e2eSuite.server.base+"/api/v1/internal/tenants/"+tn.id.String()+path, body)
}

func e2eFileFields(name string, content []byte) map[string]any {
	sum := sha256.Sum256(content)
	return map[string]any{"name": name, "size_bytes": len(content), "media_type": "application/pdf", "sha256": hex.EncodeToString(sum[:])}
}

// put sends the bytes to a presigned slot and answers its upload id.
func (tn *e2eTenant) put(slots *e2eResponse, content []byte) string {
	tn.t.Helper()
	slot := slots.ok(tn.t, http.StatusOK).JSON(tn.t)["slots"].([]any)[0].(map[string]any)
	h := http.Header{}
	if headers, ok := slot["required_headers"].(map[string]any); ok {
		for k, v := range headers {
			h.Set(k, fmt.Sprint(v))
		}
	}
	got := e2eSend(tn.t, h, http.MethodPut, slot["put_url"].(string), content)
	require.Equal(tn.t, http.StatusOK, got.Status, "staging put: %s", got.Body)
	return slot["upload_id"].(string)
}

func (tn *e2eTenant) attachment(name string, content []byte) map[string]any {
	tn.t.Helper()
	file := e2eFileFields(name, content)
	asked := maps.Clone(file)
	asked["client_file_id"] = name
	file["upload_id"] = tn.put(tn.intake("/document-upload-slots", map[string]any{"files": []any{asked}}), content)
	file["mail_path"] = []any{}
	return file
}

func e2eMail(sender string, attachments, links []any) map[string]any {
	return map[string]any{
		"message_ref": uuid.NewString(), "received_at": "2026-05-01T09:00:00Z", "sender": sender, "sender_check": "passed",
		"subject": "Harbour enquiry", "message_text": "Please bid", "text_truncated": false, "unreadable": false,
		"mail_kind": "new_enquiry", "mail_kind_source": "rule", "attachments": append([]any{}, attachments...), "left_out": []any{},
		"left_out_more_count": 0, "links": append([]any{}, links...), "links_more_count": 0,
	}
}

func (tn *e2eTenant) versionsOf(handover string) []string {
	tn.t.Helper()
	return e2eSuite.db.strings(tn.t, `SELECT id::text FROM document_version WHERE tenant_id = $1 AND handover_id = $2 ORDER BY id`,
		tn.id, handover)
}

// file answers the served route of a filed version.
func (tn *e2eTenant) file(version any) e2eFile {
	tn.t.Helper()
	var tender, document string
	e2eSuite.db.scan(tn.t, `SELECT tender_id::text, document_id::text FROM document_version WHERE tenant_id = $1 AND id = $2`,
		[]any{tn.id, version}, &tender, &document)
	return e2eFile{tn: tn, tender: tender, document: document, version: version.(string)}
}

// TestTheMailOfAKnownContactIsFiledAndItsRepeatAnswersTheSame walks a delivery filed to a Tender, its repeat and an
// infected attachment of the same mail (LLD §7.1.15, §7.2.22).
func TestTheMailOfAKnownContactIsFiledAndItsRepeatAnswersTheSame(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	client := uuid.New()
	e2eSuite.db.exec(t, `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 0)`, client, tn.id)
	tn.fake.contact("buyer@client.example", client)
	mark := uuid.NewString()
	clean, infected := []byte("a mailed drawing "+mark), []byte(e2eEicar+mark)
	mail := e2eMail("buyer@client.example",
		[]any{tn.attachment("drawing.pdf", clean), tn.attachment("offer.pdf", infected)}, nil)

	got := tn.intake("/document-handovers", mail).ok(t, http.StatusCreated).JSON(t)

	require.Equal(t, "new_tender", got["state"])
	again := tn.intake("/document-handovers", mail).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, got["handover_id"], again["handover_id"])
	assert.Equal(t, got["tender_id"], again["tender_id"])
	assert.Equal(t, true, again["duplicate"])
	versions := tn.versionsOf(got["handover_id"].(string))
	require.Len(t, versions, 2)
	for _, id := range versions {
		f := tn.file(id)
		if e2eSuite.db.text(t, `SELECT name FROM document_version WHERE tenant_id = $1 AND id = $2`, tn.id, id) == "drawing.pdf" {
			f.opens(clean)
			continue
		}
		f.waits("infected")
		f.isBlocked()
	}
	tn.published("TenderReceived", "TenderDocumentQuarantined")
}

// TestAHeldMailIsDecidedAndItsLinksAreResolved walks a held delivery: one link resolved by a person's upload, one marked
// not needed, and the decision that files everything under a Tender (LLD §5.2.1.5, §7.1.17).
func TestAHeldMailIsDecidedAndItsLinksAreResolved(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	mark := uuid.NewString()
	attached, downloaded := []byte("a mailed bill "+mark), []byte("downloaded from the link "+mark)
	link := func(path string) map[string]any {
		return map[string]any{"url": "https://files.example/" + path, "text": path, "result": "needs_download", "reason": "folder"}
	}
	got := tn.intake("/document-handovers",
		e2eMail("stranger@example.com", []any{tn.attachment("boq.pdf", attached)}, []any{link("a"), link("b")})).
		ok(t, http.StatusCreated).JSON(t)
	require.Equal(t, "held", got["state"])
	id := got["handover_id"].(string)
	base := "/api/v1/handovers/" + id
	tn.published("TenderMailLinksPending")

	file := e2eFileFields("downloaded.pdf", downloaded)
	asked := maps.Clone(file)
	asked["client_file_id"] = "1"
	file["upload_id"] = tn.put(tn.call(tn.admin, http.MethodPost, base+"/links/1/upload-urls", map[string]any{"files": []any{asked}}),
		downloaded)
	recorded := tn.keyed(tn.admin, http.MethodPost, base+"/links/1/files", map[string]any{"items": []any{file}}).
		ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "uploaded", recorded["link"].(map[string]any)["state"])
	marked := tn.call(tn.admin, http.MethodPut, base+"/links/2/state", map[string]any{"state": "not_needed"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "not_needed", marked["state"])

	tender := tn.accepted("Harbour works")
	decided := tn.keyed(tn.admin, http.MethodPost, base+"/match", map[string]any{"decision": "attach", "tender_id": tender}).
		ok(t, http.StatusOK).JSON(t)

	assert.EqualValues(t, 2, decided["versions_filed"])
	for _, version := range tn.versionsOf(id) {
		content := attached
		if e2eSuite.db.text(t, `SELECT name FROM document_version WHERE tenant_id = $1 AND id = $2`, tn.id, version) == "downloaded.pdf" {
			content = downloaded
		}
		tn.file(version).opens(content)
	}
	detail := tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+tender, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, []any{map[string]any{"handover_id": id, "outstanding_link_count": float64(0)}}, detail["mail_links"])
}
