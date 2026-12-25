package authoring

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultDeliverable = "deliverable"
	// resultDeliverableVoided is the type of a stored move that voided the Deliverable's rendered artifact.
	resultDeliverableVoided = resultDeliverable + ":artifact_voided"
	resultOutcome           = "review_outcome"
	// ResultStepCompletion and ResultStepDeferral are the result types of a claimed step request. The row names the
	// task, so a retry after the lease can take it over, and holds the request the approval reconciler's sweep repairs
	// it from (§8.6 rule 4). The lifecycle module stores the first as a completed result and claims with neither.
	ResultStepCompletion = "step_completion"
	ResultStepDeferral   = "step_deferral"
	resultRefusal        = "refused:"
	tableComment         = "comment"

	OpStepCompletionUnapplied = "step_completion_unapplied"
	OpStepDeferralUnapplied   = "step_deferral_unapplied"
	OpForceBackUnaligned      = "force_back_unaligned"
	OpParticipationStep       = "participation_step_completion"

	StepNone      = "none"
	StepCompleted = "completed"
	StepDeferred  = "deferred"

	recordTimeout = 2 * time.Second
)

// conflictCodes are the engine answers to a step action that mean the step moved (§16.2.1).
var conflictCodes = []string{"RECORD_VERSION_CONFLICT", "INVALID_TASK_STATE", "TASK_ALREADY_CLAIMED", "NODE_ALREADY_RESOLVED",
	"INSTANCE_ALREADY_TERMINAL", "INVALID_INSTANCE_STATE", "FORCE_BACK_NO_SAVED_BRANCH", "TARGET_NODE_NOT_FOUND"}

// stepError maps the engine's answer to a step action (§16.2.1).
func stepError(err error) error {
	var e *portlc.EngineError
	if !errors.As(err, &e) {
		return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
	}
	switch {
	case e.Code == "NOT_ASSIGNEE":
		return errcode.New(errcode.NotStepHolder, "")
	case slices.Contains(conflictCodes, e.Code):
		return errcode.New(errcode.WorkflowStepConflict, "")
	case e.Code == "TASK_NOT_FOUND" || e.Code == "INSTANCE_NOT_FOUND":
		return errcode.New(errcode.StepNotFound, "")
	case e.Code == "IDEMPOTENCY_KEY_REPLAY":
		return errcode.New(errcode.IdempotencyKeyInFlight, "")
	case e.Kind == portlc.EngineForbidden:
		return errcode.Wrap(errcode.InternalError, "the service's rights at the Workflow Engine are wrong", err)
	case e.Kind == portlc.EngineUnmapped:
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
}

// stepOf is the caller's open task at the Deliverable's node of the tier.
func stepOf(steps []portlc.Step, d authoring.Deliverable, tier authoring.Tier, user uuid.UUID) (portlc.Step, bool) {
	for _, s := range steps {
		if d.Nodes.TierOf(s.NodeKey) == tier && slices.Contains(s.Holders, user) {
			return s, true
		}
	}
	return portlc.Step{}, false
}

// heldStep is the caller's open task at the node of the tier. A task the engine no longer lists is the one the key's
// lapsed request completed before it stopped, and the retry takes that request over (§7.3.1 rule 9).
func (a *Authoring) heldStep(ctx context.Context, id identity.Identity, key *write.Key, d authoring.Deliverable, tier authoring.Tier, steps []portlc.Step,
	claimed string,
) (portlc.Step, bool, error) {
	if step, held := stepOf(steps, d, tier, id.UserID); held {
		return step, true, nil
	}
	taskID, lapsed, err := a.d.Writes.LapsedActsOn(ctx, id.TenantID, key, claimed)
	if err != nil || !lapsed {
		return portlc.Step{}, false, err
	}
	step := portlc.Step{ID: taskID}
	if node := d.Nodes.Of(tier); node != nil {
		step.NodeKey = *node
	}
	return step, true, nil
}

// takenOver reads the task before a repeat of a lapsed request (§7.3.1 rule 9): a task the caller already acted on
// needs no call, one still open and held by the caller takes the call again under the same engine key, and anything else
// is a conflict.
func (a *Authoring) takenOver(ctx context.Context, id identity.Identity, step portlc.Step, done func(portlc.Task, uuid.UUID) bool,
) (portlc.Task, bool, error) {
	cur, err := a.d.Steps.Task(ctx, id, step.ID)
	if err != nil {
		return cur, false, stepError(err)
	}
	if done(cur, id.UserID) {
		return cur, false, nil
	}
	held := slices.ContainsFunc(cur.Assignments, func(as portlc.Assignment) bool { return as.Active && as.UserID == id.UserID })
	if !cur.Open() || !held {
		return cur, false, errcode.New(errcode.WorkflowStepConflict, "")
	}
	return portlc.Task{ID: step.ID, RecordVersion: cmp.Or(step.RecordVersion, cur.RecordVersion)}, true, nil
}

// completeStep completes the caller's task and reads it back; a repeat after the lease reads it first and
// sends the completion only when the engine never took it (§7.3.1 rules 8 to 10).
func (a *Authoring) completeStep(ctx context.Context, id identity.Identity, step portlc.Step, outcome string, repeat bool) error {
	task, send := portlc.Task{ID: step.ID, RecordVersion: step.RecordVersion}, true
	if repeat {
		var err error
		if task, send, err = a.takenOver(ctx, id, step, portlc.Task.AssignmentDone); err != nil {
			return err
		}
	}
	if send {
		err := a.d.Steps.CompleteTask(ctx, id, task, map[string]any{"outcome": outcome}, "step-"+step.ID.String()+"-"+id.UserID.String())
		if err != nil {
			return stepError(err)
		}
	}
	back, err := a.endedTask(ctx, id, step.ID)
	if err != nil {
		return err
	}
	if !back.CompletedBy(id.UserID) {
		return errcode.New(errcode.WorkflowStepConflict, "")
	}
	return nil
}

// endedTask reads the task until the engine shows it ended. The engine answers a completion or a deferral 202 and
// applies it some hundred milliseconds later, so a task still open at the first read is not a conflict (§16.2.1). A task
// still open at the bound answers WORKFLOW_ENGINE_UNAVAILABLE, and the retry with the same key reads it back again
// (§7.3.1 rule 9).
func (a *Authoring) endedTask(ctx context.Context, id identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	var back portlc.Task
	ended, err := a.d.Writes.ReadBack(ctx, func(ctx context.Context) (bool, error) {
		var err error
		back, err = a.d.Steps.Task(ctx, id, taskID)
		return err == nil && !back.Open(), err
	})
	if err != nil {
		return back, stepError(err)
	}
	if !ended {
		return back, errcode.New(errcode.WorkflowEngineUnavailable, "the engine has not applied the step")
	}
	return back, nil
}

// stepRecord is the input of an unapplied step's terminal-failure record: what the authoring runs job needs to run the
// step's transaction again without the request (LLD §7.3.26 item 8). The comments hold the sealed text the original
// transaction was to write, never the plain text.
type stepRecord struct {
	DeliverableID    uuid.UUID        `json:"deliverable_id"`
	TaskID           uuid.UUID        `json:"task_id"`
	NodeKey          string           `json:"node_key"`
	TargetNodeKey    string           `json:"target_node_key,omitempty"`
	ActorID          uuid.UUID        `json:"actor_id"`
	ActorRoles       []string         `json:"actor_roles,omitempty"`
	ActorDepartments string           `json:"actor_departments,omitempty"`
	Key              string           `json:"idempotency_key"`
	Fingerprint      string           `json:"idempotency_fingerprint"`
	Sections         []stepSection    `json:"sections,omitempty"`
	SealedComments   []stepComment    `json:"sealed_comments,omitempty"`
	Recipients       []map[string]any `json:"recipients,omitempty"`
}

// stepSection is a Section an outcome names, the named one first.
type stepSection struct {
	SectionID        uuid.UUID `json:"section_id"`
	ContentVersionID uuid.UUID `json:"content_version_id"`
}

type stepComment struct {
	SectionID uuid.UUID `json:"section_id"`
	ID        uuid.UUID `json:"id"`
	Protected string    `json:"protected"`
}

// stepPlan is what a transaction adds to its step's record: the node that is live once the engine moved the step, the
// Sections and sealed comments it was to write, and the recipients of its events.
type stepPlan struct {
	target     string
	sections   []stepSection
	comments   []stepComment
	recipients []map[string]any
}

func planOf(target string, recipients []map[string]any, targets ...reviewed) stepPlan {
	p := stepPlan{target: target, recipients: recipients}
	for _, r := range targets {
		p.sections = append(p.sections, stepSection{SectionID: r.section.ID, ContentVersionID: r.version})
		for _, c := range r.comments {
			p.comments = append(p.comments, stepComment{SectionID: r.section.ID, ID: c.id, Protected: c.protected})
		}
	}
	return p
}

// sealed are the comments the record holds for one Section, as the transaction writes them.
func (r stepRecord) sealed(sectionID uuid.UUID) []sealedComment {
	var out []sealedComment
	for _, c := range r.SealedComments {
		if c.SectionID == sectionID {
			out = append(out, sealedComment{id: c.ID, protected: c.Protected})
		}
	}
	return out
}

// replayable is true when the record holds what the transaction of its operation needs: for a deferral, each returned
// Section with a comment (§7.3.9 step 2); for the completion of the review step, the Section approved.
func (r stepRecord) replayable(op string, d authoring.Deliverable, tier authoring.Tier) bool {
	switch {
	case r.Key == "" || r.ActorID == uuid.Nil:
		return false
	case op == OpStepDeferralUnapplied:
		return (tier == authoring.TierReview || tier == authoring.TierApprove) && d.Nodes.Prepare != nil && len(r.Sections) > 0 &&
			!slices.ContainsFunc(r.Sections, func(s stepSection) bool { return len(r.sealed(s.SectionID)) == 0 })
	case tier == authoring.TierReview:
		return len(r.Sections) == 1
	}
	return tier == authoring.TierPrepare
}

// inputsOf is the record as the map the terminal-failure store takes.
func inputsOf(rec stepRecord) map[string]any {
	raw, err := json.Marshal(rec)
	var out map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		return map[string]any{"deliverable_id": rec.DeliverableID, "task_id": rec.TaskID}
	}
	return out
}

// recordOf is what the step's transaction can be run again from without the request.
func recordOf(id identity.Identity, key *write.Key, d authoring.Deliverable, step portlc.Step, plan stepPlan) stepRecord {
	rec := stepRecord{
		DeliverableID: d.ID, TaskID: step.ID, NodeKey: step.NodeKey, TargetNodeKey: plan.target, ActorID: id.UserID, ActorRoles: id.Roles,
		ActorDepartments: identity.FormatDepartments(id.Departments), Sections: plan.sections, SealedComments: plan.comments, Recipients: plan.recipients,
	}
	if key != nil {
		rec.Key, rec.Fingerprint = key.Value, key.Fingerprint
	}
	return rec
}

// claimOf is what a step request claims its key with: the task and the request, encrypted before the claim
// transaction because encryption calls a peer (§8.6 rule 4).
func (a *Authoring) claimOf(ctx context.Context, resultType string, id identity.Identity, key *write.Key, d authoring.Deliverable,
	step portlc.Step, plan stepPlan,
) (*write.Pending, error) {
	raw, err := json.Marshal(recordOf(id, key, d, step, plan))
	if err != nil {
		return nil, err
	}
	sealed, err := a.d.Crypto.Encrypt(ctx, id.TenantID, pendingTable, step.ID, raw)
	if err != nil {
		return nil, err
	}
	return &write.Pending{Type: resultType, ID: step.ID, Protected: sealed}, nil
}

// unapplied records that the engine moved a step whose transaction then failed, whatever the failure, and answers
// INTERNAL_ERROR. The retry with the same key repairs it (§7.3.1 rule 11), and so does the authoring runs job
// (§7.3.26 item 8).
func (a *Authoring) unapplied(ctx context.Context, id identity.Identity, op string, key *write.Key, d authoring.Deliverable, step portlc.Step,
	plan stepPlan, cause error,
) error {
	rec := recordOf(id, key, d, step, plan)
	// The request's deadline may be what failed the transaction, and the record is written all the same (§8.6).
	recording, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	_ = a.d.Tx.RunInTx(recording, func(ctx context.Context) error {
		return a.recordUnapplied(ctx, id.TenantID, op, d, rec)
	})
	return errcode.Wrap(errcode.InternalError, "", cause)
}

// recordUnapplied stores the record the authoring runs job replays the step from (§7.3.26 item 8).
func (a *Authoring) recordUnapplied(ctx context.Context, tenantID uuid.UUID, op string, d authoring.Deliverable, rec stepRecord) error {
	return a.d.Failures.Record(ctx, portlc.TerminalFailure{
		ID: a.newID(), TenantID: tenantID, TenderID: &d.TenderID, Operation: op, SubjectID: &d.ID,
		Inputs:   inputsOf(rec),
		Attempts: 1, ErrorCode: "TRANSACTION_FAILED", At: a.now(),
	})
}

// allSections reads every Section of the Deliverable in position order, page by page.
func allSections(ctx context.Context, reads portauth.ReadStore, tenantID, deliverableID uuid.UUID) ([]authoring.Section, error) {
	var sections []authoring.Section
	for after := 0; ; {
		page, err := reads.Sections(ctx, tenantID, deliverableID, after, sectionReadLimit)
		if err != nil {
			return nil, err
		}
		sections = append(sections, page...)
		if len(page) < sectionReadLimit {
			return sections, nil
		}
		after = page[len(page)-1].Position
	}
}

// renderSource reads the Sections' current versions in position order for the artifact (§7.4.10 step 4).
func (a *Authoring) renderSource(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) (portauth.RenderSource, error) {
	rows, err := a.renderRows(ctx, tenantID, d)
	if err != nil {
		return portauth.RenderSource{Title: d.Title}, err
	}
	return a.renderSourceOf(ctx, tenantID, d, rows)
}

// renderRows are the Sections and content versions the artifact renders, which the authoring runs job reads inside a
// transaction and renders from outside it.
type renderRows struct {
	sections []authoring.Section
	versions map[uuid.UUID]authoring.ContentVersion
}

func (a *Authoring) renderRows(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable) (renderRows, error) {
	sections, err := allSections(ctx, a.d.Reads, tenantID, d.ID)
	if err != nil {
		return renderRows{}, err
	}
	var ids []uuid.UUID
	for _, s := range sections {
		if s.CurrentContentVersionID != nil && s.State != authoring.SectionAbandoned {
			ids = append(ids, *s.CurrentContentVersionID)
		}
	}
	versions, err := a.d.Reads.ContentVersionsByID(ctx, tenantID, ids)
	return renderRows{sections: sections, versions: versions}, err
}

func (a *Authoring) renderSourceOf(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable, rows renderRows) (portauth.RenderSource, error) {
	src := portauth.RenderSource{Title: d.Title, TenderID: d.TenderID, DeliverableKey: d.Key, ProfileVersion: d.ProfileVersion}
	for _, r := range renderedSections(d, rows) {
		v := r.version
		if err := v.FileRefusal(); err != nil {
			return src, err
		}
		src.Versions = append(src.Versions, v.ID)
		if d.NativeFile && v.IsFile() {
			src.File = &v
			return src, nil
		}
		text, err := a.versionText(ctx, tenantID, v)
		if err != nil {
			return src, err
		}
		src.Sections = append(src.Sections, portauth.RenderSection{Title: r.title, Text: text})
	}
	return src, nil
}

type renderedSection struct {
	title   string
	version authoring.ContentVersion
}

// renderedSections are the Sections an artifact renders, each with its current version. A native-file Deliverable ends
// at its file (§7.4.10 step 4).
func renderedSections(d authoring.Deliverable, rows renderRows) []renderedSection {
	var out []renderedSection
	for _, s := range rows.sections {
		if s.CurrentContentVersionID == nil || s.State == authoring.SectionAbandoned {
			continue
		}
		v := rows.versions[*s.CurrentContentVersionID]
		out = append(out, renderedSection{title: s.Title, version: v})
		if d.NativeFile && v.IsFile() {
			break
		}
	}
	return out
}

func (a *Authoring) versionText(ctx context.Context, tenantID uuid.UUID, v authoring.ContentVersion) (string, error) {
	body, err := a.d.Objects.Get(ctx, v.ObjectKey, "")
	if err != nil {
		return "", errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	defer func() { _ = body.Close() }()
	ciphertext, err := io.ReadAll(body)
	if err != nil {
		return "", errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return a.decrypt(ctx, tenantID, tableContent, v.ID, string(ciphertext))
}

// ReviewTarget is the state a Deliverable reaches when its prepare step completes, from its node keys (§7.3.8 step 4).
func ReviewTarget(d authoring.Deliverable) authoring.DeliverableState {
	switch {
	case d.Nodes.Review != nil:
		return authoring.DeliverableInReview
	case d.Nodes.Approve != nil:
		return authoring.DeliverableAwaitingApproval
	}
	return authoring.DeliverableApproved
}

// Moved is a Deliverable after a workflow move, with the artifact it rendered.
type Moved struct {
	authoring.Deliverable
	ArtifactID     *uuid.UUID
	ArtifactVoided bool
}

// SubmitForReview completes the prepare step and moves the Deliverable to the state its skeleton gives (§7.3.8).
func (a *Authoring) SubmitForReview(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, recordVersion int64) (Moved, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Moved{}, false, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return Moved{}, false, err
		}
		d, err := a.deliverable(ctx, id.TenantID, tenderID, res.ID)
		return replayedMove(d, res), true, err
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Moved{}, false, err
	}
	if err := workflowOpen(t); err != nil {
		return Moved{}, false, err
	}
	d, err := a.deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if err != nil {
		return Moved{}, false, err
	}
	if id.LevelIn(d.OwningDepartmentID) < identity.LevelPreparator {
		return Moved{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	steps, err := a.steps(ctx, id, d)
	if err != nil {
		return Moved{}, false, err
	}
	step, held, err := a.heldStep(ctx, id, key, d, authoring.TierPrepare, steps, ResultStepCompletion)
	if err != nil {
		return Moved{}, false, err
	}
	if !held {
		return Moved{}, false, errcode.New(errcode.NotStepHolder, "")
	}
	if d.State != authoring.DeliverableInPreparation {
		return Moved{}, false, errcode.New(errcode.DeliverableStateConflict, "")
	}
	sections, err := allSections(ctx, a.d.Reads, id.TenantID, d.ID)
	if err != nil {
		return Moved{}, false, err
	}
	// Ahead of the unsubmitted check: a Section whose file waits for its scan is still Drafting.
	if err := a.requireCleanFiles(ctx, id.TenantID, d, sections...); err != nil {
		return Moved{}, false, err
	}
	var unsubmitted []string
	for _, s := range sections {
		if s.Unsubmitted() {
			unsubmitted = append(unsubmitted, s.ID.String())
		}
	}
	if len(unsubmitted) > 0 {
		return Moved{}, false, errcode.New(errcode.MandatorySectionsNotSubmitted, "").With("section_ids", unsubmitted)
	}
	if d.RecordVersion != recordVersion {
		return Moved{}, false, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
	}
	target := ReviewTarget(d)
	var rendered *portauth.Rendered
	if target == authoring.DeliverableAwaitingApproval {
		if rendered, err = a.render(ctx, id, d); err != nil {
			return Moved{}, false, err
		}
	}
	claim, err := a.claimOf(ctx, ResultStepCompletion, id, key, d, step, stepPlan{target: nodeOfLanding(d, target)})
	if err != nil {
		return Moved{}, false, err
	}
	var out Moved
	called := false
	res, replayed, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   a.d.Lease,
		Pending: claim,
		Call: func(ctx context.Context, repeat bool) error {
			err := a.completeStep(ctx, id, step, "prepared", repeat)
			called = err == nil
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			var err error
			out, err = a.prepared(ctx, id, d, recordVersion, target, rendered)
			return storedMove(d, out), err
		},
	})
	if err != nil && called {
		return Moved{}, false, a.unapplied(ctx, id, OpStepCompletionUnapplied, key, d, step, stepPlan{target: nodeOfLanding(d, target)}, err)
	}
	if err != nil || !replayed {
		return out, replayed, err
	}
	d, err = a.deliverable(ctx, id.TenantID, tenderID, res.ID)
	return replayedMove(d, res), true, err
}

// storedMove is the answer kept under the key of a submission: the Deliverable and the artifact it rendered.
func storedMove(d authoring.Deliverable, out Moved) idempotency.Result {
	stored := idempotency.Result{Status: 200, Type: resultDeliverable, ID: d.ID}
	if out.ArtifactID != nil {
		stored.ArtifactID = *out.ArtifactID
	}
	return stored
}

// nodeOfLanding is the node the engine holds live once a Deliverable has landed in the state, or empty when no node
// of the Deliverable follows it.
func nodeOfLanding(d authoring.Deliverable, state authoring.DeliverableState) string {
	if state == authoring.DeliverableInReview {
		return deref(d.Nodes.Review)
	}
	if state == authoring.DeliverableAwaitingApproval {
		return deref(d.Nodes.Approve)
	}
	return ""
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// reviewedTarget is the state a Deliverable reaches when its review step completes (§7.3.9 step 13).
func reviewedTarget(d authoring.Deliverable) authoring.DeliverableState {
	if d.Nodes.Approve != nil {
		return authoring.DeliverableAwaitingApproval
	}
	return authoring.DeliverableApproved
}

// replayedMove answers a replayed submission with the Deliverable as it is now and the artifact the first request rendered.
func replayedMove(d authoring.Deliverable, res idempotency.Result) Moved {
	m := Moved{Deliverable: d}
	if res.ArtifactID != uuid.Nil {
		m.ArtifactID = &res.ArtifactID
	}
	return m
}

// render counts the render limiter of §14.5 and renders the Deliverable's artifact.
func (a *Authoring) render(ctx context.Context, id identity.Identity, d authoring.Deliverable) (*portauth.Rendered, error) {
	if err := a.d.Limiter.Allow(ctx, id.TenantID, id.UserID, renderLimiterName, a.d.RenderLimit); err != nil {
		return nil, err
	}
	src, err := a.renderSource(ctx, id.TenantID, d)
	if err != nil {
		return nil, err
	}
	r, err := a.d.Artifacts.Render(ctx, id.TenantID, d.ID, src)
	return &r, err
}

// prepared moves the Deliverable after its prepare step completed (§7.3.8 step 8).
func (a *Authoring) prepared(ctx context.Context, id identity.Identity, d authoring.Deliverable, recordVersion int64,
	target authoring.DeliverableState, rendered *portauth.Rendered,
) (Moved, error) {
	if _, err := a.d.Tenders.Lock(ctx, id.TenantID, d.TenderID); err != nil {
		return Moved{}, err
	}
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return Moved{}, err
	}
	if locked.RecordVersion != recordVersion {
		return Moved{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", locked.RecordVersion)
	}
	if locked.State != authoring.DeliverableInPreparation {
		return Moved{}, errcode.New(errcode.DeliverableStateConflict, "")
	}
	sections, err := allSections(ctx, a.d.Reads, id.TenantID, d.ID)
	if err != nil {
		return Moved{}, err
	}
	// A late verdict locks the Deliverable first, so what is read here cannot change before the commit.
	if err := a.requireCleanFiles(ctx, id.TenantID, locked, sections...); err != nil {
		return Moved{}, err
	}
	out := Moved{}
	if rendered != nil {
		artifact, err := a.d.Artifacts.Record(ctx, id.TenantID, d.TenderID, d.ID, *rendered, person(id), id.RequestID)
		if err != nil {
			return Moved{}, err
		}
		out.ArtifactID = &artifact
	}
	out.Deliverable, err = a.moveDeliverable(ctx, id, locked, target, authoring.CausePrepareCompleted, nil)
	return out, err
}

// workflowOpen refuses a workflow route on a closed Tender or one On hold (§7.3.1 rule 4).
func workflowOpen(t lifecycle.Tender) error {
	if err := open(t); err != nil {
		return err
	}
	if t.State == lifecycle.StateOnHold {
		return errcode.New(errcode.TenderOnHold, "")
	}
	return nil
}

func (a *Authoring) deliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	d, err := a.d.Reads.Deliverable(ctx, tenantID, tenderID, deliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return d, errcode.New(errcode.DeliverableNotFound, "")
	}
	return d, err
}

// CommentInput is a comment written with an outcome or on its own.
type CommentInput struct {
	Body     string          `json:"body"`
	Quote    *string         `json:"quoted_passage,omitempty"`
	Position json.RawMessage `json:"passage_position,omitempty"`
}

// sealedComment is a comment encrypted before its transaction.
type sealedComment struct {
	id        uuid.UUID
	protected string
}

func (a *Authoring) sealComments(ctx context.Context, tenantID uuid.UUID, in []CommentInput) ([]sealedComment, error) {
	out := make([]sealedComment, 0, len(in))
	for _, c := range in {
		raw, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		cid := a.newID()
		protected, err := a.d.Crypto.Encrypt(ctx, tenantID, tableComment, cid, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, sealedComment{id: cid, protected: protected})
	}
	return out, nil
}

// insertComments writes the comments of one outcome and appends CommentAdded for each.
func (a *Authoring) insertComments(ctx context.Context, id identity.Identity, tenderID uuid.UUID, o authoring.ReviewOutcome, comments []sealedComment) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, 0, len(comments))
	for _, sc := range comments {
		c, err := a.d.Store.InsertComment(ctx, authoring.Comment{
			ID: sc.id, TenantID: id.TenantID, SectionID: o.SectionID, ContentVersionID: o.ContentVersionID, OutcomeID: &o.ID,
			AuthorID: id.UserID, Protected: sc.protected,
		})
		if err != nil {
			return nil, err
		}
		if _, err := a.append(ctx, id, tenderID, authoring.EntryCommentAdded, authoring.CommentFacts(c)); err != nil {
			return nil, err
		}
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// firstLine is a short reason for the engine, taken from the first comment of a return.
func firstLine(comments []CommentInput) string {
	if len(comments) == 0 {
		return ""
	}
	line, _, _ := strings.Cut(comments[0].Body, "\n")
	if r := []rune(line); len(r) > 500 {
		line = string(r[:500])
	}
	return line
}
