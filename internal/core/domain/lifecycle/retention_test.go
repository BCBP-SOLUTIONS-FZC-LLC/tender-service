package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestPurgedEntryHasAShapeAndCanonicalCounts(t *testing.T) {
	tender := uuid.New()
	facts := PurgedFacts(tender, map[string]int64{"tender": 1, "document_version": 3})
	fields, ok := evidence.Shape(EntryTenderPurged)
	require.True(t, ok)
	assert.Equal(t, []string{"counts", "tender_id"}, fields)
	d := evidence.Draft{
		ID: uuid.New(), TenantID: uuid.New(), ChainKey: uuid.New(), OccurredAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), EntryType: EntryTenderPurged,
		Actor: evidence.JobActor("retention_purge"), Payload: facts,
	}
	_, err := evidence.Seal(d, evidence.Head{LastHash: evidence.ZeroHash})
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"tender_id": tender}, PurgedEvent(tender))
}
