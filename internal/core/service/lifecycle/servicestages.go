package lifecycle

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// ServiceStart names a Stage the service starts and the act that causes it (§7.1.22 step 1).
type ServiceStart struct {
	StageType string
	PackageID *uuid.UUID
	Cause     string
}

// ServicePlan is a service Stage start resolved before the causing transaction. Fault holds the code of a
// configuration fault: the act still commits, with a terminal-failure record in place of the Stage (§7.1.22 step 5).
type ServicePlan struct {
	Start     ServiceStart
	Principal uuid.UUID
	Plan      StagePlan
	Fault     string
}

// ServiceStages starts the Stages the service starts under the tenant's automation principal (§7.1.22).
type ServiceStages struct {
	a          *Assignment
	principals portauth.Principals
	failures   portlc.FailureRecorder
}

func NewServiceStages(a *Assignment, principals portauth.Principals, failures portlc.FailureRecorder) *ServiceStages {
	return &ServiceStages{a: a, principals: principals, failures: failures}
}

// configFaults are the answers of the plan reads that §7.1.22 step 5 treats as a configuration fault.
var configFaults = []errcode.Code{errcode.WorkflowNotFound, errcode.WorkflowNotPublished, errcode.WorkflowBindingInvalid}

// Plan runs the reads of §7.1.22 steps 2 to 5 before the causing transaction. A principal, Definition Service or
// Domain Profile failure is returned for the causing route to answer; a configuration fault is returned in the plan.
func (s *ServiceStages) Plan(ctx context.Context, id identity.Identity, t lifecycle.Tender, start ServiceStart) (ServicePlan, error) {
	out := ServicePlan{Start: start}
	pr, err := s.principals.Principal(ctx, id.TenantID)
	if err != nil {
		return out, err
	}
	out.Principal = pr.ID
	bindings, err := s.a.bindings.Bindings(ctx, id.TenantID)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(bindings, func(b lifecycle.Binding) bool {
		return b.StageType == start.StageType && b.PerPackage == (start.PackageID != nil)
	})
	if i < 0 {
		out.Fault = errcode.StageBindingMissing.Name()
		return out, nil
	}
	plan, _, err := s.a.Plan(ctx, id, t, bindings[i])
	if e, ok := errcode.As(err); ok && slices.Contains(configFaults, e.Code) {
		out.Fault = e.Code.Name()
		return out, nil
	}
	out.Plan = plan
	return out, err
}

// Insert writes the planned Stage, or the terminal-failure record of a configuration fault, in the causing
// transaction after its Tender row lock (§7.1.22 steps 5 to 8). The Stage on a Tender On hold is inserted paused.
func (s *ServiceStages) Insert(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, p ServicePlan) error {
	if p.Fault != "" {
		return s.fault(ctx, id.TenantID, tenderID, p)
	}
	st, err := s.a.t.store.InsertStage(ctx, lifecycle.NewStage{
		ID: stageID, TenantID: id.TenantID, TenderID: tenderID, PackageID: p.Start.PackageID, Type: p.Plan.StageType,
		WorkflowID: p.Plan.WorkflowID, WorkflowVersionID: p.Plan.VersionID, StartedBy: p.Principal, StartedByService: true,
	})
	if err != nil {
		return err
	}
	err = s.a.stages.Created(ctx, portauth.StageStart{
		TenantID: id.TenantID, TenderID: tenderID, StageID: st.ID, PackageID: p.Start.PackageID,
		ProfileVersion: p.Plan.ProfileVersion, Set: p.Plan.Set, Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID},
		TraceID: id.RequestID,
	})
	if err != nil {
		return err
	}
	_, err = s.a.t.appendFact(ctx, id, tenderID, lifecycle.EntryStageStarted, lifecycle.StageStartedFacts(st, p.Start.Cause))
	return err
}

// fault records the configuration fault of §7.1.22 step 5 and tells the Tender Admin, naming no Stage.
func (s *ServiceStages) fault(ctx context.Context, tenantID, tenderID uuid.UUID, p ServicePlan) error {
	failureID := s.a.t.newID()
	var pkg any
	if p.Start.PackageID != nil {
		pkg = p.Start.PackageID.String()
	}
	err := s.failures.Record(ctx, portlc.TerminalFailure{
		ID: failureID, TenantID: tenantID, TenderID: &tenderID, Operation: OpStageStart,
		Inputs: map[string]any{"stage_type": p.Start.StageType, "package_id": pkg, "cause": p.Start.Cause}, Attempts: 1,
		ErrorCode: p.Fault, At: s.a.t.now(),
	})
	if err != nil {
		return err
	}
	return s.a.t.outbox.Enqueue(ctx, port.Event{
		Type: lifecycle.EventStageStartFailed, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
		Payload: map[string]any{
			"tender_id": tenderID, "stage_type": p.Start.StageType, "error_code": p.Fault, "attempts": 1, "failure_id": failureID,
		},
	})
}
