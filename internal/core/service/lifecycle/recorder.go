package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Recorder writes the terminal-failure records of the other modules' jobs:
// the row and its entry on the Tender chain, or the tenant chain when no
// Tender is named (§7.1.0).
type Recorder struct {
	store    portlc.EngineStore
	evidence port.EvidenceLog
	job      string
	now      func() time.Time
	newID    func() uuid.UUID
}

var _ portlc.FailureRecorder = (*Recorder)(nil)

func NewRecorder(store portlc.EngineStore, log port.EvidenceLog, job string) *Recorder {
	return &Recorder{store: store, evidence: log, job: job, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

func (r *Recorder) Record(ctx context.Context, f portlc.TerminalFailure) error {
	if f.ID == uuid.Nil {
		f.ID = r.newID()
	}
	if err := r.store.InsertTerminalFailure(ctx, f); err != nil {
		return err
	}
	chain := f.TenantID
	if f.TenderID != nil {
		chain = *f.TenderID
	}
	_, err := r.evidence.Append(ctx, evidence.Draft{
		ID: r.newID(), TenantID: f.TenantID, ChainKey: chain, OccurredAt: r.now(), EntryType: lifecycle.EntryFailureRecord,
		Actor: evidence.JobActor(r.job), Payload: map[string]any{
			"failure_id": f.ID, "operation": f.Operation, "subject_id": f.SubjectID, "error_code": f.ErrorCode, "attempts": f.Attempts,
		},
	})
	return err
}
