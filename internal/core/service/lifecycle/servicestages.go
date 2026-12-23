package lifecycle

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// ServiceStages starts the Stages the service starts under the tenant's automation principal (§7.1.22).
type ServiceStages struct {
	a          *Assignment
	principals portauth.Principals
	failures   portlc.FailureRecorder
}

var _ portlc.ServiceStages = (*ServiceStages)(nil)

func NewServiceStages(a *Assignment, principals portauth.Principals, failures portlc.FailureRecorder) *ServiceStages {
	return &ServiceStages{a: a, principals: principals, failures: failures}
}

// servicePlan is the lifecycle module's part of a service Stage plan.
type servicePlan struct {
	principal uuid.UUID
	plan      StagePlan
}

// configFaults are the answers of the plan reads that §7.1.22 step 5 treats as a configuration fault.
var configFaults = []errcode.Code{errcode.WorkflowNotFound, errcode.WorkflowNotPublished, errcode.WorkflowBindingInvalid}

// PlanService runs the reads of §7.1.22 steps 2 to 5 before the causing transaction. A principal, Definition Service
// or Domain Profile failure is returned for the causing route to answer; a configuration fault is returned in the plan.
func (s *ServiceStages) PlanService(ctx context.Context, id identity.Identity, t lifecycle.Tender, start portlc.ServiceStart) (
	portlc.ServicePlan, error,
) {
	out := portlc.ServicePlan{Start: start}
	pr, err := s.principals.Principal(ctx, id.TenantID)
	if err != nil {
		return out, err
	}
	bindings, err := s.a.bindings.Bindings(ctx, id.TenantID)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(bindings, func(b lifecycle.Binding) bool {
		return b.StageType == start.StageType && b.PerPackage == perPackage(start)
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
	if err == nil && !reopenPlanned(start.Reopen, plan.Set) {
		out.Fault = errcode.WorkflowBindingInvalid.Name()
		return out, nil
	}
	out.Plan = servicePlan{principal: pr.ID, plan: plan}
	return out, err
}

// reopenPlanned reports whether every Deliverable a revised offer reopens has a plan in the new Stage's set, which
// gives it the node keys of the version the Stage runs (§7.1.22 step 5).
func reopenPlanned(reopen []portlc.Reopen, set authoring.Set) bool {
	for _, r := range reopen {
		if !slices.ContainsFunc(set.Deliverables, func(p authoring.Plan) bool { return p.Key == r.Key }) {
			return false
		}
	}
	return true
}

func reopened(reopen []portlc.Reopen) []portauth.Reopened {
	out := make([]portauth.Reopened, 0, len(reopen))
	for _, r := range reopen {
		out = append(out, portauth.Reopened{DeliverableID: r.DeliverableID, Key: r.Key})
	}
	return out
}

// InsertService writes the planned Stage, or the terminal-failure record of a configuration fault, in the causing
// transaction after its Tender row lock (§7.1.22 steps 5 to 8). The Stage on a Tender On hold is inserted paused.
func (s *ServiceStages) InsertService(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, p portlc.ServicePlan) error {
	if p.Fault != "" {
		return s.fault(ctx, id.TenantID, tenderID, p)
	}
	sp, ok := p.Plan.(servicePlan)
	if !ok {
		return errcode.New(errcode.InternalError, "a service Stage plan of another kind")
	}
	st, err := s.a.t.store.InsertStage(ctx, lifecycle.NewStage{
		ID: stageID, TenantID: id.TenantID, TenderID: tenderID, PackageID: p.Start.PackageID, Type: sp.plan.StageType,
		WorkflowID: sp.plan.WorkflowID, WorkflowVersionID: sp.plan.VersionID, StartedBy: sp.principal, StartedByService: true,
	})
	if err != nil {
		return err
	}
	err = s.a.stages.Created(ctx, portauth.StageStart{
		TenantID: id.TenantID, TenderID: tenderID, StageID: st.ID, PackageID: p.Start.PackageID,
		ProfileVersion: sp.plan.ProfileVersion, Set: sp.plan.Set, Reopen: reopened(p.Start.Reopen),
		Actor:   evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID},
		TraceID: id.RequestID,
	})
	if err != nil {
		return err
	}
	_, err = s.a.t.appendFact(ctx, id, tenderID, lifecycle.EntryStageStarted, lifecycle.StageStartedFacts(st, p.Start.Cause))
	return err
}

// EndPackageStages ends the live Stages of a Package that the map names by type (§7.5.4 step 8, §7.5.5 step 5).
func (s *ServiceStages) EndPackageStages(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, to map[string]string,
	cause string,
) error {
	store := s.a.t.store
	live, err := store.LockLiveStages(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	var ended []string
	for _, st := range live {
		target, named := to[st.Type]
		if !named || st.PackageID == nil || *st.PackageID != packageID {
			continue
		}
		allowed, err := store.StageMoveAllowed(ctx, st.Type, st.State, target)
		if err != nil {
			return err
		}
		if !allowed {
			continue
		}
		if err := store.MoveStage(ctx, id.TenantID, st.ID, st.State, target); err != nil {
			return err
		}
		if _, err := s.a.t.appendFact(ctx, id, tenderID, lifecycle.EntryStageMoved, lifecycle.StageMovedFacts(st, target, cause)); err != nil {
			return err
		}
		if s.a.stages != nil {
			err := s.a.stages.Ended(ctx, portauth.StageEnd{
				TenantID: id.TenantID, TenderID: tenderID, StageID: st.ID, Cause: cause,
				Actor: actorOf(id), TraceID: id.RequestID,
			})
			if err != nil {
				return err
			}
		}
		if err := store.CancelStageInstance(ctx, id.TenantID, st.ID); err != nil {
			return err
		}
		ended = append(ended, st.Type)
	}
	// A Package abandoned before its evaluation ran ends no Stage and can still be the last one the evaluation waits for.
	if _, named := to[lifecycle.StageVendorBidEvaluation]; named && !slices.Contains(ended, lifecycle.StageVendorBidEvaluation) {
		ended = append(ended, lifecycle.StageVendorBidEvaluation)
	}
	for _, stageType := range ended {
		if err := s.a.t.completeStageRow(ctx, id, tenderID, stageType, s.a.stages); err != nil {
			return err
		}
	}
	return nil
}

// perPackage reports whether the start reads the per-package binding (§7.1.22 step 2).
func perPackage(s portlc.ServiceStart) bool { return s.PackageID != nil || s.PerPackage }

// fault records the configuration fault of §7.1.22 step 5 and tells the Tender Admin, naming no Stage.
func (s *ServiceStages) fault(ctx context.Context, tenantID, tenderID uuid.UUID, p portlc.ServicePlan) error {
	failureID := s.a.t.newID()
	var pkg any
	if p.Start.PackageID != nil {
		pkg = p.Start.PackageID.String()
	}
	inputs := map[string]any{"stage_type": p.Start.StageType, "package_id": pkg, "cause": p.Start.Cause, "per_package": perPackage(p.Start)}
	if len(p.Start.Reopen) > 0 {
		inputs["reopen"] = p.Start.Reopen
	}
	err := s.failures.Record(ctx, portlc.TerminalFailure{
		ID: failureID, TenantID: tenantID, TenderID: &tenderID, Operation: OpStageStart, Inputs: inputs, Attempts: 1,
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
