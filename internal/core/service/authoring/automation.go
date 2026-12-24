package authoring

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultRun         = "automation_run"
	limiterName       = "generation"
	renderLimiterName = "render"
	entryRunEnded     = "AutomationRunEnded"
	entryRunStart     = "AutomationRunStarted"
	entryOutline      = "OutlineReleased"
	sourcePerson      = "person"
	sourceEvent       = "event"
	sourceJob         = "reconciliation"
)

// RunView is a run with the generation subsystem's progress, read for a live started run.
type RunView struct {
	authoring.Run
	Progress *portauth.RunState
}

// starter is the run's stored identity headers (§7.3.17 step 7).
func starter(r authoring.Run) portauth.Caller {
	return portauth.Caller{
		UserID: r.StartedBy, Roles: r.StarterRoles, Departments: r.StarterDepartments, Plan: r.Plan, FeatureFlags: r.FeatureFlags,
		Residency: r.Residency,
	}
}

// principalCaller is the tenant's automation principal, carried by the service's own calls (§7.3.17 step 12).
func principalCaller(r authoring.Run) portauth.Caller {
	return portauth.Caller{UserID: r.PrincipalID, Plan: r.Plan, FeatureFlags: r.FeatureFlags, Residency: r.Residency}
}

// active reads the tenant's state before work starts (§16 routes that start work).
func (a *Authoring) active(ctx context.Context, tenantID uuid.UUID) error {
	ent, err := a.d.Entitlements.Get(ctx, tenantID)
	if err != nil {
		return err
	}
	if !ent.Active() {
		return errcode.New(errcode.TenantNotActive, "")
	}
	return nil
}

// RunStart is a person's request to start an Automation run.
type RunStart struct {
	AutoRelease bool
	Recipients  []authoring.Recipient
}

// StartRun starts an Automation run of a Deliverable (§7.3.17). The run commits in Starting with the key's claim,
// before the call; a definitive refusal ends it as start_failed and is kept as the key's answer, and a call that
// gets no answer leaves it in Starting for the reconciliation job. started is false for a run left in Starting.
func (a *Authoring) StartRun(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, in RunStart) (RunView, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return RunView{}, false, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return RunView{}, false, err
		}
		return a.runAnswer(ctx, id, res)
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return RunView{}, false, err
	}
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return RunView{}, false, errcode.New(errcode.DeliverableNotFound, "")
	}
	if err != nil {
		return RunView{}, false, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		if err := a.holder(ctx, id, d, false); err != nil {
			return RunView{}, false, err
		}
	}
	runID := uuid.NewSHA1(id.TenantID, []byte("automation-run:"+key.Value))
	if err := a.startable(ctx, id, t, d, runID); err != nil {
		return RunView{}, false, err
	}
	principal, err := a.d.Principals.Principal(ctx, id.TenantID)
	if err != nil {
		return RunView{}, false, err
	}
	if err := a.d.Limiter.Allow(ctx, id.TenantID, id.UserID, limiterName, a.d.GenerationLimit); err != nil {
		return RunView{}, false, err
	}
	recipients := in.Recipients
	if t.Restricted {
		recipients = a.granted(ctx, id, t.ID, recipients)
	}
	if len(recipients) == 0 {
		recipients = []authoring.Recipient{{Kind: "user", ID: id.UserID}}
	}
	r := authoring.Run{
		ID: runID, TenantID: id.TenantID, DeliverableID: d.ID, StartedBy: id.UserID,
		StarterRoles: id.Roles, StarterDepartments: id.Departments, Plan: id.Plan, FeatureFlags: id.FeatureFlags, Residency: id.ResidencyMode,
		PrincipalID: principal.ID, Recipients: recipients, AutoRelease: in.AutoRelease,
	}
	var started portauth.RunStarted
	var callErr error
	orphan := ""
	res, _, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: a.d.Lease,
		Claimed: func(ctx context.Context) error {
			row, err := a.d.Store.InsertRun(ctx, r)
			if errors.Is(err, authoring.ErrRunLive) {
				return errcode.New(errcode.AutomationRunLive, "")
			}
			if err != nil {
				return err
			}
			_, err = a.append(ctx, id, tenderID, entryRunStart, authoring.RunFacts(row))
			return err
		},
		Call: func(ctx context.Context, _ bool) error {
			started, callErr = a.d.Generation.StartRun(ctx, id.TenantID, portauth.CallerOf(id), a.runCall(t, d, r))
			return nil
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			var res idempotency.Result
			var err error
			res, orphan, err = a.startAnswer(ctx, person(id), id.RequestID, tenderID, r, started, callErr)
			return res, err
		},
	})
	if err != nil {
		return RunView{}, false, err
	}
	a.cancelOrphan(ctx, id.TenantID, portauth.CallerOf(id), r.ID, orphan)
	return a.runAnswer(ctx, id, res)
}

// granted keeps the named users who hold a view grant on a restricted Tender and no department (§6.2.3.1, §7.3.16
// step 5).
func (a *Authoring) granted(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in []authoring.Recipient) []authoring.Recipient {
	var users []uuid.UUID
	for _, r := range in {
		if r.Kind == "user" {
			users = append(users, r.ID)
		}
	}
	var out []authoring.Recipient
	for _, u := range a.confirmed(ctx, id, tenderID, users) {
		out = append(out, authoring.Recipient{Kind: "user", ID: u})
	}
	return out
}

// startable refuses a start in the order of §7.3.17 step 2. The run the same key created is no live run, so a retry
// reaches the key's lease check.
func (a *Authoring) startable(ctx context.Context, id identity.Identity, t lifecycle.Tender, d authoring.Deliverable, ownRun uuid.UUID) error {
	switch {
	case d.Eligibility != authoring.Generatable || d.NativeFile:
		return errcode.New(errcode.DeliverableNotGeneratable, "")
	case d.State == authoring.DeliverableAbandoned:
		return errcode.New(errcode.DeliverableAbandoned, "")
	case d.State != authoring.DeliverableNotStarted && d.State != authoring.DeliverableInPreparation:
		return errcode.New(errcode.DeliverableStateConflict, "")
	}
	if err := a.active(ctx, id.TenantID); err != nil {
		return err
	}
	if err := open(t); err != nil {
		return err
	}
	if live, err := a.d.Store.LiveRun(ctx, id.TenantID, d.ID); err == nil {
		if live.ID != ownRun {
			return errcode.New(errcode.AutomationRunLive, "")
		}
	} else if !errors.Is(err, authoring.ErrNotFound) {
		return err
	}
	return nil
}

func (a *Authoring) runCall(t lifecycle.Tender, d authoring.Deliverable, r authoring.Run) portauth.RunCall {
	call := portauth.RunCall{
		RunID: r.ID, TenderID: t.ID, DeliverableID: d.ID, ProfileVersion: d.ProfileVersion, Recipients: r.Recipients,
	}
	if d.SkeletonKey != nil {
		call.Capability = *d.SkeletonKey
	}
	if t.Regime != nil {
		call.Regime = *t.Regime
	}
	if t.Structure != nil {
		call.Structure = *t.Structure
	}
	return call
}

// startAnswer records a start call's outcome in one transaction: a 202 sets the generation identity, a definitive
// refusal ends the run as start_failed and is kept as the key's answer, and no answer leaves the run in Starting
// (§7.3.17 steps 8 to 10). It answers the generation identity of a start that succeeded for a run that ended
// meanwhile, which the caller cancels at the generation subsystem after the commit.
func (a *Authoring) startAnswer(ctx context.Context, actor evidence.Actor, trace string, tenderID uuid.UUID, r authoring.Run,
	started portauth.RunStarted, callErr error,
) (idempotency.Result, string, error) {
	res := idempotency.Result{Status: http.StatusAccepted, Type: resultRun, ID: r.ID}
	orphan := ""
	r, err := a.d.Store.Run(ctx, r.TenantID, r.ID)
	if err != nil {
		return res, orphan, err
	}
	switch {
	case callErr == nil:
		_, err := a.d.Store.SetRunGeneration(ctx, r, started.GenerationID, started.ArtefactID)
		if errors.Is(err, authoring.ErrNotFound) {
			cur, readErr := a.d.Store.Run(ctx, r.TenantID, r.ID)
			if readErr != nil {
				return res, orphan, readErr
			}
			if cur.EndedAt != nil && cur.GenerationID == nil {
				orphan = started.GenerationID
			}
			err = nil
		}
		if err != nil {
			return res, orphan, err
		}
		res.Status = http.StatusCreated
	case errors.Is(callErr, portauth.ErrRefused):
		if err := a.endRun(ctx, actor, trace, tenderID, r, a.now(), authoring.EndStartFailed, sourcePerson); err != nil {
			return res, orphan, err
		}
		if e, ok := errcode.As(callErr); ok {
			res.Status, res.Type = e.Code.Status(), resultRefusal+e.Code.Name()+retrySuffix(e.RetryAfter)
		}
	}
	return res, orphan, nil
}

// cancelOrphan asks the generation subsystem to cancel a generation whose run ended before its start answer. The
// run is already ended and kept, so a failed call is left to the subsystem's own end of the generation.
func (a *Authoring) cancelOrphan(ctx context.Context, tenantID uuid.UUID, caller portauth.Caller, runID uuid.UUID, generationID string) {
	if generationID == "" {
		return
	}
	_ = a.d.Generation.CancelRun(ctx, tenantID, caller, generationID, "orphan:"+runID.String())
}

// retrySeparator ends the code name of a refusal kept as a key's answer, and the seconds of its Retry-After follow.
const retrySeparator = ":"

func retrySuffix(wait time.Duration) string {
	if wait <= 0 {
		return ""
	}
	return retrySeparator + strconv.Itoa(int(math.Ceil(wait.Seconds())))
}

// runAnswer answers a start from its key's result: the run, or the refusal kept as the answer.
func (a *Authoring) runAnswer(ctx context.Context, id identity.Identity, res idempotency.Result) (RunView, bool, error) {
	if code, refused := cutRefusal(res.Type); refused {
		name, wait, _ := strings.Cut(code, retrySeparator)
		c, _ := errcode.Lookup(name)
		refusal := errcode.New(c, "")
		if secs, err := strconv.Atoi(wait); err == nil {
			refusal = refusal.WithRetryAfter(time.Duration(secs) * time.Second)
		}
		return RunView{}, false, refusal
	}
	r, err := a.d.Store.Run(ctx, id.TenantID, res.ID)
	if err != nil {
		return RunView{}, false, err
	}
	return RunView{Run: r}, r.State() != authoring.RunStarting, nil
}

// endRun ends a live run once, with AutomationRunEnded; a run already ended is skipped (§7.3.19 step 6).
func (a *Authoring) endRun(ctx context.Context, actor evidence.Actor, trace string, tenderID uuid.UUID, r authoring.Run, at time.Time,
	reason, source string,
) error {
	return endRunRow(ctx, a.d.Store, a.d.Evidence, a.newID, a.now, actor, trace, tenderID, r, at, reason, source)
}

func endRunRow(ctx context.Context, store portauth.Store, log port.EvidenceLog, newID func() uuid.UUID, now func() time.Time,
	actor evidence.Actor, trace string, tenderID uuid.UUID, r authoring.Run, at time.Time, reason, source string,
) error {
	ended, err := store.EndRun(ctx, r, at, reason)
	if errors.Is(err, authoring.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return runEnded(ctx, log, newID(), now(), actor, trace, tenderID, ended, reason, source)
}

func runEnded(ctx context.Context, log port.EvidenceLog, entryID uuid.UUID, at time.Time, actor evidence.Actor, trace string,
	tenderID uuid.UUID, ended authoring.Run, reason, source string,
) error {
	_, err := log.Append(ctx, evidence.Draft{
		ID: entryID, TenantID: ended.TenantID, ChainKey: tenderID, OccurredAt: at, EntryType: entryRunEnded, Actor: actor,
		Payload: map[string]any{"run_id": ended.ID, "end_reason": reason, "source": source}, TraceID: trace,
	})
	return err
}

// Runs lists a Deliverable's runs (§5.2.3, listAutomationRuns).
func (a *Authoring) Runs(ctx context.Context, id identity.Identity, tenderID, deliverableID, after uuid.UUID, limit int) ([]RunView, *uuid.UUID, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, nil, err
	}
	if _, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, deliverableID); errors.Is(err, authoring.ErrNotFound) {
		return nil, nil, errcode.New(errcode.DeliverableNotFound, "")
	} else if err != nil {
		return nil, nil, err
	}
	rows, err := a.d.Store.Runs(ctx, id.TenantID, deliverableID, after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	var next *uuid.UUID
	if len(rows) > limit {
		rows = rows[:limit]
		next = &rows[limit-1].ID
	}
	out := make([]RunView, len(rows))
	for i, r := range rows {
		out[i] = RunView{Run: r}
	}
	return out, next, nil
}

// RunOf reads one run with its progress while it is live (§5.2.3, getAutomationRun).
func (a *Authoring) RunOf(ctx context.Context, id identity.Identity, tenderID, runID uuid.UUID) (RunView, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return RunView{}, err
	}
	r, _, err := a.tenderRun(ctx, id, tenderID, runID)
	if err != nil {
		return RunView{}, err
	}
	v := RunView{Run: r}
	if r.GenerationID != nil && r.EndedAt == nil {
		if p, err := a.d.Generation.Run(ctx, id.TenantID, *r.GenerationID); err == nil {
			v.Progress = &p
		}
	}
	return v, nil
}

// tenderRun reads a run of the Tender with its Deliverable.
func (a *Authoring) tenderRun(ctx context.Context, id identity.Identity, tenderID, runID uuid.UUID) (authoring.Run, authoring.Deliverable, error) {
	notFound := errcode.New(errcode.AutomationRunNotFound, "")
	r, err := a.d.Store.Run(ctx, id.TenantID, runID)
	if errors.Is(err, authoring.ErrNotFound) {
		return r, authoring.Deliverable{}, notFound
	}
	if err != nil {
		return r, authoring.Deliverable{}, err
	}
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, r.DeliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return r, d, notFound
	}
	return r, d, err
}

// GenerationProgress reads a generation of the Tender from the generation subsystem: a run's or an Assistance
// draft's (§5.2.3, getGeneration).
func (a *Authoring) GenerationProgress(ctx context.Context, id identity.Identity, tenderID uuid.UUID, generationID string) (portauth.RunState, *uuid.UUID, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return portauth.RunState{}, nil, err
	}
	notFound := errcode.New(errcode.GenerationNotFound, "")
	var runID *uuid.UUID
	r, err := a.d.Store.RunByGeneration(ctx, id.TenantID, generationID)
	switch {
	case err == nil:
		if _, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, r.DeliverableID); errors.Is(err, authoring.ErrNotFound) {
			return portauth.RunState{}, nil, notFound
		} else if err != nil {
			return portauth.RunState{}, nil, err
		}
		runID = &r.ID
	case errors.Is(err, authoring.ErrNotFound):
		c, err := a.d.Store.Citation(ctx, id.TenantID, generationID)
		if errors.Is(err, authoring.ErrNotFound) {
			return portauth.RunState{}, nil, notFound
		} else if err != nil {
			return portauth.RunState{}, nil, err
		}
		if _, err := a.d.Reads.Section(ctx, id.TenantID, tenderID, c.SectionID); errors.Is(err, authoring.ErrNotFound) {
			return portauth.RunState{}, nil, notFound
		} else if err != nil {
			return portauth.RunState{}, nil, err
		}
	default:
		return portauth.RunState{}, nil, err
	}
	p, err := a.d.Generation.Run(ctx, id.TenantID, generationID)
	return p, runID, err
}

// ReleaseOutline releases the outline of a Deliverable's live run, for a reviewer of the Deliverable or a Tender
// Admin (§7.3.18).
func (a *Authoring) ReleaseOutline(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, version int) (RunView, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return RunView{}, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return RunView{}, err
		}
		v, _, err := a.runAnswer(ctx, id, res)
		return v, err
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return RunView{}, err
	}
	if err := open(t); err != nil {
		return RunView{}, err
	}
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return RunView{}, errcode.New(errcode.DeliverableNotFound, "")
	}
	if err != nil {
		return RunView{}, err
	}
	if id.LevelIn(d.OwningDepartmentID) < identity.LevelReviewer && !id.HasRole(identity.RoleTenderAdmin) {
		return RunView{}, errcode.New(errcode.RoleInsufficient, "")
	}
	r, err := a.d.Store.LiveRun(ctx, id.TenantID, d.ID)
	if errors.Is(err, authoring.ErrNotFound) {
		return RunView{}, errcode.New(errcode.AutomationRunNotFound, "")
	}
	if err != nil {
		return RunView{}, err
	}
	if r.State() != authoring.RunStarted {
		return RunView{}, errcode.New(errcode.OutlineNotReady, "")
	}
	res, _, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: a.d.Lease,
		Call: func(ctx context.Context, _ bool) error {
			return a.approveOutline(ctx, id.TenantID, portauth.CallerOf(id), *r.GenerationID, version, key.Value)
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			res := idempotency.Result{Status: http.StatusOK, Type: resultRun, ID: r.ID}
			return res, a.recordRelease(ctx, person(id), id.RequestID, d.TenderID, r, version, id.UserID, false)
		},
	})
	if err != nil {
		return RunView{}, err
	}
	v, _, err := a.runAnswer(ctx, id, res)
	return v, err
}

// approveOutline calls the outline approval. A refusal after a lost answer reads the run, and an outline already approved
// at the version counts as released (§7.3.18 step 5).
func (a *Authoring) approveOutline(ctx context.Context, tenantID uuid.UUID, who portauth.Caller, generationID string, version int, key string) error {
	err := a.d.Generation.ApproveOutline(ctx, tenantID, who, generationID, version, key)
	if err == nil {
		return nil
	}
	s, rerr := a.d.Generation.Run(ctx, tenantID, generationID)
	if rerr != nil {
		return err
	}
	if s.OutlineState == "approved" && s.OutlineVersion != nil && *s.OutlineVersion == version {
		return nil
	}
	if e, ok := errcode.As(err); ok && e.Code == errcode.OutlineVersionStale && s.OutlineVersion != nil {
		return e.With("current_outline_version", *s.OutlineVersion)
	}
	return err
}

// recordRelease sets the run's outline columns and appends OutlineReleased (§7.3.18 steps 4 and 6).
func (a *Authoring) recordRelease(ctx context.Context, actor evidence.Actor, trace string, tenderID uuid.UUID, r authoring.Run, version int,
	by uuid.UUID, automatic bool,
) error {
	released, err := a.d.Store.ReleaseOutline(ctx, r, version, by, automatic)
	if errors.Is(err, authoring.ErrNotFound) {
		return errcode.New(errcode.OutlineNotReady, "")
	}
	if err != nil {
		return err
	}
	_, err = a.d.Evidence.Append(ctx, evidence.Draft{
		ID: a.newID(), TenantID: r.TenantID, ChainKey: tenderID, OccurredAt: a.now(), EntryType: entryOutline, Actor: actor, TraceID: trace,
		Payload: map[string]any{
			"run_id": released.ID, "generation_id": *released.GenerationID, "outline_version": version, "released_by": by, "automatic": automatic,
		},
	})
	return err
}

// CancelRun cancels a live run for its starter, the holder of the prepare step or a Tender Admin. A run in Starting
// ends with no call; a started run ends once the generation subsystem accepts the cancel (§7.3.19 steps 1 to 4).
func (a *Authoring) CancelRun(ctx context.Context, id identity.Identity, key *write.Key, tenderID, runID uuid.UUID, recordVersion int64) (RunView, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return RunView{}, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return RunView{}, err
		}
		v, _, err := a.runAnswer(ctx, id, res)
		return v, err
	}
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return RunView{}, err
	}
	r, d, err := a.tenderRun(ctx, id, tenderID, runID)
	if err != nil {
		return RunView{}, err
	}
	if r.StartedBy != id.UserID && !id.HasRole(identity.RoleTenderAdmin) {
		if err := a.holder(ctx, id, d, false); err != nil {
			return RunView{}, err
		}
	}
	if r.EndedAt != nil {
		return RunView{}, errcode.New(errcode.AutomationRunEnded, "")
	}
	if r.RecordVersion != recordVersion {
		return RunView{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", r.RecordVersion)
	}
	var res idempotency.Result
	if r.GenerationID == nil {
		res, _, err = a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
			return idempotency.Result{Status: http.StatusOK, Type: resultRun, ID: r.ID}, a.endStartingRun(ctx, id, tenderID, r)
		})
		if errors.Is(err, errRunStarted) {
			// The start answer stored the generation identity after the run was read, so the generation subsystem cancels it.
			if r, err = a.d.Store.Run(ctx, id.TenantID, r.ID); err == nil && (r.EndedAt != nil || r.GenerationID == nil) {
				err = errcode.New(errcode.AutomationRunEnded, "")
			}
		}
	}
	if err == nil && res.ID == uuid.Nil {
		res, _, err = a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
			Lease: a.d.Lease,
			Call: func(ctx context.Context, _ bool) error {
				err := a.d.Generation.CancelRun(ctx, id.TenantID, portauth.CallerOf(id), *r.GenerationID, key.Value)
				if errors.Is(err, portauth.ErrRunUnknown) {
					return nil // nothing is left to cancel (§7.3.19 step 9)
				}
				return err
			},
			Effect: func(ctx context.Context) (idempotency.Result, error) {
				return idempotency.Result{Status: http.StatusOK, Type: resultRun, ID: r.ID},
					a.endRun(ctx, person(id), id.RequestID, tenderID, r, a.now(), authoring.EndCancelled, sourcePerson)
			},
		})
	}
	if err != nil {
		return RunView{}, err
	}
	v, _, err := a.runAnswer(ctx, id, res)
	return v, err
}

// errRunStarted reports that a cancel of a run in Starting found its generation identity stored.
var errRunStarted = errors.New("the run has started")

// endStartingRun ends the run in Starting as cancelled while it holds no generation identity (§7.3.19 step 3). A run
// that has one answers errRunStarted, and one that has ended is left as it is.
func (a *Authoring) endStartingRun(ctx context.Context, id identity.Identity, tenderID uuid.UUID, r authoring.Run) error {
	ended, err := a.d.Store.EndStartingRun(ctx, r, a.now(), authoring.EndCancelled)
	if errors.Is(err, authoring.ErrNotFound) {
		return errRunStarted
	}
	if err != nil {
		return err
	}
	return runEnded(ctx, a.d.Evidence, a.newID(), a.now(), person(id), id.RequestID, tenderID, ended, authoring.EndCancelled, sourcePerson)
}

// cancelStartingRuns ends the Deliverable's live run in Starting as cancelled with no call; a started run is
// cancelled by the reconciliation job (§7.3.13 steps 5 and 6).
func (a *Authoring) cancelStartingRuns(ctx context.Context, id identity.Identity, d authoring.Deliverable) error {
	r, err := a.d.Store.LiveRun(ctx, id.TenantID, d.ID)
	if errors.Is(err, authoring.ErrNotFound) || (err == nil && r.GenerationID != nil) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := a.endStartingRun(ctx, id, d.TenderID, r); !errors.Is(err, errRunStarted) {
		return err
	}
	return nil
}
