//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestExtractionTriggers(t *testing.T) {
	e := newVersionsEnv(t)
	ent := &fixedEntitlements{state: "active"}
	trigger := svclc.NewExtractionTrigger(pglc.NewStore(tenantPool(t, postgres.RoleApp)), ent, 5*time.Minute)
	e.tenders.WithExtractions(trigger)
	e.vers.WithExtractions(trigger)
	ctx := context.Background()
	clear := func(tender uuid.UUID) {
		_, err := admin(t).Exec(ctx, `UPDATE tender SET kti_extraction_due_at = NULL, kti_extraction_requested_at = NULL WHERE id = $1`, tender)
		require.NoError(t, err)
	}
	accept := func(tender uuid.UUID) {
		_, _, err := e.tenders.Accept(e.ctx, e.id, e.key(), tender, nil)
		require.NoError(t, err)
	}

	tid := e.tender(t)
	assert.Nil(t, extractionOf(t, tid).Due, "recording a Tender asks for nothing")
	accept(tid)
	assert.NotNil(t, extractionOf(t, tid).Due, "accepting a Tender asks for an extraction")

	v := e.record(t, tid, "itt.pdf", []byte("invitation"))
	clear(tid)
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	assert.NotNil(t, extractionOf(t, tid).Due, "a deletion on a live Tender asks for an extraction")

	dst := e.tender(t)
	w := e.record(t, tid, "boq.pdf", []byte("quantities"))
	clear(tid)
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), tid, w.DocumentID, w.ID, dst, "")
	require.NoError(t, err)
	assert.NotNil(t, extractionOf(t, tid).Due, "a move asks for the source Tender")
	assert.Nil(t, extractionOf(t, dst).Due, "and not for the target")

	ent.state = "suspended"
	other := e.tender(t)
	accept(other)
	assert.Nil(t, extractionOf(t, other).Due, "a suspended tenant's trigger sets no due time")
}
