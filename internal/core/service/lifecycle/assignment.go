package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultStageRefused = "stage_refused:"
	inlineStartTimeout = 2 * time.Second
)

// engineRefusals maps the engine's refusal of a start to the answer of §16.2.1.
var engineRefusals = map[string]errcode.Code{
	"ASSIGNEE_INELIGIBLE":   errcode.AssigneeIneligible,
	"OVERRIDE_MAP_INVALID":  errcode.OverrideMapInvalid,
	"VERSION_NOT_FOUND":     errcode.WorkflowNotFound,
	"VERSION_NOT_PUBLISHED": errcode.WorkflowNotPublished,
	"VERSION_INVALID":       errcode.WorkflowBindingInvalid,
}

// InlineStarter sends a person's start after its commit (§7.1.21 step 13).
type InlineStarter interface {
	StartInline(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, timeout time.Duration) string
}

// Assignment starts a Stage by workflow assignment (§7.1.21).
type Assignment struct {
	t            *Tenders
	bindings     portlc.BindingStore
	catalog      portlc.WorkflowCatalog
	profiles     port.ProfileSource
	entitlements port.EntitlementSource
	stages       portauth.StageDeliverables
	starter      InlineStarter
	lease        time.Duration
}

func NewAssignment(t *Tenders, bindings portlc.BindingStore, catalog portlc.WorkflowCatalog, profiles port.ProfileSource,
	entitlements port.EntitlementSource, stages portauth.StageDeliverables, starter InlineStarter, lease time.Duration,
) *Assignment {
	return &Assignment{t: t, bindings: bindings, catalog: catalog, profiles: profiles, entitlements: entitlements,
		stages: stages, starter: starter, lease: lease}
}

type AssignInput struct {
	WorkflowID        uuid.UUID
	AssigneeOverrides map[string]uuid.UUID
	// InvalidOverrides are the node keys whose override value is no UUID.
	InvalidOverrides []string
}

// Assigned is the Stage and whether the engine accepted its start inline.
type Assigned struct {
	Stage    lifecycle.Stage
	Accepted bool
}

// StagePlan is a Stage start resolved before its transaction: the workflow version and the Deliverable set.
type StagePlan struct {
	StageType      string
	WorkflowID     uuid.UUID
	VersionID      uuid.UUID
	ProfileVersion string
	Set            authoring.Set
}

func (a *Assignment) Assign(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in AssignInput) (Assigned, bool, error) {
	if err := requireAdmin(id); err != nil {
		return Assigned{}, false, err
	}
	t, err := a.t.load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Assigned{}, false, err
	}
	if stored, done, err := a.t.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Assigned{}, false, err
		}
		return a.answer(ctx, id, tenderID, stored, true)
	}
	ent, err := a.entitlements.Get(ctx, id.TenantID)
	if err != nil {
		return Assigned{}, false, err
	}
	if !ent.Active() {
		return Assigned{}, false, errcode.New(errcode.TenantNotActive, "")
	}
	b, err := a.bindings.Binding(ctx, id.TenantID, in.WorkflowID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return Assigned{}, false, errcode.New(errcode.WorkflowNotBound, "")
	}
	if err != nil {
		return Assigned{}, false, err
	}
	if b.PerPackage {
		return Assigned{}, false, errcode.New(errcode.WorkflowBindingInvalid, "a package workflow is started by the service")
	}
	plan, _, err := a.plan(ctx, id, t, b, func(nodes map[string]bool) error {
		for k := range in.AssigneeOverrides {
			if !nodes[k] {
				return errcode.New(errcode.OverrideMapInvalid, "").With("node_key", k)
			}
		}
		if len(in.InvalidOverrides) > 0 {
			return errcode.New(errcode.OverrideMapInvalid, "").With("node_key", in.InvalidOverrides[0])
		}
		return nil
	})
	if err != nil {
		return Assigned{}, false, err
	}
	overrides, err := json.Marshal(in.AssigneeOverrides)
	if err != nil {
		return Assigned{}, false, err
	}
	stageID := uuid.NewSHA1(id.TenantID, []byte("assign-workflow:"+key.Value))
	res, replayed, err := a.t.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: a.lease,
		Claimed: func(ctx context.Context) error {
			return a.insert(ctx, id, tenderID, stageID, plan, overrides)
		},
		Call: func(ctx context.Context, _ bool) error {
			a.starter.StartInline(ctx, id.TenantID, tenderID, stageID, inlineStartTimeout)
			return nil
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			st, err := a.t.store.Stage(ctx, id.TenantID, tenderID, stageID)
			if err != nil {
				return idempotency.Result{}, err
			}
			// A Stage cancelled for another cause than a refused start is answered as it stands (§7.1.21 step 16).
			if st.State == lifecycle.StageCancelled {
				refusal, err := a.t.store.StartRefusal(ctx, id.TenantID, stageID)
				if err != nil || refusal.Code != "" {
					return idempotency.Result{Status: 422, Type: resultStageRefused + refusal.Code, ID: stageID}, err
				}
			}
			switch {
			case st.InstanceID != nil:
				return idempotency.Result{Status: 201, Type: resultStage, ID: stageID}, nil
			}
			return idempotency.Result{Status: 202, Type: resultStage, ID: stageID}, nil
		},
	})
	if err != nil {
		return Assigned{}, false, err
	}
	return a.answer(ctx, id, tenderID, res, replayed)
}

// answer builds the response of a completed start from its stored result (§7.1.21 step 16).
func (a *Assignment) answer(ctx context.Context, id identity.Identity, tenderID uuid.UUID, res idempotency.Result, replayed bool) (Assigned, bool, error) {
	if code, ok := strings.CutPrefix(res.Type, resultStageRefused); ok {
		c, known := engineRefusals[code]
		if !known {
			c = errcode.WorkflowBindingInvalid
		}
		refused := errcode.New(c, "the Workflow Engine refused the start").With("engine_code", code)
		if code == "ASSIGNEE_INELIGIBLE" {
			refusal, err := a.t.store.StartRefusal(ctx, id.TenantID, res.ID)
			if err != nil {
				return Assigned{}, replayed, err
			}
			if len(refusal.NodeKeys) > 0 {
				refused = refused.With("node_keys", refusal.NodeKeys)
			}
		}
		return Assigned{}, replayed, refused
	}
	st, err := a.t.readStage(ctx, id.TenantID, tenderID, res.ID)
	return Assigned{Stage: st, Accepted: res.Status == 201}, replayed, err
}

// Plan reads the published version and its nodes with the caller's identity and resolves the Deliverable set
// of the binding's stage type (§7.1.21 steps 4 and 6). It also returns the version's node keys.
func (a *Assignment) Plan(ctx context.Context, id identity.Identity, t lifecycle.Tender, b lifecycle.Binding) (StagePlan, map[string]bool, error) {
	return a.plan(ctx, id, t, b, nil)
}

// plan is Plan with a check of the version's node keys, run before the Deliverable set is resolved (§7.1.21 step 5).
func (a *Assignment) plan(ctx context.Context, id identity.Identity, t lifecycle.Tender, b lifecycle.Binding,
	checkNodes func(map[string]bool) error,
) (StagePlan, map[string]bool, error) {
	wf, err := a.catalog.Workflow(ctx, id, b.WorkflowID)
	if err != nil {
		return StagePlan{}, nil, err
	}
	if wf.PublishedVersion == nil {
		return StagePlan{}, nil, errcode.New(errcode.WorkflowNotPublished, "")
	}
	nodes, err := a.catalog.Nodes(ctx, id, b.WorkflowID, *wf.PublishedVersion)
	if err != nil {
		return StagePlan{}, nil, err
	}
	keys := make(map[string]bool, len(nodes))
	resolved := make([]authoring.Node, 0, len(nodes))
	for _, n := range nodes {
		keys[n.Key] = true
		if n.DepartmentID != nil {
			resolved = append(resolved, authoring.Node{Key: n.Key, DepartmentID: *n.DepartmentID, Tier: n.Tier})
		}
	}
	if checkNodes != nil {
		if err := checkNodes(keys); err != nil {
			return StagePlan{}, nil, err
		}
	}
	if t.Regime == nil {
		return StagePlan{}, nil, errcode.New(errcode.ClassificationRequired, "")
	}
	prof, err := a.profiles.Latest(ctx, id.TenantID)
	if err != nil {
		return StagePlan{}, nil, err
	}
	set, err := authoring.Resolve(prof, b.StageType, *t.Regime, t.Structure, resolved)
	if err != nil {
		return StagePlan{}, nil, err
	}
	return StagePlan{StageType: b.StageType, WorkflowID: b.WorkflowID, VersionID: *wf.PublishedVersion,
		ProfileVersion: prof.Version, Set: set}, keys, nil
}

// insert writes the Stage, its Deliverables and StageStarted in the claim's transaction (§7.1.21 steps 8 to 12).
func (a *Assignment) insert(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, plan StagePlan, overrides []byte) error {
	return a.insertStage(ctx, id, tenderID, stageID, plan, overrides, lifecycle.CauseWorkflowAssignment)
}

func (a *Assignment) insertStage(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, plan StagePlan, overrides []byte,
	cause string,
) error {
	t, err := a.t.lock(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	switch {
	case t.State == lifecycle.StateOnHold:
		return errcode.New(errcode.TenderOnHold, "")
	case t.State.Closed():
		return errcode.New(errcode.TenderClosed, "")
	case t.State == lifecycle.StateReceived:
		return errcode.New(errcode.TenderStateConflict, "")
	}
	if plan.StageType != lifecycle.StageGeneric {
		if err := a.supersedeStrategy(ctx, id, t, plan.StageType); err != nil {
			return err
		}
		live, err := a.t.store.LiveStageLevelRows(ctx, id.TenantID, tenderID, plan.StageType)
		if err != nil {
			return err
		}
		if live > 0 {
			return errcode.New(errcode.StageAlreadyLive, "")
		}
	}
	st, err := a.t.store.InsertStage(ctx, lifecycle.NewStage{
		ID: stageID, TenantID: id.TenantID, TenderID: tenderID, Type: plan.StageType, WorkflowID: plan.WorkflowID,
		WorkflowVersionID: plan.VersionID, AssigneeOverrides: overrides, StartedBy: id.UserID, StartedByService: false,
	})
	if err != nil {
		return err
	}
	actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
	err = a.stages.Created(ctx, portauth.StageStart{
		TenantID: id.TenantID, TenderID: tenderID, StageID: st.ID, ProfileVersion: plan.ProfileVersion, Set: plan.Set,
		Actor: actor, TraceID: id.RequestID,
	})
	if err != nil {
		return err
	}
	_, err = a.t.appendFact(ctx, id, tenderID, lifecycle.EntryStageStarted, lifecycle.StageStartedFacts(st, cause))
	return err
}

var _ portlc.GenericStages = (*Assignment)(nil)

// PlanGeneric checks the tenant state and resolves the generic workflow of a confirmed addendum: the named one the
// tenant binds, or the tenant's only generic workflow (§7.2.13 steps 6 to 8).
func (a *Assignment) PlanGeneric(ctx context.Context, id identity.Identity, t lifecycle.Tender, workflowID *uuid.UUID) (portlc.GenericPlan, error) {
	switch {
	case t.State == lifecycle.StateOnHold:
		return portlc.GenericPlan{}, errcode.New(errcode.TenderOnHold, "")
	case t.State.Closed():
		return portlc.GenericPlan{}, errcode.New(errcode.TenderClosed, "")
	}
	ent, err := a.entitlements.Get(ctx, id.TenantID)
	if err != nil {
		return portlc.GenericPlan{}, err
	}
	if !ent.Active() {
		return portlc.GenericPlan{}, errcode.New(errcode.TenantNotActive, "")
	}
	bindings, err := a.bindings.Bindings(ctx, id.TenantID)
	if err != nil {
		return portlc.GenericPlan{}, err
	}
	var generic []lifecycle.Binding
	for _, b := range bindings {
		if b.StageType == lifecycle.StageGeneric && !b.PerPackage {
			generic = append(generic, b)
		}
	}
	var chosen *lifecycle.Binding
	switch {
	case workflowID != nil:
		for i := range generic {
			if generic[i].WorkflowID == *workflowID {
				chosen = &generic[i]
			}
		}
		if chosen == nil {
			return portlc.GenericPlan{}, errcode.New(errcode.WorkflowBindingInvalid, "the workflow is not a generic workflow the tenant binds")
		}
	case len(generic) == 0:
		return portlc.GenericPlan{}, errcode.New(errcode.StageBindingMissing, "")
	case len(generic) > 1:
		return portlc.GenericPlan{}, errcode.New(errcode.WorkflowRequired, "")
	default:
		chosen = &generic[0]
	}
	plan, _, err := a.Plan(ctx, id, t, *chosen)
	return portlc.GenericPlan{Plan: plan}, err
}

// InsertGeneric inserts the generic Stage with the confirming person as its starter, in the caller's transaction.
func (a *Assignment) InsertGeneric(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID, p portlc.GenericPlan) error {
	plan, ok := p.Plan.(StagePlan)
	if !ok {
		return errcode.New(errcode.InternalError, "a generic plan of another kind")
	}
	return a.insertStage(ctx, id, tenderID, stageID, plan, []byte("{}"), lifecycle.CauseAddendumConfirmation)
}

// Start sends the generic Stage's start after the commit; a refusal ends the start (§7.1.20 step 15).
func (a *Assignment) Start(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) {
	a.starter.StartInline(ctx, tenantID, tenderID, stageID, inlineStartTimeout)
}

// supersedeStrategy moves an approved Tender Strategy Stage to superseded, which starts the strategy revision
// (§7.1.21 step 9).
func (a *Assignment) supersedeStrategy(ctx context.Context, id identity.Identity, t lifecycle.Tender, stageType string) error {
	if stageType != lifecycle.StageTenderStrategy {
		return nil
	}
	live, err := a.t.store.LockLiveStages(ctx, id.TenantID, t.ID)
	if err != nil {
		return err
	}
	for _, s := range live {
		if s.Type != stageType || s.State != lifecycle.StrategyApproved || s.PackageID != nil {
			continue
		}
		if err := a.t.store.MoveStage(ctx, id.TenantID, s.ID, s.State, lifecycle.StrategySuperseded); err != nil {
			return err
		}
		if _, err := a.t.appendFact(ctx, id, t.ID, lifecycle.EntryStageMoved,
			lifecycle.StageMovedFacts(s, lifecycle.StrategySuperseded, lifecycle.CauseStrategyRevision)); err != nil {
			return err
		}
		err := a.stages.Ended(ctx, portauth.StageEnd{
			TenantID: id.TenantID, TenderID: t.ID, StageID: s.ID, Cause: lifecycle.CauseStrategyRevision,
			Actor: actorOf(id), TraceID: id.RequestID,
		})
		if err != nil {
			return err
		}
	}
	return nil
}
