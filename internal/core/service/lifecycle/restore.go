package lifecycle

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	restoreJob       = "restore_reconciliation"
	restoreBatchSize = 100
	// unreadableListed bounds the Stages one report names.
	unreadableListed = 50
)

// notCovered names the reconciliations of §20.6 that need a read the service's clients lack. A tenant's report
// carries the list, so the operator finishes them by the runbook.
var notCovered = []string{
	"sealed objects newer than the restore point (no listing of the artifact bucket)",
	"engine instances with no Stage and Deliverables behind their step (no read of a tenant's instances)",
	"LLM subsystem versions and runs (no read of version states or of a tenant's runs)",
	"Audit Log entries after the restore point: restrictions, erasure requests and applications, departures (no tenant entry read)",
}

// RestoreReport is what the reconciliation of one tenant did.
type RestoreReport struct {
	TenantID            uuid.UUID
	RestoreApplied      bool
	SupersededAnchors   int
	CopyResyncRequested bool
	InstancesChecked    int
	InstancesEnded      int
	InstancesUnreadable int
	UnreadableStages    []uuid.UUID
	NotCovered          []string
}

// Restore is the post-restore reconciliation job (§20.6). It runs once after a database restore, one tenant at a
// time, while RESTORE_HOLD is set.
type Restore struct {
	tx          port.Transactor
	store       portlc.RestoreStore
	engineStore portlc.EngineStore
	engine      portlc.WorkflowEngine
	evidence    port.EvidenceLog
	log         port.Logger
	batch       int
	now         func() time.Time
}

func NewRestore(tx port.Transactor, store portlc.RestoreStore, engineStore portlc.EngineStore, engine portlc.WorkflowEngine,
	log port.EvidenceLog, logger port.Logger, batch int,
) *Restore {
	if batch <= 0 {
		batch = restoreBatchSize
	}
	return &Restore{
		tx: tx, store: store, engineStore: engineStore, engine: engine, evidence: log, log: logger, batch: batch, now: time.Now,
	}
}

// RunOnce reconciles every tenant whose chains changed at or after the restore point and returns a report for each.
// A tenant that fails is left for another run, and the run reports the failure.
func (r *Restore) RunOnce(ctx context.Context, point time.Time) ([]RestoreReport, error) {
	var reports []RestoreReport
	var after *uuid.UUID
	failed := 0
	for {
		tenants, err := r.store.ClaimRestoreTenants(ctx, point, after, r.batch)
		if err != nil {
			return reports, err
		}
		for _, id := range tenants {
			rep, err := r.tenant(ctx, id, point)
			reports = append(reports, rep)
			if err != nil {
				failed++
				r.log.Error("restore reconciliation failed", map[string]any{"job": restoreJob, "tenant_id": id.String(), "error": err.Error()})
			}
		}
		if len(tenants) < r.batch {
			break
		}
		after = &tenants[len(tenants)-1]
	}
	if failed > 0 {
		return reports, fmt.Errorf("%d tenants left for another run", failed)
	}
	return reports, nil
}

func (r *Restore) tenant(ctx context.Context, id uuid.UUID, point time.Time) (RestoreReport, error) {
	rep := RestoreReport{TenantID: id, NotCovered: notCovered}
	if err := r.instances(ctx, &rep); err != nil {
		return rep, err
	}
	err := r.tx.RunInTenantTx(ctx, id, func(ctx context.Context) error {
		rep.RestoreApplied, rep.CopyResyncRequested, rep.SupersededAnchors = false, false, 0
		done, err := r.store.RestoreAppliedRecorded(ctx, id, lifecycle.RestorePointText(point))
		if err != nil || done {
			return err
		}
		anchors, err := r.store.SupersededAnchors(ctx, id, point)
		if err != nil {
			return err
		}
		if _, err := r.evidence.Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: id, ChainKey: id, OccurredAt: r.now(), EntryType: lifecycle.EntryRestoreApplied,
			Actor: evidence.JobActor(restoreJob), Payload: lifecycle.RestoreFacts(point, anchors),
		}); err != nil {
			return err
		}
		if rep.CopyResyncRequested, err = r.store.RequestCopyResync(ctx, id); err != nil {
			return err
		}
		rep.RestoreApplied, rep.SupersededAnchors = true, len(anchors)
		return nil
	})
	r.log.Info("restore reconciliation report", map[string]any{
		"job": restoreJob, "tenant_id": id.String(), "restore_applied": rep.RestoreApplied, "superseded_anchors": rep.SupersededAnchors,
		"copy_resync_requested": rep.CopyResyncRequested, "instances_checked": rep.InstancesChecked, "instances_ended": rep.InstancesEnded,
		"instances_unreadable": rep.InstancesUnreadable, "unreadable_stages": rep.UnreadableStages, "not_covered": rep.NotCovered,
	})
	return rep, err
}

// instances reads each live instance of the tenant from the engine and records what the engine's events would have:
// an ended instance ends its Stage's call, and any other status is shown on the Stage. An instance the engine does
// not answer for is listed and left as it is.
func (r *Restore) instances(ctx context.Context, rep *RestoreReport) error {
	live, err := r.store.LiveInstances(ctx, rep.TenantID)
	if err != nil {
		return err
	}
	for _, li := range live {
		rep.InstancesChecked++
		inst, err := r.engine.Instance(ctx, rep.TenantID, li.InstanceID)
		if err != nil {
			rep.InstancesUnreadable++
			if len(rep.UnreadableStages) < unreadableListed {
				rep.UnreadableStages = append(rep.UnreadableStages, li.StageID)
			}
			continue
		}
		err = r.tx.RunInTenantTx(ctx, rep.TenantID, func(ctx context.Context) error {
			if inst.Status.Ended() {
				return r.engineStore.RecordEnded(ctx, rep.TenantID, li.StageID)
			}
			return r.engineStore.SetStatus(ctx, rep.TenantID, li.StageID, lifecycle.InstanceStatusText(inst.Status), r.now())
		})
		if err != nil {
			return err
		}
		if inst.Status.Ended() {
			rep.InstancesEnded++
		}
	}
	return nil
}
