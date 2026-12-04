package lifecycle

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const workflowConsumer = "wf_workflow"

// InstanceEvent is a Workflow Engine instance event mapped to its Stage by business key and subject.
type InstanceEvent struct {
	Type       string
	TenantID   uuid.UUID
	TenderID   uuid.UUID
	StageID    uuid.UUID
	InstanceID uuid.UUID
	At         time.Time
}

// InstanceTypes are the instance event types Instance acts on.
func InstanceTypes() []string {
	return slices.Sorted(maps.Keys(lifecycle.InstanceChanges))
}

type stageMover interface {
	MoveStage(ctx context.Context, tenantID, stageID uuid.UUID, from, to string) error
}

// WorkflowEvents applies the engine's instance events to the Stages, in the inbox transaction (§6.2.1.30).
type WorkflowEvents struct {
	engine   portlc.EngineStore
	stages   stageMover
	evidence port.EvidenceLog
	ended    portauth.StageDeliverables
	metrics  port.Metrics
	log      port.Logger
	now      func() time.Time
}

func NewWorkflowEvents(engine portlc.EngineStore, stages stageMover, log port.EvidenceLog, m port.Metrics, logger port.Logger) *WorkflowEvents {
	return &WorkflowEvents{engine: engine, stages: stages, evidence: log, metrics: m, log: logger, now: time.Now}
}

// WithDeliverables names the module that abandons a finished Stage's open Deliverables (§7.3.31).
func (w *WorkflowEvents) WithDeliverables(d portauth.StageDeliverables) *WorkflowEvents {
	w.ended = d
	return w
}

// Instance records the status, the end and, for a finished instance, the Stage's completion.
func (w *WorkflowEvents) Instance(ctx context.Context, e InstanceEvent) error {
	st, err := w.engine.LockEngineStage(ctx, e.TenantID, e.TenderID, e.StageID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		w.Unmatched(e.Type, e.StageID.String())
		return nil
	}
	if err != nil {
		return err
	}
	if st.InstanceID == nil && st.StartSent {
		if err := w.engine.RecordStartAccepted(ctx, st.TenantID, st.ID, e.InstanceID, st.BaseDate); err != nil {
			return err
		}
		st.InstanceID = &e.InstanceID
	}
	if st.InstanceID == nil || *st.InstanceID != e.InstanceID {
		w.Unmatched(e.Type, e.StageID.String())
		return nil
	}
	change := lifecycle.InstanceChanges[e.Type]
	if change.Status != "" {
		if err := w.engine.SetStatus(ctx, st.TenantID, st.ID, change.Status, e.At); err != nil {
			return err
		}
	}
	if change.Status == lifecycle.EngineStatusRunning && st.Wanted == lifecycle.PosturePaused {
		if err := w.engine.Rearm(ctx, st.TenantID, st.ID, lifecycle.PostureRunning); err != nil {
			return err
		}
	}
	if !change.Ended {
		return nil
	}
	if err := w.engine.RecordEnded(ctx, st.TenantID, st.ID); err != nil {
		return err
	}
	if !change.Finished || st.Ended {
		return nil
	}
	return w.complete(ctx, st)
}

func (w *WorkflowEvents) complete(ctx context.Context, st lifecycle.EngineStage) error {
	to, ok := lifecycle.FinishedMove(st.Type, st.State)
	if !ok {
		return nil
	}
	if err := w.stages.MoveStage(ctx, st.TenantID, st.ID, st.State, to); err != nil {
		return err
	}
	if w.ended != nil {
		err := w.ended.Ended(ctx, portauth.StageEnd{
			TenantID: st.TenantID, TenderID: st.TenderID, StageID: st.ID, Cause: lifecycle.CauseWorkflowFinished,
			Actor: evidence.JobActor(workflowConsumer),
		})
		if err != nil {
			return err
		}
	}
	live := lifecycle.LiveStage{ID: st.ID, TenderID: st.TenderID, Type: st.Type, State: st.State}
	_, err := w.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: st.TenantID, ChainKey: st.TenderID, OccurredAt: w.now(),
		EntryType: lifecycle.EntryStageMoved, Actor: evidence.JobActor(workflowConsumer),
		Payload: lifecycle.StageMovedFacts(live, to, lifecycle.CauseWorkflowFinished),
	})
	return err
}

// Unmatched counts and logs an engine event that names no Stage of the service.
func (w *WorkflowEvents) Unmatched(eventType, businessKey string) {
	w.metrics.InboundUnmatched(eventType)
	w.log.Warn("workflow event matches no Stage", map[string]any{
		"consumer": workflowConsumer, "event_type": eventType, "business_key": businessKey,
	})
}
