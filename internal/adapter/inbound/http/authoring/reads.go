package authoring

import (
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

type readHandlers struct {
	reads *svcauth.Reads
	log   errorLogger
}

// content streams a clean file version (LLD §5.2.3.2.11).
func (h *readHandlers) content(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id", "version_id")
	if !ok {
		return
	}
	f, err := h.reads.Content(c.Request.Context(), web.Caller(c), ids[0], ids[1], ids[2])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = f.Body.Close() }()
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	c.Header("Content-Length", strconv.FormatInt(f.Size, 10))
	c.Status(http.StatusOK)
	c.Header("Content-Type", f.MediaType)
	if _, err := io.Copy(c.Writer, f.Body); err != nil && h.log != nil {
		h.log.Error("content version stream ended early", map[string]any{
			"tender_id": ids[0].String(), "section_id": ids[1].String(), "version_id": ids[2].String(), "error": err.Error(),
		})
	}
}

var deliverableStates = []authoring.DeliverableState{
	authoring.DeliverableNotStarted, authoring.DeliverableInPreparation, authoring.DeliverableInReview,
	authoring.DeliverableAwaitingApproval, authoring.DeliverableApproved, authoring.DeliverableAbandoned,
}

var steps = map[string]authoring.Tier{"prepare": authoring.TierPrepare, "review": authoring.TierReview, "approve": authoring.TierApprove}

func (h *readHandlers) deliverables(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portauth.DeliverableFilter{
		Limit: web.ParseLimit(c, &bad), StageID: web.QueryUUID(c, "stage_id", &bad),
		DepartmentID: web.QueryUUID(c, "department_id", &bad), PackageID: web.QueryUUID(c, "package_id", &bad),
		OwnerUserID: web.QueryUUID(c, "owner_user_id", &bad),
	}
	if raw, given := c.GetQuery("state"); given {
		st := authoring.DeliverableState(raw)
		if !slices.Contains(deliverableStates, st) {
			bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not a Deliverable state"})
		}
		f.State = &st
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	f.After = after
	page, err := h.reads.Deliverables(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, d := range page.Items {
		items[i] = deliverableJSON(d)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(page.Next)})
}

func (h *readHandlers) deliverable(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	d, err := h.reads.Deliverable(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := deliverableJSON(d.DeliverableView)
	out["step_known"] = d.StepKnown
	out["current_step"] = nil
	if d.Step != nil {
		out["current_step"] = gin.H{
			"tier": d.Step.Tier, "node_key": d.Step.NodeKey, "task_id": d.Step.TaskID, "assignee_user_ids": nonNil(d.Step.Assignees),
			"due_at": web.Time(d.Step.DueAt),
		}
	}
	out["live_run_id"] = d.LiveRunID
	out["artifact"] = nil
	if d.Artifact != nil {
		out["artifact"] = gin.H{"id": d.Artifact.ID, "state": d.Artifact.State, "rendered_hash": d.Artifact.RenderedHash, "rendered_at": web.Time(&d.Artifact.RenderedAt)}
	}
	out["newer_profile_version"] = d.NewerProfileVersion
	out["evidence_grade"] = d.Grade
	out["not_computed_present"] = d.NotComputedPresent
	out["stale_section_count"] = d.StaleSections
	c.JSON(http.StatusOK, out)
}

func (h *readHandlers) sections(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	after, err := web.DecodeOffset(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	page, err := h.reads.Sections(c.Request.Context(), web.Caller(c), ids[0], ids[1], after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, s := range page.Items {
		items[i] = sectionJSON(s)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": offsetCursor(page.Next)})
}

func (h *readHandlers) section(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	s, err := h.reads.Section(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := sectionJSON(s.SectionView)
	outcomes := make([]gin.H, len(s.Outcomes))
	for i, o := range s.Outcomes {
		outcomes[i] = OutcomeJSON(o)
	}
	out["outcomes"] = outcomes
	out["two_person_rule"] = s.TwoPersonRule
	out["caller_excluded_by_two_person_rule"] = s.CallerExcluded
	out["latest_kti_version_id"] = s.LatestKTI
	removed := make([]gin.H, len(s.RemovedSources))
	for i, r := range s.RemovedSources {
		removed[i] = gin.H{"document_version_id": r.DocumentVersionID, "cause": r.Cause, "removed_at": web.Time(&r.RemovedAt)}
	}
	out["removed_sources"] = removed
	c.JSON(http.StatusOK, out)
}

func (h *readHandlers) versions(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	before, err := web.DecodeOffset(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	if c.Query("cursor") == "" {
		before = math.MaxInt32
	} else if before == 0 {
		web.AbortWithError(c, errcode.New(errcode.InvalidCursor, ""))
		return
	}
	page, err := h.reads.Versions(c.Request.Context(), web.Caller(c), ids[0], ids[1], before, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, v := range page.Items {
		items[i] = versionJSON(v)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": offsetCursor(page.Next)})
}

func (h *readHandlers) version(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id", "version_id")
	if !ok {
		return
	}
	v, err := h.reads.Version(c.Request.Context(), web.Caller(c), ids[0], ids[1], ids[2])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := versionJSON(v.VersionView)
	out["content"] = v.Content
	out["download_url"], out["expires_at"] = nil, nil
	if v.IsFile() {
		out["download_url"] = web.UserPrefix + "/tenders/" + ids[0].String() + "/sections/" + ids[1].String() + "/versions/" + ids[2].String() + "/content"
	}
	out["evidence_grade"] = v.Grade
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, out)
}

func (h *readHandlers) workItems(c *gin.Context) {
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	var step authoring.Tier
	if raw, given := c.GetQuery("step"); given {
		var known bool
		if step, known = steps[raw]; !known {
			bad = append(bad, &errcode.FieldError{Field: "step", Message: "is not prepare, review or approve"})
		}
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	page, err := h.reads.WorkItems(c.Request.Context(), web.Caller(c), step, after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, w := range page.Items {
		items[i] = gin.H{
			"tender_id": w.Deliverable.TenderID, "tender_title": w.TenderTitle, "deliverable_id": w.Deliverable.ID,
			"title": w.Deliverable.Title, "step": stepName(w.Step), "deliverable_state": w.Deliverable.State, "task_id": w.TaskID,
			"due_at": web.Time(w.DueAt), "sections_needing_action": w.SectionsNeedingAction, "holder_verified": w.HolderVerified,
			"artifact": artifactSummaryJSON(w.Artifact),
		}
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "source": page.Source, "next_cursor": idCursor(page.Next)})
}

func artifactSummaryJSON(a *portauth.ArtifactSummary) any {
	if a == nil {
		return nil
	}
	return gin.H{"id": a.ID, "state": a.State, "rendered_hash": a.RenderedHash, "rendered_at": a.RenderedAt.UTC().Format(time.RFC3339Nano)}
}

func stepName(t authoring.Tier) string {
	for name, v := range steps {
		if v == t {
			return name
		}
	}
	return ""
}

func deliverableJSON(d svcauth.DeliverableView) gin.H {
	counts := gin.H{}
	for _, st := range []authoring.SectionState{authoring.SectionNotStarted, authoring.SectionDrafting, authoring.SectionInReview,
		authoring.SectionApproved, authoring.SectionAbandoned} {
		counts[string(st)] = d.Counts[st]
	}
	return gin.H{
		"id": d.ID, "tender_id": d.TenderID, "stage_id": d.StageID, "package_id": d.PackageID, "deliverable_key": d.Key,
		"title": d.Title, "skeleton_key": d.SkeletonKey, "profile_version": d.ProfileVersion, "eligibility": d.Eligibility,
		"native_file": d.NativeFile, "owning_department_id": d.OwningDepartmentID,
		"contributing_department_ids": nonNil(d.ContributingDepartments), "state": d.State, "section_counts": counts,
		"owner_user_id": d.OwnerUserID, "due_at": web.Time(d.DueAt), "overdue": d.Overdue(time.Now()), "record_version": d.RecordVersion, "updated_at": d.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func sectionJSON(s svcauth.SectionView) gin.H {
	out := gin.H{
		"id": s.ID, "position": s.Position, "title": s.Title, "skeleton_entry_key": s.EntryKey, "section_type": s.Type,
		"mandatory": s.Mandatory, "tiers": s.Tiers, "state": s.State, "tier_reached": s.TierReached,
		"depends_on_section_ids": nonNil(s.DependsOn), "record_version": s.RecordVersion, "open_comment_count": s.OpenComments,
		"open_gap_count": s.OpenGaps, "has_draft": s.HasDraft, "evidence_grade": s.Grade,
	}
	out["current_version"] = nil
	if s.Current != nil {
		out["current_version"] = gin.H{
			"id": s.Current.ID, "version_no": s.Current.VersionNo, "author_subject_id": s.Current.AuthorID,
			"created_at": s.Current.CreatedAt.UTC().Format(time.RFC3339Nano), "generation_id": s.Current.GenerationID,
			"superseded_terms": s.Superseded,
		}
	}
	return out
}

func versionJSON(v svcauth.VersionView) gin.H {
	var scan *authoring.ScanState
	if v.ScanState != "" {
		scan = &v.ScanState
	}
	return gin.H{
		"scan_state": scan, "scan_reason": v.ScanReason,
		"id": v.ID, "version_no": v.VersionNo, "content_hash": v.ContentHash, "author_subject_id": v.AuthorID,
		"generation_id": v.GenerationID, "generation_section_version": v.GenerationSectionVersion, "kti_version_id": v.KTIVersionID,
		"caused_by_comment_id": v.CausedByCommentID, "file_name": v.FileName, "media_type": v.MediaType,
		"cited_document_version_ids": nonNil(v.CitedDocumentVersions), "created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano),
		"superseded_terms": v.Superseded, "section_state": v.SectionState, "deliverable_state": v.DeliverableState,
	}
}

// OutcomeJSON is the ReviewOutcome schema.
func OutcomeJSON(o authoring.ReviewOutcome) gin.H {
	out := gin.H{
		"id": o.ID, "section_id": o.SectionID, "content_version_id": o.ContentVersionID, "tier": o.Tier, "approved": o.Approved,
		"actor_subject_id": o.ActorID, "return_target_node_key": o.ReturnTargetNodeKey,
		"created_at": o.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	if o.TwoPersonRuleOffReason != nil {
		out["two_person_rule_off_reason"] = *o.TwoPersonRuleOffReason
	}
	return out
}

func nonNil(ids []uuid.UUID) []uuid.UUID {
	if ids == nil {
		return []uuid.UUID{}
	}
	return ids
}

func idCursor(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := web.EncodeID(*id)
	return &s
}

func offsetCursor(n *int) *string {
	if n == nil {
		return nil
	}
	s := web.EncodeOffset(*n)
	return &s
}
