//go:build e2e

package e2e_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLifecycleTenderThroughTheRunningServer files, edits, classifies and accepts a Tender through the server, binds
// and assigns the bid-preparation workflow, which starts an instance at the Workflow Engine and creates the profile's
// Deliverable, holds and resumes the Tender, which pauses and resumes the instance, and records the instance status the
// engine reports on the worker's queue.
func TestLifecycleTenderThroughTheRunningServer(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	people := tn.team()

	created := tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders", map[string]any{
		"title": "Harbour works", "client_reference": "ITT-42", "estimated_value": "1250000.00", "estimated_value_currency": "AED",
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "received", created["state"])
	id := created["id"].(string)
	path := "/api/v1/tenders/" + id

	edited := tn.call(tn.admin, http.MethodPatch, path, map[string]any{"record_version": created["record_version"], "title": "Harbour works, phase 1"}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Harbour works, phase 1", edited["title"])
	tn.call(tn.admin, http.MethodPut, path+"/classification", map[string]any{"regime": "public", "structure": "design_build"}).ok(t, http.StatusOK)
	accepted := tn.keyed(tn.admin, http.MethodPost, path+"/acceptance", map[string]any{"note": "within our scope"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "assessing", accepted["state"])

	stage := tn.assign(id, people)
	instance, ok := tn.fake.instanceOf(uuid.MustParse(stage))
	require.True(t, ok, "the assignment starts an instance at the engine with the Stage as its business key")
	steps := tn.call(tn.admin, http.MethodGet, path+"/workflows/"+stage+"/steps", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, steps, 1)
	assert.Equal(t, "Eng/Prep", steps[0]["node_key"])
	deliverables := tn.call(tn.admin, http.MethodGet, path+"/deliverables", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, deliverables, 1, "the profile's bid-preparation Deliverable")
	assert.Equal(t, "offer", deliverables[0]["deliverable_key"])

	held := tn.keyed(tn.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "client asked"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "on_hold", held["tender"].(map[string]any)["state"])
	e2eEventually(t, 30*time.Second, "the engine receives the pause", func() bool {
		_, signals := tn.fake.instanceStatus(instance)
		return slices.Contains(signals, "pause")
	})
	tn.event("QUEUE_URL_WF_WORKFLOW", "WorkflowInstancePaused", uuid.MustParse(id), map[string]any{
		"workflow_instance_id": instance, "subject_id": id, "business_key": stage,
	})
	e2eEventually(t, 30*time.Second, "the worker records the paused instance", func() bool {
		return e2eSuite.db.text(t, `SELECT coalesce(engine_status, '') FROM stage WHERE tenant_id = $1 AND id = $2`, tn.id, stage) == "paused"
	})

	resumed := tn.keyed(tn.admin, http.MethodPost, path+"/resume", map[string]any{"reason": "client is ready"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "assessing", resumed["tender"].(map[string]any)["state"])
	e2eEventually(t, 30*time.Second, "the engine receives the resume", func() bool {
		_, signals := tn.fake.instanceStatus(instance)
		return slices.Contains(signals, "resume")
	})
	got := tn.call(tn.admin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Harbour works, phase 1", got["title"])
	assert.Equal(t, "public", got["regime"])
	tn.published("TenderReceived", "TenderClassified", "TenderAccepted", "TenderDeliverableChanged", "TenderHeld", "TenderResumed")
	assert.Empty(t, tn.fake.unhandledCalls())
}
