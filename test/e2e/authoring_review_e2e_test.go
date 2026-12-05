//go:build e2e

package e2e_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAuthoringDraftSubmitAndReviewThroughTheRunningServer drafts the Technical offer's Section as the holder of the
// preparation step, submits it and the Deliverable for review, which completes the step at the Workflow Engine and
// hands the review step to the reviewer, comments on the Section and approves it at tier 2.
func TestAuthoringDraftSubmitAndReviewThroughTheRunningServer(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	f := tn.prepared("Desalination plant")
	instance, ok := tn.fake.instanceOf(uuid.MustParse(f.stage))
	require.True(t, ok)

	version := tn.drafted(f, "Scope of works: intake, pre-treatment and reverse osmosis trains.")
	_, node, open := tn.fake.openTask(instance)
	require.True(t, open)
	assert.Equal(t, "Eng/Review", node, "the review submission completed the preparation step at the engine")
	work := tn.call(f.team.reviewer, http.MethodGet, "/api/v1/deliverable-work-items?step=review", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, work, 1, "the reviewer holds the review step of the Deliverable")
	assert.Equal(t, f.deliverable, work[0]["deliverable_id"])
	text := tn.call(f.team.reviewer, http.MethodGet, f.path("sections", f.section, "versions", version), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Scope of works: intake, pre-treatment and reverse osmosis trains.", text["content"], "the stored version decrypts")

	comment := tn.call(f.team.reviewer, http.MethodPost, f.path("sections", f.section, "comments"), map[string]any{
		"content_version_id": version, "body": "Name the membrane supplier.",
	}, "Idempotency-Key", uuid.NewString()).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "Name the membrane supplier.", comment["body"])

	done := tn.reviewed(f, version)
	assert.Equal(t, "completed", done["step_action"], "the tier 2 approval completes the review step")
	_, node, open = tn.fake.openTask(instance)
	require.True(t, open)
	assert.Equal(t, "Eng/Approve", node)
	section := tn.call(tn.admin, http.MethodGet, f.path("sections", f.section), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "in_review", section["state"], "the Section waits for its tier 3 approval")
	require.Len(t, section["outcomes"], 1)
	assert.Equal(t, "awaiting_approval", done["deliverable_state"], "the approve node makes the Deliverable await approval")

	tn.published("TenderSectionSubmitted", "TenderSectionReviewed")
	assert.Subset(t, e2eSuite.db.strings(t, `SELECT entry_type FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2 ORDER BY entry_type`,
		tn.id, f.tender), []string{"ContentSubmitted", "CommentAdded", "ReviewRecorded", "DeliverableMoved"})
	assert.Empty(t, tn.fake.unhandledCalls())
}
