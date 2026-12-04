package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestRestoreFactsFitTheEntryShape(t *testing.T) {
	point := time.Date(2026, 12, 3, 10, 0, 0, 500, time.FixedZone("x", 3600))
	facts := RestoreFacts(point, []string{"serial-1"})
	assert.Equal(t, "2026-12-03T09:00:00.0000005Z", facts["restore_point"], "UTC, so a rerun names the same text")
	d := evidence.Draft{
		ID: uuid.New(), TenantID: uuid.New(), ChainKey: uuid.New(), OccurredAt: point, EntryType: EntryRestoreApplied,
		Actor: evidence.JobActor("restore_reconciliation"), Payload: facts,
	}
	require.NoError(t, evidence.Validate(d))
	assert.Empty(t, RestoreFacts(point, nil)["superseded_anchors"])
}

func TestInstanceStatusText(t *testing.T) {
	assert.Equal(t, EngineStatusRunning, InstanceStatusText(InstanceRunning))
	assert.Equal(t, EngineStatusPaused, InstanceStatusText(InstancePaused))
	assert.Equal(t, EngineStatusDegraded, InstanceStatusText(InstanceDegraded))
	assert.Equal(t, EngineStatusFailed, InstanceStatusText(InstanceFailed))
	assert.Equal(t, EngineStatusRunning, InstanceStatusText(InstanceCompleted))
}
