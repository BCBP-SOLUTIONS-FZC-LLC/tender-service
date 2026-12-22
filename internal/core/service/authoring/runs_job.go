package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const runsJob = "authoring_runs"

// unalignedWait is how long a record the job cannot settle yet waits, so the records that wait for a Tender Admin or for
// the engine do not fill the batch of every pass.
const unalignedWait = time.Hour

// RunsConfig bounds one pass of authoring_runs.
type RunsConfig struct {
	Batch int
	Lease time.Duration
	// Interval is one run of the job: a run in Starting older than it gets its start repeated.
	Interval    time.Duration
	StartWindow time.Duration
	QuietBound  time.Duration
	// OnQuiet receives the live runs a pass found with no generation event past QuietBound. Nil reports nothing.
	OnQuiet func(runs int)
	// OnReplayFailed receives the unapplied steps a pass could not replay, which stay open. Nil reports nothing.
	OnReplayFailed func(records int)
}

// RunsPass repeats unanswered starts, reads quiet runs, releases ready outlines automatically, cancels the runs of
// closed Tenders and abandoned Deliverables and replays unapplied steps (§7.3.26 items 3 to 6 and 8). It returns the
// records it changed.
func (a *Authoring) RunsPass(ctx context.Context, cfg RunsConfig) (int, error) {
	changed := 0
	starting, err := a.d.Store.ClaimStartingRuns(ctx, cfg.Interval, cfg.Lease, cfg.Batch)
	if err != nil {
		return 0, err
	}
	for _, ref := range starting {
		ok, err := a.retryStart(ctx, ref, cfg)
		if err != nil {
			return changed, err
		}
		changed += count(ok)
	}
	started, err := a.d.Store.ClaimStartedRuns(ctx, cfg.QuietBound, cfg.Lease, cfg.Batch)
	if err != nil {
		return changed, err
	}
	quiet := 0
	for _, ref := range started {
		ok, err := a.readQuiet(ctx, ref, cfg, &quiet)
		if err != nil {
			return changed, err
		}
		changed += count(ok)
	}
	if cfg.OnQuiet != nil {
		cfg.OnQuiet(quiet)
	}
	closing, err := a.d.Store.ClaimRunsToCancel(ctx, cfg.Lease, cfg.Batch)
	if err != nil {
		return changed, err
	}
	for _, ref := range closing {
		ok, err := a.cancelClosed(ctx, ref)
		if err != nil {
			return changed, err
		}
		changed += count(ok)
	}
	replayed, err := a.replayUnapplied(ctx, cfg)
	return changed + replayed, err
}

var (
	errUnreplayable    = errors.New("the record holds no payload the step's transaction can be rebuilt from")
	errAlreadyResolved = errors.New("the record was resolved while the replay ran")
)

// replayUnapplied replays the unapplied steps of the claimed terminal-failure records (§7.3.26 item 8). A record whose
// replay fails stays open, is counted and logged, and the pass goes on with the next one. It returns the records applied.
func (a *Authoring) replayUnapplied(ctx context.Context, cfg RunsConfig) (int, error) {
	refs, err := a.d.Store.ClaimUnappliedSteps(ctx, cfg.Lease, cfg.Batch)
	if err != nil {
		return 0, err
	}
	applied, failed := 0, 0
	for _, ref := range refs {
		ok, err := a.replayStep(ctx, ref)
		if err != nil {
			failed++
			if a.d.Log != nil {
				a.d.Log.Warn("unapplied step replay failed", map[string]any{
					"cronjob": runsJob, "failure_id": ref.ID, "tenant_id": ref.TenantID, "error": err.Error(),
				})
			}
			continue
		}
		applied += count(ok)
	}
	if cfg.OnReplayFailed != nil {
		cfg.OnReplayFailed(failed)
	}
	return applied, nil
}

// replayInput is a claimed record with the rows its replay reads before it calls the engine.
type replayInput struct {
	f    lifecycle.Failure
	rec  stepRecord
	d    authoring.Deliverable
	tier authoring.Tier
	// instance is the Stage's workflow instance, nil when it has none.
	instance *uuid.UUID
	// rows are the Sections the artifact renders, read only when the replay renders it.
	rows renderRows
	// skip is set for a record the replay leaves alone: a resolved one, or one of another operation.
	skip bool
}

// replayStep applies one record when the engine shows its step done by the recorded actor and the instance holds the
// target node, and resolves it as replayed in the same transaction as the Tender side. Otherwise the record stays
// open for an operator (§7.3.26 item 8).
func (a *Authoring) replayStep(ctx context.Context, ref portauth.Ref) (bool, error) {
	var u replayInput
	err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error { return a.readUnapplied(ctx, ref, &u) })
	if err != nil || u.skip {
		return false, err
	}
	if u.f.Operation == OpForceBackUnaligned {
		return a.alignUnaligned(ctx, u.f)
	}
	who := recordedCaller(ref.TenantID, u.rec, runsJob)
	_, shown, err := a.engineShowsDone(ctx, who, u)
	if err != nil {
		return false, err
	}
	if !shown {
		return false, a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			return a.d.FailureStore.PostponeFailure(ctx, ref.TenantID, u.f.ID, unalignedWait)
		})
	}
	rendered, err := a.replayRender(ctx, u)
	if err != nil {
		return false, err
	}
	key := write.Key{Value: u.rec.Key, Fingerprint: u.rec.Fingerprint}
	err = a.d.Writes.Finish(ctx, ref.TenantID, key, func(ctx context.Context, done *idempotency.Result) (idempotency.Result, error) {
		if err := a.lockUnapplied(ctx, u.f); err != nil {
			return idempotency.Result{}, err
		}
		var res idempotency.Result
		if done != nil {
			res = *done
		} else {
			var err error
			if res, err = a.replayTransaction(ctx, who, u, rendered); err != nil {
				return res, err
			}
		}
		return res, a.resolveReplayed(ctx, u.f)
	})
	if errors.Is(err, errAlreadyResolved) {
		return false, nil
	}
	return err == nil, err
}

func (a *Authoring) readUnapplied(ctx context.Context, ref portauth.Ref, u *replayInput) error {
	f, err := a.d.FailureStore.Failure(ctx, ref.TenantID, ref.ID)
	if err != nil {
		return err
	}
	switch {
	case f.ResolvedAt != nil:
		u.skip = true
		return nil
	case f.Operation == OpForceBackUnaligned:
		u.f = f
		if f.TenderID == nil || f.SubjectID == nil {
			return errUnreplayable
		}
		return nil
	case f.Operation != OpStepCompletionUnapplied && f.Operation != OpStepDeferralUnapplied:
		u.skip = true
		return nil
	}
	u.f = f
	if err := json.Unmarshal(f.Inputs, &u.rec); err != nil || f.TenderID == nil {
		return errUnreplayable
	}
	return a.readStep(ctx, u)
}

// alignUnaligned aligns the Deliverable of an unaligned force-back as the engine's event does, writing no return rows,
// and resolves the record in the same transaction. A live step that is no legal landing, and a closed Tender, leave the
// record open for a Tender Admin (§7.3.12 step 9, §7.3.26 item 8).
func (a *Authoring) alignUnaligned(ctx context.Context, f lifecycle.Failure) (bool, error) {
	var d authoring.Deliverable
	var instance *uuid.UUID
	err := a.d.Tx.RunInTenantTx(ctx, f.TenantID, func(ctx context.Context) error {
		var err error
		if d, err = a.d.Store.DeliverableByID(ctx, f.TenantID, *f.SubjectID); err != nil {
			return err
		}
		_, _, instance, err = a.d.Store.StageWorkflow(ctx, f.TenantID, d.StageID)
		return err
	})
	if err != nil {
		return false, err
	}
	var held authoring.Tier
	if instance != nil {
		live, err := a.LiveNodes(ctx, f.TenantID, *instance)
		if err != nil {
			return false, err
		}
		held = liveTier(d, live)
	}
	aligned := false
	err = a.d.Tx.RunInTenantTx(ctx, f.TenantID, func(ctx context.Context) error {
		t, err := a.d.Tenders.Lock(ctx, f.TenantID, *f.TenderID)
		if err != nil {
			return err
		}
		if err := a.lockUnapplied(ctx, f); err != nil {
			return err
		}
		locked, err := a.d.Store.LockDeliverable(ctx, f.TenantID, d.TenderID, d.ID)
		if err != nil {
			return err
		}
		to := authoring.LandingState(held)
		if held == 0 || open(t) != nil || (locked.State != to && !authoring.LegalLanding(locked.State, to)) {
			return a.d.FailureStore.PostponeFailure(ctx, f.TenantID, f.ID, unalignedWait)
		}
		if locked.State != to {
			id := identity.Identity{TenantID: f.TenantID, RequestID: runsJob}
			if _, err := a.align(ctx, id, d, 0, held, KindEngineInitiated, a.newID(), nil, nil); err != nil {
				return err
			}
		}
		aligned = true
		return a.resolveReplayed(ctx, f)
	})
	if errors.Is(err, errAlreadyResolved) {
		return false, nil
	}
	return aligned && err == nil, err
}

// readStep reads the rows a replay needs of the record it holds.
func (a *Authoring) readStep(ctx context.Context, u *replayInput) error {
	var err error
	if u.d, err = a.d.Reads.Deliverable(ctx, u.f.TenantID, *u.f.TenderID, u.rec.DeliverableID); err != nil {
		return err
	}
	u.tier = u.d.Nodes.TierOf(u.rec.NodeKey)
	if !u.rec.replayable(u.f.Operation, u.d, u.tier) {
		return errUnreplayable
	}
	if u.instance, err = a.d.Reads.StageInstance(ctx, u.f.TenantID, u.d.StageID); err != nil {
		return err
	}
	if u.renders() {
		u.rows, err = a.renderRows(ctx, u.f.TenantID, u.d)
	}
	return err
}

// renders is true when the replay renders the artifact for approval.
func (u replayInput) renders() bool {
	return u.f.Operation == OpStepCompletionUnapplied && completionTarget(u.d, u.tier) == authoring.DeliverableAwaitingApproval
}

// replayRender renders the artifact a replay records, or nil when the step renders none.
func (a *Authoring) replayRender(ctx context.Context, u replayInput) (*portauth.Rendered, error) {
	if !u.renders() {
		return nil, nil
	}
	src, err := a.renderSourceOf(ctx, u.f.TenantID, u.d, u.rows)
	if err != nil {
		return nil, err
	}
	r, err := a.d.Artifacts.Render(ctx, u.f.TenantID, u.d.ID, src)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// recordedCaller is the person the record names, as the job acts for them.
func recordedCaller(tenantID uuid.UUID, rec stepRecord, job string) identity.Identity {
	return identity.Identity{
		TenantID: tenantID, UserID: rec.ActorID, Roles: rec.ActorRoles,
		Departments: identity.ParseDepartments(rec.ActorDepartments), RequestID: job,
	}
}

const approvalJob = "approval_reconciler"

// repairStep finishes a step request that stopped with no failure record: it reads the task as the recorded caller
// and, when the engine shows the step done, runs the transaction of §7.3.26 item 8 and completes the row in it. A
// task that does not show it has its row deleted, a peer that gives no answer keeps the row, and a transaction that
// fails leaves a terminal-failure record in place of the row (§7.4.14 step 8, §8.6 rules 2 and 3).
func (a *Authoring) repairStep(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	stored, err := a.d.Writes.Pending(ctx, row.TenantID, row.Key)
	if err != nil || stored == nil || stored.Result != nil || stored.Pending == "" {
		return port.StaleLeft, err
	}
	plain, err := a.d.Crypto.Decrypt(ctx, row.TenantID, []port.Protected{{Table: pendingTable, RowID: row.ResultID, Ciphertext: stored.Pending}})
	if err != nil {
		return port.StaleLeft, err
	}
	u := replayInput{f: lifecycle.Failure{TenantID: row.TenantID, Operation: OpStepCompletionUnapplied}}
	if row.ResultType == ResultStepDeferral {
		u.f.Operation = OpStepDeferralUnapplied
	}
	if err := json.Unmarshal(plain[0], &u.rec); err != nil {
		return port.StaleLeft, err
	}
	err = a.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		d, err := a.d.Store.DeliverableByID(ctx, row.TenantID, u.rec.DeliverableID)
		if err != nil {
			return err
		}
		u.f.TenderID = &d.TenderID
		return a.readStep(ctx, &u)
	})
	if err != nil {
		return port.StaleLeft, err
	}
	who := recordedCaller(row.TenantID, u.rec, approvalJob)
	acted, shown, err := a.engineShowsDone(ctx, who, u)
	switch {
	case err != nil:
		return port.StaleLeft, err
	case !acted:
		return a.settleStep(ctx, row, stored.Fingerprint, port.StaleReleased,
			func(context.Context) (*idempotency.Result, error) { return nil, nil })
	case !shown:
		return port.StaleLeft, nil
	}
	rendered, err := a.replayRender(ctx, u)
	if err != nil {
		return port.StaleLeft, err
	}
	outcome, err := a.settleStep(ctx, row, stored.Fingerprint, port.StaleRepaired, func(ctx context.Context) (*idempotency.Result, error) {
		res, err := a.replayTransaction(ctx, who, u, rendered)
		return &res, err
	})
	if err == nil {
		return outcome, nil
	}
	// The row expires after a day, so a repair that keeps failing is handed to the runs job, whose record stays open. A
	// record that cannot be written leaves the row for the next pass.
	_, recErr := a.settleStep(ctx, row, stored.Fingerprint, port.StaleReleased, func(ctx context.Context) (*idempotency.Result, error) {
		return nil, a.recordUnapplied(ctx, row.TenantID, u.f.Operation, u.d, u.rec)
	})
	return port.StaleLeft, errors.Join(err, recErr)
}

// settleStep locks the row and applies the effect to it, and leaves a row another writer completed or deleted first.
func (a *Authoring) settleStep(ctx context.Context, row port.StaleRow, fingerprint string, outcome port.StaleOutcome,
	effect func(ctx context.Context) (*idempotency.Result, error),
) (port.StaleOutcome, error) {
	done, err := a.d.Writes.Repair(ctx, row.TenantID, row.Key, fingerprint, effect)
	if err != nil || !done {
		return port.StaleLeft, err
	}
	return outcome, nil
}

// engineShowsDone reads the task back as the recorded actor: a completion needs the task completed by the actor, a
// deferral the task deferred by the actor. acted says the task shows that, and shown that the instance holds the
// target node as well (§7.3.26 item 8).
func (a *Authoring) engineShowsDone(ctx context.Context, who identity.Identity, u replayInput) (acted, shown bool, err error) {
	task, err := a.d.Steps.Task(ctx, who, u.rec.TaskID)
	if err != nil {
		return false, false, err
	}
	acted = task.CompletedBy(who.UserID)
	if u.f.Operation == OpStepDeferralUnapplied {
		acted = task.DeferredBy(who.UserID)
	}
	if !acted || u.rec.TargetNodeKey == "" {
		return acted, acted, nil
	}
	if u.instance == nil {
		return true, false, nil
	}
	view, err := a.d.Steps.InstanceView(ctx, who, *u.instance)
	if err != nil {
		return true, false, err
	}
	return true, slices.Contains(view.LiveNodes, u.rec.TargetNodeKey), nil
}

// completionTarget is the state a Deliverable reaches when the step of the tier completes.
func completionTarget(d authoring.Deliverable, tier authoring.Tier) authoring.DeliverableState {
	if tier == authoring.TierPrepare {
		return ReviewTarget(d)
	}
	return reviewedTarget(d)
}

// lockUnapplied locks the record's Tender and then the record, and refuses one an operator resolved meanwhile
// (§10.2 rule 2).
func (a *Authoring) lockUnapplied(ctx context.Context, f lifecycle.Failure) error {
	if _, err := a.d.Tenders.Lock(ctx, f.TenantID, *f.TenderID); err != nil {
		return err
	}
	locked, err := a.d.FailureStore.LockFailure(ctx, f.TenantID, f.ID)
	if err != nil {
		return err
	}
	if locked.ResolvedAt != nil {
		return errAlreadyResolved
	}
	return nil
}

// replayTransaction runs the transaction the failed request was to run, through the functions the request calls, from
// the record's payload. The Section's and the Deliverable's record versions are those under the Tender lock, because
// the engine has already moved the step.
func (a *Authoring) replayTransaction(ctx context.Context, who identity.Identity, u replayInput, rendered *portauth.Rendered) (idempotency.Result, error) {
	d, err := a.d.Reads.Deliverable(ctx, who.TenantID, u.d.TenderID, u.d.ID)
	if err != nil {
		return idempotency.Result{}, err
	}
	rec := u.rec
	switch {
	case u.f.Operation == OpStepDeferralUnapplied:
		node, back := returnTarget(d, u.tier)
		targets := make([]reviewed, len(rec.Sections))
		for i, s := range rec.Sections {
			sec, err := a.d.Reads.Section(ctx, who.TenantID, d.TenderID, s.SectionID)
			if err != nil {
				return idempotency.Result{}, err
			}
			targets[i] = reviewed{section: sec, version: s.ContentVersionID, comments: rec.sealed(s.SectionID)}
		}
		out, err := a.returned(ctx, who, d, OutcomeInput{Tier: u.tier}, targets, node, back, rec.Recipients)
		return storedOutcome(out), err
	case u.tier == authoring.TierPrepare:
		out, err := a.prepared(ctx, who, d, d.RecordVersion, ReviewTarget(d), rendered)
		return storedMove(d, out), err
	}
	target := reviewedTarget(d)
	s := rec.Sections[0]
	r := reviewed{section: authoring.Section{ID: s.SectionID}, version: s.ContentVersionID, comments: rec.sealed(s.SectionID)}
	out, err := a.approve(ctx, who, d, OutcomeInput{Tier: u.tier, Approve: true, ContentVersionID: s.ContentVersionID}, r, rec.Recipients, &target, rendered)
	return storedOutcome(out), err
}

// resolveReplayed resolves the record as replayed and appends the entry the resolve route appends. No person resolves
// it, so the record names the nil subject.
func (a *Authoring) resolveReplayed(ctx context.Context, f lifecycle.Failure) error {
	if _, err := a.d.FailureStore.ResolveFailure(ctx, f.TenantID, f.ID, uuid.Nil, lifecycle.ResolutionReplayed); err != nil {
		return err
	}
	_, err := a.d.Evidence.Append(ctx, evidence.Draft{
		ID: a.newID(), TenantID: f.TenantID, ChainKey: *f.TenderID, OccurredAt: a.now(), EntryType: lifecycle.EntryFailureResolve,
		Actor: evidence.JobActor(runsJob), TraceID: runsJob, Payload: map[string]any{
			"failure_id": f.ID, "operation": f.Operation, "subject_id": f.SubjectID, "resolution": lifecycle.ResolutionReplayed,
		},
	})
	return err
}

func count(ok bool) int {
	if ok {
		return 1
	}
	return 0
}

// runTarget reads a claimed run with its Deliverable and Tender in the run's tenant.
func (a *Authoring) runTarget(ctx context.Context, ref portauth.Ref) (authoring.Run, authoring.Deliverable, lifecycle.Tender, error) {
	var r authoring.Run
	var d authoring.Deliverable
	var t lifecycle.Tender
	err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		if r, err = a.d.Store.Run(ctx, ref.TenantID, ref.ID); err != nil {
			return err
		}
		if d, err = a.d.Store.DeliverableByID(ctx, ref.TenantID, r.DeliverableID); err != nil {
			return err
		}
		t, err = a.d.Tenders.Lock(ctx, ref.TenantID, d.TenderID)
		return err
	})
	return r, d, t, err
}

// retryStart repeats the start of a run that got no answer, with its starter's headers, or ends it as start_failed
// once it has waited past the start window (§7.3.26 item 3).
func (a *Authoring) retryStart(ctx context.Context, ref portauth.Ref, cfg RunsConfig) (bool, error) {
	r, d, t, err := a.runTarget(ctx, ref)
	if err != nil || r.State() != authoring.RunStarting {
		return false, err
	}
	actor := evidence.JobActor(runsJob)
	if a.now().Sub(r.CreatedAt) > cfg.StartWindow {
		return true, a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			return a.endRun(ctx, actor, runsJob, d.TenderID, r, a.now(), authoring.EndStartFailed, sourceJob)
		})
	}
	started, callErr := a.d.Generation.StartRun(ctx, ref.TenantID, starter(r), a.runCall(t, d, r))
	if callErr != nil && !errors.Is(callErr, portauth.ErrRefused) {
		return false, nil
	}
	orphan := ""
	err = a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		_, orphan, err = a.startAnswer(ctx, actor, runsJob, d.TenderID, r, started, callErr)
		return err
	})
	if err == nil {
		a.cancelOrphan(ctx, ref.TenantID, starter(r), r.ID, orphan)
	}
	return true, err
}

// readQuiet reads a started run that has gone quiet, or that waits for an automatic outline release. A complete,
// failed or cancelled run ends with its mapped reason; a ready outline is released under the automation principal
// (§7.3.26 items 4 and 5).
func (a *Authoring) readQuiet(ctx context.Context, ref portauth.Ref, cfg RunsConfig, quiet *int) (bool, error) {
	r, d, _, err := a.runTarget(ctx, ref)
	if err != nil || r.EndedAt != nil || r.GenerationID == nil {
		return false, err
	}
	waiting := r.AutoRelease && r.OutlineReleasedAt == nil
	if !waiting && a.recentProgress(ctx, r, cfg.QuietBound) {
		return false, nil
	}
	s, err := a.d.Generation.Run(ctx, ref.TenantID, *r.GenerationID)
	if errors.Is(err, portauth.ErrRunUnknown) {
		// The subsystem purged the run, so its end is unknown and stored as internal (§7.3.19 steps 5 and 9).
		s, err = portauth.RunState{Status: "failed"}, nil
	}
	if err != nil {
		*quiet += count(!waiting)
		return false, nil //nolint:nilerr // the run stays live and the next pass reads it again
	}
	actor := evidence.JobActor(runsJob)
	reason := ""
	switch s.Status {
	case "complete":
		reason = authoring.EndCompleted
	case "cancelled":
		reason = authoring.EndCancelled
	case "failed":
		reason = authoring.EndInternal
		if s.Reason != nil {
			reason = authoring.FailureReason(*s.Reason)
		}
	}
	if reason != "" {
		return true, a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			return a.endRun(ctx, actor, runsJob, d.TenderID, r, a.now(), reason, sourceJob)
		})
	}
	*quiet += count(!waiting)
	if !waiting || s.OutlineState != "ready" || s.OutlineVersion == nil {
		return false, nil
	}
	version := *s.OutlineVersion
	key := "outline:" + *r.GenerationID + ":" + strconv.Itoa(version)
	if err := a.approveOutline(ctx, ref.TenantID, principalCaller(r), *r.GenerationID, version, key); err != nil {
		return false, nil //nolint:nilerr // the outline stays unreleased and the next pass tries again
	}
	principal := evidence.Actor{Kind: evidence.ActorSystem, SubjectID: r.PrincipalID, SubAtTime: "tender-service/" + runsJob}
	err = a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		err := a.recordRelease(ctx, principal, runsJob, d.TenderID, r, version, r.StartedBy, true)
		if e, ok := errcode.As(err); ok && e.Code == errcode.OutlineNotReady {
			return nil
		}
		return err
	})
	return err == nil, err
}

func (a *Authoring) recentProgress(ctx context.Context, r authoring.Run, bound time.Duration) bool {
	raw, ok := a.d.Cache.Get(ctx, ProgressKey(r.TenantID, r.ID))
	if !ok {
		return false
	}
	var p progress
	return json.Unmarshal(raw, &p) == nil && a.now().Sub(p.At) < bound
}

// cancelClosed cancels a live run of a closed Tender or an abandoned Deliverable under the automation principal, and
// ends it once the generation subsystem accepts or reports it ended (§7.3.26 item 6).
func (a *Authoring) cancelClosed(ctx context.Context, ref portauth.Ref) (bool, error) {
	r, d, _, err := a.runTarget(ctx, ref)
	if err != nil || r.EndedAt != nil {
		return false, err
	}
	if r.GenerationID != nil {
		err := a.d.Generation.CancelRun(ctx, ref.TenantID, principalCaller(r), *r.GenerationID, "closure:"+r.ID.String())
		if err != nil && !errors.Is(err, portauth.ErrRunUnknown) && !errors.Is(err, portauth.ErrRunEnded) {
			return false, nil // the subsystem still runs it, so the next pass asks again
		}
	}
	return true, a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		return a.endRun(ctx, evidence.JobActor(runsJob), runsJob, d.TenderID, r, a.now(), authoring.EndCancelled, sourceJob)
	})
}
