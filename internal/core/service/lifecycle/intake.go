package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.TenderIntake = Gate{}

const (
	originHandover = "handover"
	handoverJob    = "mail_handover"
)

func (g Gate) CheckClient(ctx context.Context, tenantID uuid.UUID, clientID *uuid.UUID) (portlc.Client, error) {
	return g.t.checkClient(ctx, tenantID, clientID)
}

func (g Gate) RecordReceived(ctx context.Context, r portlc.ReceivedTender) (lifecycle.Tender, int64, error) {
	s := g.t
	t, err := s.store.Insert(ctx, s.newID(), r.TenantID, r.Input, r.ReceivedAt)
	if err != nil {
		return t, 0, err
	}
	if err := s.evidence.CreateTenderChain(ctx, r.TenantID, t.ID); err != nil {
		return t, 0, err
	}
	actor := evidence.JobActor(handoverJob)
	if r.By != nil {
		actor = evidence.Actor{Kind: evidence.ActorPerson, SubjectID: *r.By}
	}
	e, err := s.evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: r.TenantID, ChainKey: t.ID, OccurredAt: s.now(), EntryType: lifecycle.EntryTenderRecorded,
		Actor: actor, Payload: lifecycle.RecordedFacts(t, originHandover), TraceID: r.TraceID,
	})
	if err != nil {
		return t, 0, err
	}
	ev := lifecycle.LifecycleEvent(t, e.Seq, map[string]any{
		"origin": originHandover, "received_at": t.ReceivedAt.UTC().Format(time.RFC3339Nano),
		"recipients": lifecycle.Recipients(t.Restricted, r.Departments, nil),
	})
	return t, e.Seq, s.enqueue(ctx, t, lifecycle.EventReceived, ev)
}

// TenderBDDepartments is empty when the Catalog cannot be read, because a notice is not held back for it (§6.2.1.1).
func (g Gate) TenderBDDepartments(ctx context.Context, tenantID uuid.UUID) []uuid.UUID {
	bd, err := g.t.access.TenderBDDepartment(ctx, tenantID)
	if err != nil {
		return nil
	}
	return []uuid.UUID{bd}
}

func (g Gate) Tender(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	return g.t.store.Get(ctx, tenantID, tenderID)
}
