package authoring

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// forwardTarget is the node a force-forward past the Deliverable lands on: the one node the Deliverable does not own
// that the forward flow reaches first from the Deliverable's live nodes, along the plan's successors. It answers false
// when the flow reaches none or reaches several different ones (§7.3.13 step 2).
func forwardTarget(d authoring.Deliverable, nodes []portlc.Node, live []string) (string, bool) {
	successors := make(map[string][]string, len(nodes))
	for _, n := range nodes {
		successors[n.Key] = n.Successors
	}
	queue := slices.DeleteFunc(slices.Clone(live), func(n string) bool { return d.Nodes.TierOf(n) == 0 })
	seen := map[string]bool{}
	var targets []string
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		for _, next := range successors[n] {
			switch {
			case d.Nodes.TierOf(next) != 0:
				queue = append(queue, next)
			case !slices.Contains(targets, next):
				targets = append(targets, next)
			}
		}
	}
	if len(targets) != 1 {
		return "", false
	}
	return targets[0], true
}

// Abandon stops one Deliverable: it forces the workflow past a live node of the Deliverable, then abandons the
// Deliverable and its Sections with the reason (§7.3.13 steps 1 to 10).
func (a *Authoring) Abandon(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, reason string, recordVersion int64) (Forced, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		return a.forcedReplay(ctx, id, tenderID, res, err)
	}
	d, err := a.admin(ctx, id, tenderID, deliverableID)
	if err != nil {
		return Forced{}, false, err
	}
	switch {
	case d.PackageID != nil:
		return Forced{}, false, errcode.New(errcode.DeliverableBelongsToPackage, "")
	case d.State == authoring.DeliverableAbandoned:
		return Forced{}, false, errcode.New(errcode.DeliverableAbandoned, "")
	case d.RecordVersion != recordVersion:
		return Forced{}, false, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
	}
	target, view, err := a.forwardPlan(ctx, id, d)
	if err != nil {
		return Forced{}, false, err
	}
	entryID := a.newID()
	text, err := write.EntryText(ctx, a.d.Crypto, id, entryID, map[string]string{"reason": reason})
	if err != nil {
		return Forced{}, false, err
	}
	var out Forced
	var artifactID uuid.UUID
	res, replayed, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: a.d.Lease,
		Call: func(ctx context.Context, _ bool) error {
			if target == "" {
				return nil
			}
			if err := a.d.Steps.ForceForward(ctx, id, view, target, "force-forward-"+view.ID.String()+"-"+key.Value); err != nil {
				return stepError(err)
			}
			return nil
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			var err error
			out, artifactID, err = a.abandon(ctx, id, d, recordVersion, entryID, text)
			return idempotency.Result{Status: 200, Type: resultDeliverable, ID: d.ID, ArtifactID: artifactID}, err
		},
	})
	if err != nil || !replayed {
		return out, replayed, err
	}
	d, err = a.deliverable(ctx, id.TenantID, tenderID, d.ID)
	return Forced{Moved: Moved{Deliverable: d, ArtifactVoided: res.ArtifactID != uuid.Nil}}, true, err
}

// forwardPlan finds whether a node of the Deliverable is live and, when one is, the node to force the workflow to.
func (a *Authoring) forwardPlan(ctx context.Context, id identity.Identity, d authoring.Deliverable) (string, portlc.InstanceView, error) {
	workflowID, versionID, instance, err := a.d.Store.StageWorkflow(ctx, id.TenantID, d.StageID)
	if err != nil || instance == nil {
		return "", portlc.InstanceView{}, err
	}
	view, err := a.d.Steps.InstanceView(ctx, id, *instance)
	if err != nil {
		return "", view, stepError(err)
	}
	if !slices.ContainsFunc(view.LiveNodes, func(n string) bool { return d.Nodes.TierOf(n) != 0 }) {
		return "", view, nil
	}
	nodes, err := a.d.Catalog.Nodes(ctx, id, workflowID, versionID)
	if err != nil {
		return "", view, err
	}
	target, ok := forwardTarget(d, nodes, view.LiveNodes)
	if !ok {
		return "", view, errcode.New(errcode.WorkflowStepConflict, "the plan names no single node that follows the Deliverable")
	}
	return target, view, nil
}

func (a *Authoring) abandon(ctx context.Context, id identity.Identity, d authoring.Deliverable, recordVersion int64, entryID uuid.UUID, text *evidence.Text) (Forced, uuid.UUID, error) {
	if _, err := a.d.Tenders.Lock(ctx, id.TenantID, d.TenderID); err != nil {
		return Forced{}, uuid.Nil, err
	}
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return Forced{}, uuid.Nil, err
	}
	if locked.RecordVersion != recordVersion {
		return Forced{}, uuid.Nil, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", locked.RecordVersion)
	}
	if locked.State == authoring.DeliverableAbandoned {
		return Forced{}, uuid.Nil, errcode.New(errcode.DeliverableAbandoned, "")
	}
	after, moved, err := abandonRows(ctx, a.d.Store, locked)
	if errors.Is(err, authoring.ErrNotFound) {
		return Forced{}, uuid.Nil, errcode.New(errcode.OptimisticLockConflict, "")
	}
	if err != nil {
		return Forced{}, uuid.Nil, err
	}
	if err := a.cancelStartingRuns(ctx, id, locked); err != nil {
		return Forced{}, uuid.Nil, err
	}
	artifactID, err := a.d.Artifacts.Void(ctx, id.TenantID, d.TenderID, d.ID, authoring.CauseAbandoned, person(id), id.RequestID)
	if err != nil {
		return Forced{}, uuid.Nil, err
	}
	voided := artifactID != uuid.Nil
	from := locked.State
	e, err := a.d.Evidence.Append(ctx, evidence.Draft{
		ID: entryID, TenantID: id.TenantID, ChainKey: d.TenderID, OccurredAt: a.now(), EntryType: authoring.EntryDeliverableMoved,
		Actor: person(id), TraceID: id.RequestID, Text: text,
		Payload: authoring.MovedFacts(after, &from, authoring.CauseAbandoned, moved, &text.SHA256),
	})
	if err != nil {
		return Forced{}, uuid.Nil, err
	}
	if err := a.enqueue(ctx, id.TenantID, d.TenderID, authoring.EventDeliverableChanged, authoring.ChangedEvent(after, e.Seq, a.now())); err != nil {
		return Forced{}, uuid.Nil, err
	}
	if err := a.enqueue(ctx, id.TenantID, d.TenderID, authoring.EventDeliverableAbandoned, map[string]any{
		"tender_id": d.TenderID, "deliverable_id": d.ID, "stage_id": d.StageID, "owning_department_id": d.OwningDepartmentID,
		"abandoned_by": id.UserID, "section_count": len(moved), "artifact_voided": voided, "reason_hash": text.SHA256, "cause": "by_user",
		"occurred_at": a.at(), "chain_seq": e.Seq,
	}); err != nil {
		return Forced{}, uuid.Nil, err
	}
	payload, err := a.d.Tenders.DepartmentsChanged(ctx, id.TenantID, d.TenderID, e.Seq)
	if err != nil {
		return Forced{}, uuid.Nil, err
	}
	err = a.enqueue(ctx, id.TenantID, d.TenderID, lifecycle.EventDepartmentsChanged, payload)
	return Forced{Moved: Moved{Deliverable: after, ArtifactVoided: voided}}, artifactID, err
}
