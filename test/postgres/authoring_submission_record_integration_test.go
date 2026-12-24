//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestSealedInputsLeaveOutAbandonedDeliverablesAndPackages(t *testing.T) {
	e := newRegisterEnv(t)
	scope := e.section(t, "scope")
	live := e.insertGap(t, authoring.GapRequiredDocument, "live")
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), query, args...)
		require.NoError(t, err)
	}
	dead := uuid.New()
	exec(`INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected) VALUES ($1, $2, $3, 'required_fact', 'dead', $4, 'x')`,
		dead, e.id.TenantID, e.tender, scope)
	exec(`UPDATE section SET state = 'abandoned' WHERE id = $1`, scope)
	gone := uuid.New()
	exec(`INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id) VALUES ($1, $2, $3, 7, 'Dropped', $4)`,
		gone, e.id.TenantID, e.tender, uuid.New())
	exec(`UPDATE package SET state = 'abandoned', abandon_reason = 'by_user' WHERE id = $1`, gone)
	kept, dropped := uuid.New(), uuid.New()
	for id, pkg := range map[uuid.UUID]*uuid.UUID{kept: nil, dropped: &gone} {
		exec(`INSERT INTO clarification_item (id, tenant_id, tender_id, raised_by_department_id, round, package_id, protected)
			VALUES ($1, $2, $3, $4, 1, $5, 'x')`, id, e.id.TenantID, e.tender, uuid.New(), pkg)
	}

	in, err := e.svc.SealedInputs(e.ctx, e.id.TenantID, e.tender)

	require.NoError(t, err)
	var gaps, items []uuid.UUID
	for _, g := range in.Gaps {
		gaps = append(gaps, g.ID)
	}
	for _, i := range in.Items {
		items = append(items, i.ID)
	}
	assert.Contains(t, gaps, live.ID)
	assert.NotContains(t, gaps, dead, "a gap of an abandoned Deliverable is not open work of the Submission")
	assert.Equal(t, []uuid.UUID{kept}, items, "nor is an item of an abandoned Package (§7.3.20 step 12)")
}
