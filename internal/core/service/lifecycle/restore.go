package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

const (
	restoreJob       = "restore_reconciliation"
	restoreBatchSize = 100
	// unreadableListed bounds the Stages one report names.
	unreadableListed = 50
	// engineListed bounds the instances and the Deliverables one report names for each finding.
	engineListed = 50
	// stageLookupBatch is the number of Stage ids one lookup carries.
	stageLookupBatch = 500
)

// notCovered names the reconciliations of §20.6 that need a read the service's clients lack. A tenant's report
// carries the list, so the operator finishes them by the runbook.
var notCovered = []string{
	"state moves, Register issues and events of a recreated Submission record (the row and its evidence entry are recreated)",
	"LLM subsystem versions and runs (no read of version states or of a tenant's runs)",
	"key destructions and erasures applied after the restore point, which the report lists from the Audit Log for the operator to run again",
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
	// EngineInstances counts the live instances the engine listed for the tenant. StrayInstances counts those whose
	// business key matches no Stage, and StrayListed names the first of them. DeliverablesBehind counts the Deliverables
	// in an earlier state than the step their instance holds, and BehindListed names the first of them, for a Tender
	// Admin's force-back.
	// EngineUnreadable is true when the engine's list of the tenant's instances failed, and EngineUnreadableReason is the
	// failure. The engine rows are then not reconciled, and the evidence and recovery steps ran all the same.
	EngineUnreadable       bool
	EngineUnreadableReason string
	EngineInstances        int
	StrayInstances         int
	StrayListed            []StrayInstance
	DeliverablesBehind     int
	BehindListed           []BehindDeliverable
	// ChainsVerified and ChainsBroken count the tenant's chains recomputed after the repairs, and those that failed.
	ChainsVerified int
	ChainsBroken   int
	// SealedRecreated counts the sealed objects whose row was recreated, SealedNotRecreated those found with no row and
	// left, and SealedListed names the first of them with the reason.
	SealedRecreated    int
	SealedNotRecreated int
	SealedListed       []portlc.UnrecreatedObject
	// Scans is what the scan states of the tenant's files needed.
	Scans portlc.ScanRecovery
	// AuditLogUnreadable is true when the Audit Log read failed, and AuditLogUnreadableReason is the failure. Nothing was
	// replayed then, and the tenant is left for another run.
	AuditLogUnreadable       bool
	AuditLogUnreadableReason string
	// RestrictionsReplayed counts the Tenders restricted again. RestrictionsNotReplayed counts the restrictions found with no
	// Tender or with an unreadable payload, and RestrictionsListed names the first of them.
	RestrictionsReplayed    int
	RestrictionsNotReplayed int
	RestrictionsListed      []ReplayFinding
	// ErasureRequestsReplayed counts the requests filed again. ErasureRequestsNotReplayed counts those the restored
	// database cannot hold, and ErasureRequestsListed names the first of them.
	ErasureRequestsReplayed    int
	ErasureRequestsNotReplayed int
	ErasureRequestsListed      []ReplayFinding
	// ErasuresUnresolved counts the applied erasures whose request the database does not hold, and ErasuresListed names the
	// first of them.
	ErasuresUnresolved int
	ErasuresListed     []ReplayFinding
	// Departures counts the key destructions the Audit Log holds after the restore point, and DeparturesListed names the
	// first of them.
	Departures       int
	DeparturesListed []LostDeparture
	NotCovered       []string
}

// StrayInstance is a live engine instance whose business key names no Stage of the tenant.
type StrayInstance struct {
	InstanceID  uuid.UUID
	SubjectID   string
	BusinessKey string
	Status      lifecycle.InstanceStatus
}

// BehindDeliverable is a Deliverable in an earlier state than the step its instance holds. EngineState is the state
// that step stands for.
type BehindDeliverable struct {
	DeliverableID uuid.UUID
	StageID       uuid.UUID
	InstanceID    uuid.UUID
	State         authoring.DeliverableState
	EngineState   authoring.DeliverableState
}

// ChainVerifier recomputes every chain of one tenant and records the verdicts (§3.9).
type ChainVerifier interface {
	Tenant(ctx context.Context, tenantID uuid.UUID) (svcevidence.Report, error)
}

// Restore is the post-restore reconciliation job (§20.6). It runs once after a database restore, one tenant at a
// time, while RESTORE_HOLD is set.
type Restore struct {
	tx          port.Transactor
	store       portlc.RestoreStore
	engineStore portlc.EngineStore
	engine      portlc.WorkflowEngine
	evidence    port.EvidenceLog
	chains      ChainVerifier
	sealed      portlc.SealedRecoverer
	scans       portlc.ScanRecoverer
	replay      *auditReplay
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

// WithChains recomputes the tenant's chains after the repairs (§20.6 row Evidence chains).
func (r *Restore) WithChains(v ChainVerifier) *Restore {
	r.chains = v
	return r
}

// WithSealed recreates the rows of the sealed objects written after the restore point (§20.6 row Object storage).
func (r *Restore) WithSealed(s portlc.SealedRecoverer) *Restore {
	r.sealed = s
	return r
}

// WithScans brings the scan states of the restored files back to what their objects prove (§20.6 row Scan states).
func (r *Restore) WithScans(s portlc.ScanRecoverer) *Restore {
	r.scans = s
	return r
}

// RunOnce reconciles every tenant that has a chain, once, and returns a report for each. A tenant that fails is left
// for another run, and the run reports the failure. A tenant whose RestoreApplied entry for the point exists is not
// appended to again.
func (r *Restore) RunOnce(ctx context.Context, point time.Time) ([]RestoreReport, error) {
	var reports []RestoreReport
	var after *uuid.UUID
	failed := 0
	for {
		tenants, err := r.store.ClaimRestoreTenants(ctx, after, r.batch)
		if err != nil {
			return reports, err
		}
		for _, id := range tenants {
			rep, err := r.tenant(ctx, id, point)
			reports = append(reports, rep)
			if err != nil {
				failed++
				r.log.Error("restore reconciliation failed", map[string]any{"cronjob": restoreJob, "tenant_id": id.String(), "error": err.Error()})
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
	if err := r.engineGaps(ctx, &rep); err != nil {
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
	if err == nil {
		err = r.reconcileObjects(ctx, &rep, point)
	}
	if err == nil && r.scans != nil {
		rep.Scans, err = r.scans.RecoverScans(ctx, id)
	}
	if err == nil {
		// The chains are recomputed whatever the replay did, so the entries it did append are verified (§20.6 row Evidence
		// chains).
		replayErr := r.replayAudit(ctx, &rep, point)
		err = errors.Join(replayErr, r.verifyChains(ctx, &rep))
	}
	r.log.Info("restore reconciliation report", map[string]any{
		"cronjob": restoreJob, "tenant_id": id.String(), "restore_applied": rep.RestoreApplied, "superseded_anchors": rep.SupersededAnchors,
		"copy_resync_requested": rep.CopyResyncRequested, "instances_checked": rep.InstancesChecked, "instances_ended": rep.InstancesEnded,
		"instances_unreadable": rep.InstancesUnreadable, "unreadable_stages": rep.UnreadableStages,
		"engine_unreadable": rep.EngineUnreadable, "engine_unreadable_reason": rep.EngineUnreadableReason,
		"engine_instances": rep.EngineInstances, "stray_instances": rep.StrayInstances, "stray_listed": rep.StrayListed,
		"deliverables_behind": rep.DeliverablesBehind, "behind_listed": rep.BehindListed, "chains_verified": rep.ChainsVerified,
		"chains_broken": rep.ChainsBroken, "sealed_recreated": rep.SealedRecreated, "sealed_not_recreated": rep.SealedNotRecreated,
		"sealed_listed": rep.SealedListed, "scans_asked": rep.Scans.Asked, "scans_restored": rep.Scans.Restored,
		"scans_unproven": rep.Scans.Unproven, "scans_missing": rep.Scans.Missing, "scans_listed": rep.Scans.Listed,
		"blocked_copies": rep.Scans.Blocked, "blocked_copies_listed": rep.Scans.BlockedList, "audit_log_unreadable": rep.AuditLogUnreadable,
		"audit_log_unreadable_reason": rep.AuditLogUnreadableReason, "restrictions_replayed": rep.RestrictionsReplayed,
		"restrictions_not_replayed": rep.RestrictionsNotReplayed, "restrictions_listed": rep.RestrictionsListed,
		"erasure_requests_replayed": rep.ErasureRequestsReplayed, "erasure_requests_not_replayed": rep.ErasureRequestsNotReplayed,
		"erasure_requests_listed": rep.ErasureRequestsListed, "erasures_unresolved": rep.ErasuresUnresolved,
		"erasures_listed": rep.ErasuresListed, "departures": rep.Departures, "departures_listed": rep.DeparturesListed,
		"not_covered": rep.NotCovered,
	})
	return rep, err
}

// reconcileObjects recreates the rows of the sealed objects written after the restore point that the object carries
// enough to rebuild, and lists the others (§20.6 row Object storage).
func (r *Restore) reconcileObjects(ctx context.Context, rep *RestoreReport, point time.Time) error {
	if r.sealed == nil {
		return nil
	}
	got, err := r.sealed.RecoverSealed(ctx, rep.TenantID, point)
	rep.SealedRecreated, rep.SealedNotRecreated, rep.SealedListed = got.Recreated, got.NotRecreated, got.Listed
	return err
}

// verifyChains recomputes every chain of the tenant after the repairs, so the verdicts cover the entries the run appended
// (§20.6 row Evidence chains).
func (r *Restore) verifyChains(ctx context.Context, rep *RestoreReport) error {
	if r.chains == nil {
		return nil
	}
	got, err := r.chains.Tenant(ctx, rep.TenantID)
	rep.ChainsVerified, rep.ChainsBroken = got.Chains, got.Broken
	return err
}

// engineGaps lists what the restore left disagreeing with the engine and changes nothing: a live instance whose business
// key names no Stage, and a Deliverable in an earlier state than the step its instance holds (§20.6 row Workflow
// Engine). The engine's events after the restore point are not replayed. A failed list is recorded in the report and
// does not fail the tenant, so the evidence and recovery steps run whatever the engine's state. A failed read of the
// service's own database fails the tenant.
func (r *Restore) engineGaps(ctx context.Context, rep *RestoreReport) error {
	live, err := r.engine.ListLiveInstances(ctx, rep.TenantID)
	if err != nil {
		rep.EngineUnreadable, rep.EngineUnreadableReason = true, err.Error()
		return nil
	}
	rep.EngineInstances = len(live)
	var keys []uuid.UUID
	for _, inst := range live {
		if id, err := uuid.Parse(inst.BusinessKey); err == nil {
			keys = append(keys, id)
		}
	}
	stages, err := r.stagesAmong(ctx, rep.TenantID, keys)
	if err != nil {
		return err
	}
	held := map[uuid.UUID]portlc.Instance{}
	var present []uuid.UUID
	for _, inst := range live {
		id, perr := uuid.Parse(inst.BusinessKey)
		if perr != nil || !stages[id] {
			rep.StrayInstances++
			if len(rep.StrayListed) < engineListed {
				rep.StrayListed = append(rep.StrayListed, StrayInstance{
					InstanceID: inst.ID, SubjectID: inst.SubjectID, BusinessKey: inst.BusinessKey, Status: inst.Status,
				})
			}
			continue
		}
		held[id] = inst
		present = append(present, id)
	}
	for chunk := range slices.Chunk(present, stageLookupBatch) {
		steps, err := r.store.OpenDeliverablesOfStages(ctx, rep.TenantID, chunk)
		if err != nil {
			return err
		}
		for _, d := range steps {
			inst := held[d.StageID]
			nodes := authoring.NodeKeys{Prepare: d.Prepare, Review: d.Review, Approve: d.Approve}
			tier := nodes.HeldTier(inst.LiveNodes)
			state := authoring.DeliverableState(d.State)
			if !authoring.BehindStep(state, tier) {
				continue
			}
			rep.DeliverablesBehind++
			if len(rep.BehindListed) < engineListed {
				rep.BehindListed = append(rep.BehindListed, BehindDeliverable{
					DeliverableID: d.DeliverableID, StageID: d.StageID, InstanceID: inst.ID, State: state, EngineState: authoring.LandingState(tier),
				})
			}
		}
	}
	return nil
}

// stagesAmong is the set of ids that name a Stage of the tenant, looked up in batches.
func (r *Restore) stagesAmong(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	found := map[uuid.UUID]bool{}
	for chunk := range slices.Chunk(ids, stageLookupBatch) {
		got, err := r.store.StagesAmong(ctx, tenantID, chunk)
		if err != nil {
			return nil, err
		}
		for _, id := range got {
			found[id] = true
		}
	}
	return found, nil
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
