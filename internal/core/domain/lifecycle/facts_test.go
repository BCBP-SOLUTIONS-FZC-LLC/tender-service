package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestFacts(t *testing.T) {
	id, client := uuid.New(), uuid.New()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	tender := Tender{ID: id, Title: "Bridge", ClientID: &client, ClientReference: ptr("RFQ-1"), State: StateReceived,
		ReceivedAt: now, StateChangedAt: now, Sector: ptr("roads"), BDOwnerUserID: ptr(uuid.New()),
		SubmissionDeadline: &now, TerminalAt: &now}

	rec := RecordedFacts(tender, "manual")
	assert.Equal(t, evidence.HashText("Bridge"), rec["title_sha256"], "no free text in an entry")
	assert.Equal(t, evidence.HashText("RFQ-1"), rec["client_reference_sha256"])
	d := evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: id, OccurredAt: now, EntryType: EntryTenderRecorded,
		Actor: evidence.Actor{Kind: evidence.ActorPerson}, Payload: rec}
	require.NoError(t, evidence.Validate(d), "the payload fits its registered shape")
	d.EntryType, d.Payload = EntryTenderUpdated, UpdatedFacts(tender, []string{"title"})
	require.NoError(t, evidence.Validate(d))
	d.EntryType, d.Payload = EntryTenderMoved, MovedFacts(id, StateReceived, StateAssessing, CauseAcceptance)
	require.NoError(t, evidence.Validate(d))

	ev := LifecycleEvent(tender, 3, map[string]any{"origin": "manual"})
	assert.Equal(t, int64(3), ev["chain_seq"])
	assert.Equal(t, "received", ev["state"])
	assert.Equal(t, "manual", ev["origin"])
	assert.Equal(t, "roads", ev["sector"])
	assert.Equal(t, client.String(), ev["client_id"])
	assert.Contains(t, ev, "submission_deadline")
	assert.Contains(t, ev, "terminal_at")

	det := DetailsEvent(tender, 4)
	assert.NotContains(t, det, "state")
	assert.Equal(t, int64(4), det["chain_seq"])
}
