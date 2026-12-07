package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

const runsJob = "authoring_runs"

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
}

// RunsPass repeats unanswered starts, reads quiet runs, releases ready outlines automatically and cancels the runs
// of closed Tenders and abandoned Deliverables (§7.3.26 items 3 to 6). It returns the runs it changed.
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
	return changed, nil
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
		if e, ok := errcode.As(err); err != nil && (!ok || e.Code == errcode.LlmUnavailable) {
			return false, nil
		}
	}
	return true, a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		return a.endRun(ctx, evidence.JobActor(runsJob), runsJob, d.TenderID, r, a.now(), authoring.EndCancelled, sourceJob)
	})
}
