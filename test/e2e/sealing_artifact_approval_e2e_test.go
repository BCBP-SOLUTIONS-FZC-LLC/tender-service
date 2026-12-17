//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/pades"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSealingDecisionAndApprovalThroughTheRunningServer takes the bid decision, sealed at creation with the tenant's
// OpenBao sealing key and a token of the timestamp authority, which activates the Tender; then approves the reviewed
// Technical offer, which seals its rendered PDF as PAdES-B-LT (checked offline with the library's verifier), stores it
// under the artifact bucket's object lock and completes the approval step at the Workflow Engine.
func TestSealingDecisionAndApprovalThroughTheRunningServer(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	f := tn.prepared("Ring road interchange")

	decision := tn.keyed(tn.admin, http.MethodPost, f.path("decisions"), map[string]any{
		"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline.",
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "sealed", decision["state"], "a decision with no approval slot is sealed at creation")
	assert.NotEmpty(t, decision["canonical_hash"])
	assert.EqualValues(t, 1, decision["seal_key_version"], "the tenant's first sealing key version signed it")
	assert.Equal(t, "active", tn.call(tn.admin, http.MethodGet, f.path(), nil).ok(t, http.StatusOK).JSON(t)["state"])

	version := tn.drafted(f, "Scope: two flyovers and four slip roads for شركة الطرق الحديثة.\nيشمل العمل جسرين وأربعة طرق فرعية بقيمة 1,250,000 درهم.")
	tn.reviewed(f, version)
	approved := tn.approved(f)
	assert.Equal(t, "sealed", approved["state"])
	content := tn.call(tn.admin, http.MethodGet, f.path("artifacts", approved["artifact_id"].(string), "content"), nil).ok(t, http.StatusOK)
	assert.Equal(t, "application/pdf", content.Header.Get("Content-Type"))
	assert.True(t, bytes.Contains(content.Body, []byte("/ByteRange")), "the sealed PDF carries its PAdES signature")
	verified, err := e2eSuite.verifier.VerifyPDF(context.Background(), tn.id, 1, content.Body)
	require.NoError(t, err, "the library verifies the stored PDF offline against the signing and timestamp trust bundles")
	assert.Equal(t, pades.LevelBLT, verified.Level, "the augmenter added the revocation evidence")
	instance, _ := tn.fake.instanceOf(uuid.MustParse(f.stage))
	status, _ := tn.fake.instanceStatus(instance)
	assert.Equal(t, "COMPLETED", status, "the approval completed the last step at the engine")
	require.Equal(t, "approved", tn.call(tn.admin, http.MethodGet, f.path("deliverables", f.deliverable), nil).ok(t, http.StatusOK).JSON(t)["state"])

	tn.published("TenderDecisionRecorded", "TenderActivated", "TenderDeliverableApproved")
	assert.Empty(t, tn.fake.unhandledCalls())
}

// The approver signs the document in the company's own layout: the template of the profile is read, filled, converted and
// sealed, and the artifact names its version.
func TestApprovalSealsTheDocumentInTheCompanysTemplate(t *testing.T) {
	t.Parallel()
	template := e2eWordTemplate(t, "{{document.title}} version {{document.version}} for {{tender.title}}")
	sum := sha256.Sum256(template)
	tn := e2eNewTenant(t, strings.Replace(e2eProfile, `"taxonomy":`, `"rendering_templates":{"templates":[
		{"template_id":"offer","version":"4","name":"Offer","sha256":"`+hex.EncodeToString(sum[:])+`"}],"defaults":{"offer":"offer"}},
		"taxonomy":`, 1))
	tn.fake.serveTemplate("offer", "4", template)
	title := "Harbour bridge " + uuid.NewString()
	f := tn.prepared(title)
	tn.keyed(tn.admin, http.MethodPost, f.path("decisions"), map[string]any{
		"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline.",
	}).ok(t, http.StatusCreated)
	version := tn.drafted(f, "Two flyovers for شركة الطرق الحديثة.")
	tn.reviewed(f, version)

	approved := tn.approved(f)

	artifact := f.path("artifacts", approved["artifact_id"].(string))
	assert.Equal(t, "offer@4", tn.call(tn.admin, http.MethodGet, artifact, nil).ok(t, http.StatusOK).JSON(t)["rendering_template"])
	assert.True(t, e2eSuite.fakes.convertedWith("Technical offer version 1 for "+title, "Scope", "Two flyovers for شركة الطرق الحديثة."))
	content := tn.call(tn.admin, http.MethodGet, artifact+"/content", nil).ok(t, http.StatusOK)
	_, err := e2eSuite.verifier.VerifyPDF(context.Background(), tn.id, 1, content.Body)
	require.NoError(t, err)
	assert.Empty(t, tn.fake.unhandledCalls())
}
