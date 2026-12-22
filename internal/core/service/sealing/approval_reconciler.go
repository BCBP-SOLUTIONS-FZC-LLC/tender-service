package sealing

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const approvalJob = "approval_reconciler"

// ResultArtifactApproval is the result type of an approval's idempotency row, which its request records at its claim.
const ResultArtifactApproval = resultApproval

var (
	_ port.StaleRepair = (*ArtifactService)(nil)

	errRowGone = errors.New("the idempotency row is gone")
)

// RepairStale finishes an approval a request left behind between its sealed object and its effect transaction: it writes
// the approval or the unattached attempt from the object's metadata and the task, or releases the row when no object
// exists (§7.4.14 steps 2 to 7). It never completes a step.
func (s *ArtifactService) RepairStale(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	var a sealing.Artifact
	var rec *idempotency.Record
	err := s.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		var err error
		if rec, err = s.d.Idempotency.Lookup(ctx, row.TenantID, row.Key); err != nil || rec == nil || rec.Result != nil {
			return err
		}
		a, err = s.d.Store.Artifact(ctx, row.TenantID, row.ResultID)
		return err
	})
	switch {
	case errors.Is(err, sealing.ErrNotFound):
		return s.release(ctx, row)
	case err != nil:
		return port.StaleLeft, err
	case rec == nil || rec.Result != nil:
		return port.StaleLeft, nil
	case a.State != sealing.ArtifactRendered:
		return s.settle(ctx, row, rec, a)
	}
	info, err := s.d.Sealed.HeadSealed(ctx, sealing.SealedKey(row.TenantID, a.ID))
	if errors.Is(err, port.ErrObjectMissing) {
		return s.release(ctx, row)
	}
	if err != nil {
		return port.StaleLeft, err
	}
	return s.finish(ctx, row, rec, a, info)
}

// settle completes the row of an artifact that is no longer rendered: a sealed artifact answers as the approval did, an
// unattached one as its conflict (§7.4.14 step 2). A voided one holds neither answer, so its row is released.
func (s *ArtifactService) settle(ctx context.Context, row port.StaleRow, rec *idempotency.Record, a sealing.Artifact) (port.StaleOutcome, error) {
	status := 200
	switch a.State {
	case sealing.ArtifactSealed:
	case sealing.ArtifactUnattached:
		status = 409
	case sealing.ArtifactRendered, sealing.ArtifactVoided:
		return s.release(ctx, row)
	}
	return s.complete(ctx, row, rec, func(context.Context) (idempotency.Result, error) {
		return idempotency.Result{Status: status, Type: resultApproval, ID: a.ID}, nil
	})
}

// release deletes the row of an approval whose object was never stored, so the approver's retry runs from the start.
func (s *ArtifactService) release(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	err := s.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		return s.d.Idempotency.Release(ctx, row.TenantID, row.Key)
	})
	if err != nil {
		return port.StaleLeft, err
	}
	return port.StaleReleased, nil
}

// finish reads the task with the approver the object's metadata names and writes what its state shows: the approval for
// a task the approver completed, the unattached attempt for a task completed by another person or reassigned, nothing
// for a task still open (§7.4.14 steps 4 to 7).
func (s *ArtifactService) finish(ctx context.Context, row port.StaleRow, rec *idempotency.Record, a sealing.Artifact, info port.SealedInfo) (port.StaleOutcome, error) {
	approver, err := uuid.Parse(info.Metadata[metaApprover])
	if err != nil {
		return port.StaleLeft, errors.New("the sealed object names no approver")
	}
	tenderID, err := uuid.Parse(info.Metadata[metaTender])
	if err != nil {
		return port.StaleLeft, errors.New("the sealed object names no Tender")
	}
	taskID, err := uuid.Parse(info.Metadata[metaTask])
	if err != nil {
		return port.StaleLeft, errors.New("the sealed object names no task")
	}
	// The reads below run outside a transaction, and row-level security answers none of them without the tenant.
	if scoper, ok := s.d.Tx.(port.TenantScoper); ok {
		ctx = scoper.Scope(ctx, row.TenantID)
	}
	who := identity.Identity{
		TenantID: row.TenantID, UserID: approver, Roles: identity.ParseList(info.Metadata[metaRoles]),
		Departments: identity.ParseDepartments(info.Metadata[metaDepartments]), RequestID: approvalJob,
	}
	task, err := s.d.Steps.Task(ctx, who, taskID)
	var gone *portlc.EngineError
	switch {
	case errors.As(err, &gone) && gone.Code == "TASK_NOT_FOUND":
		task = portlc.Task{}
	case err != nil:
		return port.StaleLeft, err
	}
	attached := task.CompletedBy(approver)
	if !attached && heldBy(task, approver) {
		return port.StaleLeft, nil
	}

	var d authoring.Deliverable
	var versions map[uuid.UUID]authoring.ContentVersion
	err = s.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		var err error
		if d, err = s.deliverable(ctx, row.TenantID, tenderID, a.DeliverableID); err != nil {
			return err
		}
		versions, err = s.d.Handoff.ContentVersions(ctx, row.TenantID, a.SourceVersions)
		return err
	})
	if err != nil {
		return port.StaleLeft, err
	}
	r := ready{t: lifecycle.Tender{ID: tenderID}, d: d, artifact: a, reuse: &info}
	if r.authTime, err = time.Parse(time.RFC3339Nano, info.Metadata[metaAuthTime]); err != nil {
		return port.StaleLeft, errors.New("the sealed object names no authentication time")
	}
	// A read that fails leaves the item for the next run (§7.1.22 step 4).
	if attached {
		if r.packages, err = s.planPackageList(ctx, who, tenderID, d); err != nil {
			return port.StaleLeft, err
		}
	}
	var st sealState
	if st.seal, st.cited, err = s.sealWith(ctx, who, r, versions); err != nil {
		return port.StaleLeft, err
	}
	st.attached = attached
	return s.complete(ctx, row, rec, func(ctx context.Context) (idempotency.Result, error) { return s.record(ctx, who, r, st) })
}

// heldBy is a task still open for the user: not completed, and assigned to them.
func heldBy(t portlc.Task, user uuid.UUID) bool {
	if t.Status != "READY" && t.Status != "IN_PROGRESS" {
		return false
	}
	return slices.ContainsFunc(t.Assignments, func(a portlc.Assignment) bool { return a.UserID == user && a.Active })
}

// complete runs the effect and completes the row in one transaction, after locking the row. A row another writer
// completed meanwhile ends the case (§8.6 rule 3).
func (s *ArtifactService) complete(ctx context.Context, row port.StaleRow, rec *idempotency.Record,
	effect func(ctx context.Context) (idempotency.Result, error),
) (port.StaleOutcome, error) {
	outcome := port.StaleRepaired
	err := s.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		locked, err := s.d.Idempotency.Claim(ctx, row.TenantID, row.Key, rec.Fingerprint, nil)
		if err != nil {
			return err
		}
		switch {
		case locked == nil:
			return errRowGone
		case locked.Result != nil:
			outcome = port.StaleLeft
			return nil
		}
		res, err := effect(ctx)
		if err != nil {
			return err
		}
		return s.d.Idempotency.Complete(ctx, row.TenantID, row.Key, res)
	})
	if errors.Is(err, errRowGone) {
		return port.StaleLeft, nil
	}
	if err != nil {
		return port.StaleLeft, err
	}
	return outcome, nil
}
