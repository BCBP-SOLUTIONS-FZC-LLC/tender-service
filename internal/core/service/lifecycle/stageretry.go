package lifecycle

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	stageRetryJob = "stage_retry"

	OpStageStart    = "stage_start"
	OpStagePause    = "stage_pause"
	OpStageResume   = "stage_resume"
	OpStageCancel   = "stage_cancel"
	OpStageBaseDate = "stage_base_date"
)

type StageRetryConfig struct {
	Policy lifecycle.RetryPolicy
	Lease  time.Duration
	Batch  int
}

// StageRetry is the Stage retry job of §7.1.20.
type StageRetry struct {
	cfg      StageRetryConfig
	tx       port.Transactor
	store    portlc.EngineStore
	engine   portlc.WorkflowEngine
	evidence port.EvidenceLog
	outbox   port.Outbox
	log      port.Logger
	stages   portauth.StageDeliverables
	metrics  port.Metrics
	now      func() time.Time
	newID    func() uuid.UUID
}

// WithDeliverables names the module that abandons a cancelled Stage's Deliverables (§7.3.31).
func (r *StageRetry) WithDeliverables(d portauth.StageDeliverables) *StageRetry {
	r.stages = d
	return r
}

func (r *StageRetry) WithMetrics(m port.Metrics) *StageRetry {
	r.metrics = m
	return r
}

// engineCall counts a start, pause, resume or cancel by its result (§13.4 stage_engine_calls_total).
func (r *StageRetry) engineCall(op, result string) {
	r.metrics.StageEngineCall(strings.TrimPrefix(op, "stage_"), result)
}

func NewStageRetry(cfg StageRetryConfig, tx port.Transactor, store portlc.EngineStore, engine portlc.WorkflowEngine,
	log port.EvidenceLog, out port.Outbox, logger port.Logger,
) *StageRetry {
	return &StageRetry{
		cfg: cfg, tx: tx, store: store, engine: engine, evidence: log, outbox: out, log: logger,
		metrics: port.NopMetrics{}, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) },
	}
}

// RunOnce claims the due Stages and makes one engine call for each. A failed
// Stage is logged and left to its next attempt.
func (r *StageRetry) RunOnce(ctx context.Context) (int, error) {
	refs, err := r.store.ClaimEngineCalls(ctx, r.cfg.Batch, r.cfg.Lease)
	if err != nil {
		return 0, err
	}
	port.FullBatch(ctx, len(refs), r.cfg.Batch)
	for _, ref := range refs {
		if _, err := r.process(ctx, ref); err != nil {
			port.ItemResult(ctx, port.ItemRetry)
			r.log.Error("stage engine call failed", map[string]any{
				"workload": stageRetryJob, "tenant_id": ref.TenantID.String(), "stage_id": ref.StageID.String(), "error": err.Error(),
			})
		}
		port.Tick(ctx)
	}
	return len(refs), nil
}

// StartInline sends a person's start of a Stage inline after its commit (§7.1.21 step 13). It returns the
// engine's code when the start was refused and the Stage ended, else an empty string. A start the Stage retry
// job holds, or one that fails, is left to the job.
func (r *StageRetry) StartInline(ctx context.Context, tenantID, _, stageID uuid.UUID, timeout time.Duration) string {
	claimed, err := r.store.ClaimStageStart(ctx, tenantID, stageID, r.cfg.Lease)
	if err != nil || !claimed {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	code, err := r.process(ctx, portlc.StageRef{TenantID: tenantID, StageID: stageID})
	if err != nil {
		r.log.Warn("inline start left to the job", map[string]any{"stage_id": stageID.String(), "error": err.Error()})
	}
	return code
}

// Settle makes the pending calls of a Tender's Stages that have an instance,
// in parallel, each within its own timeout and all within the budget. A call
// not finished stays for the job (§7.1.8 step 7, §7.1.9 step 7).
func (r *StageRetry) Settle(ctx context.Context, tenantID, tenderID uuid.UUID, each, budget time.Duration) {
	ids, err := r.store.ClaimTenderEngineCalls(ctx, tenantID, tenderID, r.cfg.Lease)
	if err != nil {
		r.log.Warn("inline engine calls skipped", map[string]any{"tender_id": tenderID.String(), "error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			cctx, done := context.WithTimeout(ctx, each)
			defer done()
			if _, err := r.process(cctx, portlc.StageRef{TenantID: tenantID, StageID: id}); err != nil {
				r.log.Warn("inline engine call left to the job", map[string]any{"stage_id": id.String(), "error": err.Error()})
			}
		})
	}
	wg.Wait()
}

// process makes the one engine call a Stage needs. It returns the engine's code when it refused a start
// that then ended.
func (r *StageRetry) process(ctx context.Context, ref portlc.StageRef) (string, error) {
	st, err := r.store.EngineStage(ctx, ref.TenantID, ref.StageID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		port.ItemResult(ctx, port.ItemSkipped)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var inst portlc.Instance
	if st.InstanceID != nil {
		if inst, err = r.engine.Instance(ctx, st.TenantID, *st.InstanceID); err != nil {
			return "", r.failed(ctx, st, operation(st), err)
		}
	}
	action := lifecycle.NextEngineAction(st, inst.Status)
	if action == lifecycle.ActionStart {
		return r.start(ctx, st)
	}
	return "", r.call(ctx, st, inst, action)
}

func (r *StageRetry) call(ctx context.Context, st lifecycle.EngineStage, inst portlc.Instance, action lifecycle.EngineAction) error {
	switch action {
	case lifecycle.ActionStart, lifecycle.ActionNone:
	case lifecycle.ActionApplyCancelled:
		return r.applied(ctx, st, lifecycle.PostureCancelled)
	case lifecycle.ActionApplyPaused:
		return r.applied(ctx, st, lifecycle.PosturePaused)
	case lifecycle.ActionApplyRunning:
		return r.applied(ctx, st, lifecycle.PostureRunning)
	case lifecycle.ActionRecordEnded:
		return r.result(ctx, st, func(ctx context.Context) error { return r.store.RecordEnded(ctx, st.TenantID, st.ID) })
	case lifecycle.ActionPause:
		return r.signal(ctx, st, OpStagePause, r.engine.Pause(ctx, st.TenantID, inst))
	case lifecycle.ActionResume:
		return r.signal(ctx, st, OpStageResume, r.engine.Resume(ctx, st.TenantID, inst))
	case lifecycle.ActionCancel:
		return r.signal(ctx, st, OpStageCancel, r.engine.Cancel(ctx, st.TenantID, inst))
	case lifecycle.ActionMoveBaseDate:
		return r.moveBaseDate(ctx, st, inst)
	}
	return nil
}

func (r *StageRetry) start(ctx context.Context, st lifecycle.EngineStage) (string, error) {
	inst, err := r.engine.Start(ctx, st.TenantID, portlc.StartRequest{
		WorkflowVersionID: st.WorkflowVersionID, TenderID: st.TenderID, StageID: st.ID,
		OverrideMap: st.AssigneeOverrides, BaseDate: st.BaseDate, StartedBy: st.StartedBySubjectID,
	})
	applied := st.BaseDate
	if kind, ok := portlc.EngineErrorKindOf(err); ok && kind == portlc.EngineDuplicate {
		var found bool
		inst, found, err = r.engine.FindByBusinessKey(ctx, st.TenantID, st.TenderID, st.ID)
		if err == nil && !found {
			err = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "DUPLICATE_BUSINESS_KEY"}
		}
		applied = inst.BaseDate
	}
	if err == nil {
		r.engineCall(OpStageStart, "applied")
		return "", r.result(ctx, st, func(ctx context.Context) error {
			return r.store.RecordStartAccepted(ctx, st.TenantID, st.ID, inst.ID, applied)
		})
	}
	if kind, _ := portlc.EngineErrorKindOf(err); kind == portlc.EngineRefused &&
		(!st.StartedByService || st.Attempts+1 >= r.cfg.Policy.MaxTries) {
		r.engineCall(OpStageStart, "refused")
		code := errorCode(err)
		return code, r.endStart(ctx, st, code, nodeKeysOf(err))
	}
	r.engineCall(OpStageStart, "retry")
	return "", r.failed(ctx, st, OpStageStart, err)
}

func (r *StageRetry) signal(ctx context.Context, st lifecycle.EngineStage, op string, err error) error {
	kind, isEngine := portlc.EngineErrorKindOf(err)
	switch {
	case err == nil:
		r.engineCall(op, "applied")
		return r.applied(ctx, st, st.Wanted)
	case op == OpStageCancel && isEngine && kind == portlc.EngineAlreadyTerminal:
		r.engineCall(op, "applied")
		return r.applied(ctx, st, lifecycle.PostureCancelled)
	}
	r.engineCall(op, "retry")
	return r.failed(ctx, st, op, err)
}

func (r *StageRetry) moveBaseDate(ctx context.Context, st lifecycle.EngineStage, inst portlc.Instance) error {
	if st.BaseDate == nil {
		return nil
	}
	if err := r.engine.MoveBaseDate(ctx, st.TenantID, inst, *st.BaseDate); err != nil {
		return r.failed(ctx, st, OpStageBaseDate, err)
	}
	return r.result(ctx, st, func(ctx context.Context) error {
		return r.store.RecordBaseDateApplied(ctx, st.TenantID, st.ID, *st.BaseDate)
	})
}

func (r *StageRetry) applied(ctx context.Context, st lifecycle.EngineStage, p lifecycle.Posture) error {
	return r.result(ctx, st, func(ctx context.Context) error { return r.store.RecordApplied(ctx, st.TenantID, st.ID, p) })
}

// failed counts a failed attempt (§7.1.20 steps 14, 16 to 19). A refusal of the
// service's own rights, and a start at its bound, are recorded and parked. Any
// other call records its failure once at the bound and keeps retrying at the cap.
func (r *StageRetry) failed(ctx context.Context, st lifecycle.EngineStage, op string, cause error) error {
	code := errorCode(cause)
	kind, _ := portlc.EngineErrorKindOf(cause)
	recorded := false
	err := r.lockedResult(ctx, st, func(ctx context.Context, locked lifecycle.EngineStage) error {
		recorded = false
		// A hold, resume or cancel re-armed the call during the attempt, and the job makes the new one (§7.1.0 terminal
		// failure item 3).
		if locked.Wanted != st.Wanted {
			return nil
		}
		n, err := r.store.RecordAttemptFailed(ctx, st.TenantID, st.ID, r.cfg.Policy.NextAttempt(r.now(), st.Attempts))
		if err != nil {
			return err
		}
		forbidden := kind == portlc.EngineForbidden
		if !forbidden && n != r.cfg.Policy.MaxTries {
			return nil
		}
		if err := r.recordFailure(ctx, st, op, code, n, nil); err != nil {
			return err
		}
		recorded = true
		if forbidden || op == OpStageStart {
			return r.store.Park(ctx, st.TenantID, st.ID)
		}
		return nil
	})
	if err == nil {
		result := port.ItemRetry
		if recorded {
			result = port.ItemTerminal
		}
		port.ItemResult(ctx, result)
	}
	return err
}

// endStart ends a refused start (§7.1.20 step 15): the Stage is cancelled with
// cause start_refused by §7.1.23 steps 4 to 6, and its applied posture becomes
// cancelled with no call.
func (r *StageRetry) endStart(ctx context.Context, st lifecycle.EngineStage, code string, nodeKeys []string) error {
	attempts := st.Attempts + 1
	err := r.lockedResult(ctx, st, func(ctx context.Context, locked lifecycle.EngineStage) error {
		facts := map[string]any{"stage_id": st.ID, "tender_id": st.TenderID, "stage_type": st.Type}
		if !locked.Ended {
			if err := r.cancelRefused(ctx, locked, facts); err != nil {
				return err
			}
		}
		refused := map[string]any{"error_code": code, "attempts": attempts}
		if err := r.append(ctx, st, lifecycle.EntryStartRefused, merge(facts, refused)); err != nil {
			return err
		}
		if err := r.recordFailure(ctx, st, OpStageStart, code, attempts, nodeKeys); err != nil {
			return err
		}
		return r.store.RecordApplied(ctx, st.TenantID, st.ID, lifecycle.PostureCancelled)
	})
	if err == nil {
		port.ItemResult(ctx, port.ItemTerminal)
	}
	return err
}

// cancelRefused cancels a Stage whose start was refused by §7.1.23 steps 4 to
// 6. A Stage that ended meanwhile, by a closing Tender, keeps its state.
func (r *StageRetry) cancelRefused(ctx context.Context, locked lifecycle.EngineStage, facts map[string]any) error {
	if err := r.store.CancelStage(ctx, locked.TenantID, locked.ID, locked.State); err != nil {
		return err
	}
	if r.stages != nil {
		err := r.stages.Ended(ctx, portauth.StageEnd{
			TenantID: locked.TenantID, TenderID: locked.TenderID, StageID: locked.ID, Cause: lifecycle.CauseStartRefused,
			Actor: evidence.JobActor(stageRetryJob),
		})
		if err != nil {
			return err
		}
	}
	cancelled := map[string]any{"from_state": locked.State, "cause": lifecycle.CauseStartRefused}
	if err := r.append(ctx, locked, lifecycle.EntryStageCancelled, merge(facts, cancelled)); err != nil || locked.PackageID == nil {
		return err
	}
	// A refused start ends no Package, so it never completes the evaluation's row (§7.1.25 item 5).
	return completeStageRow(ctx, r.store, nil, locked.TenantID, locked.TenderID, locked.Type, func(st lifecycle.LiveStage) error {
		return r.completed(ctx, locked.TenantID, st)
	})
}

// completed records the Stage row the refused start of its last package workflow completed (§7.1.25 item 5).
func (r *StageRetry) completed(ctx context.Context, tenantID uuid.UUID, st lifecycle.LiveStage) error {
	if r.stages != nil {
		err := r.stages.Ended(ctx, portauth.StageEnd{
			TenantID: tenantID, TenderID: st.TenderID, StageID: st.ID, Cause: lifecycle.CausePackageWorkflowsEnded,
			Actor: evidence.JobActor(stageRetryJob),
		})
		if err != nil {
			return err
		}
	}
	_, err := r.evidence.Append(ctx, evidence.Draft{
		ID: r.newID(), TenantID: tenantID, ChainKey: st.TenderID, OccurredAt: r.now(), EntryType: lifecycle.EntryStageMoved,
		Actor:   evidence.JobActor(stageRetryJob),
		Payload: lifecycle.StageMovedFacts(st, lifecycle.StageCompleted, lifecycle.CausePackageWorkflowsEnded),
	})
	return err
}

// recordFailure writes the terminal-failure record of §7.1.0: the row, its
// entry on the Tender chain and, for a start, TenderStageStartFailed. nodeKeys are the nodes an
// ASSIGNEE_INELIGIBLE refusal named, kept for the answer of a replayed start.
func (r *StageRetry) recordFailure(ctx context.Context, st lifecycle.EngineStage, op, code string, attempts int, nodeKeys []string) error {
	id := r.newID()
	tenderID, stageID := st.TenderID, st.ID
	rec := &Recorder{store: r.store, evidence: r.evidence, job: stageRetryJob, now: r.now, newID: r.newID}
	inputs := map[string]any{"stage_id": st.ID, "stage_type": st.Type, "workflow_version_id": st.WorkflowVersionID}
	if len(nodeKeys) > 0 {
		inputs["node_keys"] = nodeKeys
	}
	err := rec.Record(ctx, portlc.TerminalFailure{
		ID: id, TenantID: st.TenantID, TenderID: &tenderID, Operation: op, SubjectID: &stageID,
		Inputs: inputs, Attempts: attempts, ErrorCode: code, At: r.now(),
	})
	if err != nil || op != OpStageStart {
		return err
	}
	return r.outbox.Enqueue(ctx, port.Event{
		Type: lifecycle.EventStageStartFailed, TenantID: st.TenantID, OrderingKey: st.TenderID, Subject: st.TenderID.String(),
		Job: stageRetryJob,
		Payload: map[string]any{
			"tender_id": st.TenderID, "stage_id": st.ID, "stage_type": st.Type, "error_code": code,
			"attempts": attempts, "failure_id": id,
		},
	})
}

func (r *StageRetry) append(ctx context.Context, st lifecycle.EngineStage, entryType string, facts map[string]any) error {
	_, err := r.evidence.Append(ctx, evidence.Draft{
		ID: r.newID(), TenantID: st.TenantID, ChainKey: st.TenderID, OccurredAt: r.now(), EntryType: entryType,
		Actor: evidence.JobActor(stageRetryJob), Payload: facts,
	})
	return err
}

// result writes in a new transaction with the Stage's tenant set, after
// locking the Tender row and then the Stage (§7.1.20 step 3, §10.2).
func (r *StageRetry) result(ctx context.Context, st lifecycle.EngineStage, fn func(ctx context.Context) error) error {
	return r.lockedResult(ctx, st, func(ctx context.Context, _ lifecycle.EngineStage) error { return fn(ctx) })
}

// lockedResult hands the callback the Stage as locked, which may have moved
// since it was read before the engine call.
func (r *StageRetry) lockedResult(ctx context.Context, st lifecycle.EngineStage,
	fn func(ctx context.Context, locked lifecycle.EngineStage) error,
) error {
	return r.tx.RunInTenantTx(ctx, st.TenantID, func(ctx context.Context) error {
		locked, err := r.store.LockEngineStage(ctx, st.TenantID, st.TenderID, st.ID)
		if err != nil {
			return err
		}
		return fn(ctx, locked)
	})
}

func operation(st lifecycle.EngineStage) string {
	if st.OwesOnlyBaseDate() {
		return OpStageBaseDate
	}
	switch st.Wanted {
	case lifecycle.PosturePaused:
		return OpStagePause
	case lifecycle.PostureCancelled:
		return OpStageCancel
	case lifecycle.PostureRunning:
	}
	return OpStageResume
}

func errorCode(err error) string {
	var e *portlc.EngineError
	if errors.As(err, &e) && e.Code != "" {
		return e.Code
	}
	return "UNAVAILABLE"
}

func nodeKeysOf(err error) []string {
	var e *portlc.EngineError
	if errors.As(err, &e) {
		return e.NodeKeys
	}
	return nil
}

func merge(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}
