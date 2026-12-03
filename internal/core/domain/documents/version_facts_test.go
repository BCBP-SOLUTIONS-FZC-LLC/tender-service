package documents

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestRestoreRefused(t *testing.T) {
	now := time.Now()
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	reason := func(s string) *string { return &s }
	tests := []struct {
		name string
		v    Version
		want bool
	}{
		{"person before purge time", Version{DeletedReason: reason(ReasonPerson), PurgeDueAt: &future}, false},
		{"purge time passed", Version{DeletedReason: reason(ReasonPerson), PurgeDueAt: &past}, true},
		{"moved", Version{DeletedReason: reason(ReasonMoved), PurgeDueAt: &future}, true},
		{"foreign purge", Version{DeletedReason: reason(ReasonForeignPurge), PurgeDueAt: &future}, true},
		{"handover expired", Version{DeletedReason: reason("handover_expired"), PurgeDueAt: &future}, true},
		{"no reason", Version{PurgeDueAt: &future}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, RestoreRefused(tt.v, now)) })
	}
}

func TestVersionFactsFitTheirShapes(t *testing.T) {
	tender, target := uuid.New(), uuid.New()
	due := time.Now()
	reason := ReasonPerson
	v := Version{ID: uuid.New(), DocumentID: uuid.New(), VersionNo: 2, TenderID: &tender, DeletedReason: &reason, PurgeDueAt: &due, DuplicateOfID: &target}
	moved := Version{ID: uuid.New(), DocumentID: uuid.New(), TenderID: &target}
	draft := func(entry string, p map[string]any) error {
		return evidence.Validate(evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: tender, OccurredAt: due, EntryType: entry,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: uuid.New()}, Payload: p})
	}
	require.NoError(t, draft(EntryDeleted, DeletedFacts(v, "filed in error")))
	require.NoError(t, draft(EntryRestored, RestoredFacts(v)))
	require.NoError(t, draft(EntryMoved, MovedFacts(v, moved, "wrong tender")))
	require.NoError(t, draft(EntryPurged, PurgedFacts(v)))
	assert.NotContains(t, DeletedFacts(Version{DeletedReason: &reason, PurgeDueAt: &due}, ""), "tender_id", "a version without a Tender carries no Tender id")
	assert.NotContains(t, RestoredFacts(Version{TenderID: &tender}), "duplicate_of_id")
	assert.Equal(t, tender, DeletedEvent(v)["tender_id"])
	assert.Equal(t, v.ID, RestoredEvent(v)["document_version_id"])
}
