package authoring

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// Evidence entry types this module appends; their payload shapes are §7.3.27.
const (
	EntryDeliverableMoved   = "DeliverableMoved"
	EntryAssigned           = "DeliverableAssigned"
	EntryDepartmentDeclined = "DepartmentDeclined"
	EntryContentSubmitted   = "ContentSubmitted"
	EntryContentCleared     = "ContentVersionCleared"
	EntryContentBlocked     = "ContentVersionBlocked"
	EntryGapOpened          = "GapOpened"
	EntryGapClosed          = "GapClosed"
	EntryGapMoved           = "GapMoved"
	EntryClarification      = "ClarificationMoved"
	EntryReviewRecorded     = "ReviewRecorded"
	EntryCommentAdded       = "CommentAdded"
	EntryCommentResolved    = "CommentResolved"
	EntryCommentReopened    = "CommentReopened"
	EntryReviewForced       = "ReviewForced"
	EntryProfileMoved       = "DeliverableProfileMoved"
	EntryLibraryPromotion   = "LibraryPromotionRecorded"
)

// Causes of DeliverableMoved (§7.3.27).
const (
	CauseCreated             = "created"
	CauseFirstContent        = "first_content"
	CauseApprovedWithoutTier = "approved_without_tier"
	CausePrepareCompleted    = "prepare_completed"
	CauseReviewCompleted     = "review_completed"
	CauseApproved            = "approved"
	CauseReturned            = "returned"
	CauseForcedBack          = "forced_back"
	CauseReopened            = "reopened"
	CauseNewRound            = "new_round"
	CauseProfileMoved        = "profile_moved"
	CauseAbandoned           = "abandoned"
	CauseStageEnd            = "stage_ended"
)

// Causes of DeliverableAssigned (§7.3.27).
const (
	CauseEdited            = "edited"
	CauseMembershipRevoked = "membership_revoked"
)

// AssignedFacts is the DeliverableAssigned payload (§7.3.27).
func AssignedFacts(after Deliverable, from *uuid.UUID, cause string) map[string]any {
	return map[string]any{
		"deliverable_id": after.ID, "from_owner_user_id": optID(from), "to_owner_user_id": optID(after.OwnerUserID),
		"due_at": optTime(after.DueAt), "cause": cause,
	}
}

// ClearedFacts is the ContentVersionCleared payload, written when a clean verdict moves a Section (§7.3.27).
func ClearedFacts(v ContentVersion, tenderID uuid.UUID, s Section) map[string]any {
	return map[string]any{
		"content_version_id": v.ID, "section_id": s.ID, "tender_id": tenderID, "section_state": string(s.State),
		"tier_reached": int(s.TierReached),
	}
}

// BlockedFacts is the ContentVersionBlocked payload (§7.3.27).
func BlockedFacts(v ContentVersion, tenderID uuid.UUID, reason string) map[string]any {
	return map[string]any{"content_version_id": v.ID, "section_id": v.SectionID, "tender_id": tenderID, "reason": reason}
}

func init() {
	evidence.RegisterShape(EntryContentCleared, "content_version_id", "section_id", "tender_id", "section_state", "tier_reached")
	evidence.RegisterShape(EntryContentBlocked, "content_version_id", "section_id", "tender_id", "reason")
	evidence.RegisterShape(EntryLibraryPromotion, "content_version_id", "section_id", "library_item_id", "library_item_version_id",
		"library_item_version_no", "text_replaced", "text_sha256")
	evidence.RegisterShape(EntryReviewRecorded, "id", "tenant_id", "section_id", "content_version_id", "tier", "approved",
		"actor_subject_id", "return_target_node_key", "created_at", "comment_ids", "section_state", "tier_reached",
		"two_person_rule_waiver_id")
	evidence.RegisterShape(EntryContentSubmitted, "id", "tenant_id", "section_id", "version_no", "object_key", "content_hash",
		"author_subject_id", "generation_id", "generation_section_version", "kti_version_id", "caused_by_comment_id", "file_name",
		"media_type", "size_bytes", "cited_document_version_ids", "created_at", "section_state", "tier_reached", "draft_record_version")
}

// SubmittedFacts is the ContentSubmitted payload: every column of the content version row and the Section's state and
// tier reached after the write (§7.3.27).
func SubmittedFacts(v ContentVersion, s Section, draftVersion *int64) map[string]any {
	p := map[string]any{
		"id": v.ID, "tenant_id": v.TenantID, "section_id": v.SectionID, "version_no": v.VersionNo, "object_key": v.ObjectKey,
		"content_hash": v.ContentHash, "author_subject_id": v.AuthorID, "generation_id": OptString(v.GenerationID),
		"generation_section_version": OptString(v.GenerationSectionVersion), "kti_version_id": optID(v.KTIVersionID),
		"caused_by_comment_id": optID(v.CausedByCommentID), "file_name": OptString(v.FileName), "media_type": OptString(v.MediaType), "size_bytes": optInt(v.SizeBytes),
		"cited_document_version_ids": idStrings(v.CitedDocumentVersions), "created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano),
		"section_state": string(s.State), "tier_reached": int(s.TierReached),
	}
	if draftVersion != nil {
		p["draft_record_version"] = *draftVersion
	}
	return p
}

func MovedFacts(d Deliverable, from *DeliverableState, cause string, sections []uuid.UUID, reasonHash *string) map[string]any {
	f := "(none)"
	if from != nil {
		f = string(*from)
	}
	p := map[string]any{
		"deliverable_id": d.ID, "from_state": f, "to_state": string(d.State), "cause": cause, "section_ids": idStrings(sections),
	}
	if reasonHash != nil {
		p["reason_hash"] = *reasonHash
	}
	return p
}

// ReviewedFacts is the ReviewRecorded payload: every column of the outcome row, its comments, and the Section's state
// and tier reached after the write (§7.3.27).
func ReviewedFacts(o ReviewOutcome, comments []uuid.UUID, s Section) map[string]any {
	return map[string]any{
		"id": o.ID, "tenant_id": o.TenantID, "section_id": o.SectionID, "content_version_id": o.ContentVersionID, "tier": int(o.Tier),
		"approved": o.Approved, "actor_subject_id": o.ActorID, "return_target_node_key": OptString(o.ReturnTargetNodeKey),
		"created_at": o.CreatedAt.UTC().Format(time.RFC3339Nano), "comment_ids": idStrings(comments), "section_state": string(s.State),
		"tier_reached": int(s.TierReached), "two_person_rule_waiver_id": optID(o.TwoPersonRuleWaiverID),
	}
}

// CommentFacts is the CommentAdded payload, identifiers only (§7.3.27).
func CommentFacts(c Comment) map[string]any {
	return map[string]any{
		"comment_id": c.ID, "section_id": c.SectionID, "content_version_id": c.ContentVersionID, "parent_comment_id": optID(c.ParentID),
		"review_outcome_id": optID(c.OutcomeID), "author_id": c.AuthorID, "system_authored": c.SystemAuthored,
	}
}

// GapMovedFacts is the payload of GapMoved, for a gap that waits on or leaves a Register item (§7.3.20 steps 8
// and 13).
func GapMovedFacts(before, after Gap, actor *uuid.UUID) map[string]any {
	item := before.ClarificationItemID
	if after.ClarificationItemID != nil {
		item = after.ClarificationItemID
	}
	return map[string]any{
		"gap_id": after.ID, "from_state": string(before.State), "to_state": string(after.State), "clarification_item_id": optID(item),
		"actor_id": optID(actor),
	}
}

// ClarificationFacts is the payload of ClarificationMoved; from is nil for an inserted item (§7.3.21).
func ClarificationFacts(c Clarification, from *ClarificationState, actor uuid.UUID) map[string]any {
	var fromState any
	if from != nil {
		fromState = string(*from)
	}
	return map[string]any{
		"clarification_id": c.ID, "from_state": fromState, "to_state": string(c.State), "round": c.Round,
		"from_counterparty": c.FromCounterparty, "package_id": optID(c.PackageID), "vendor_id": optID(c.VendorID),
		"parent_item_id": optID(c.ParentItemID), "submission_id": optID(c.IssuedInSubmissionID), "late": c.Late,
		"impact": OptString(c.Impact), "actor_id": actor,
	}
}

// ChangedEvent is the payload of TenderDeliverableChanged (§6.2.3.16).
func ChangedEvent(d Deliverable, chainSeq int64, at time.Time) map[string]any {
	return map[string]any{
		"tender_id": d.TenderID, "deliverable_id": d.ID, "stage_id": d.StageID, "package_id": optID(d.PackageID),
		"deliverable_key": d.Key, "owning_department_id": d.OwningDepartmentID,
		"contributing_department_ids": idStrings(d.ContributingDepartments), "state": string(d.State),
		"prepare_node_key": d.Nodes.Prepare, "review_node_key": d.Nodes.Review, "approve_node_key": d.Nodes.Approve,
		"owner_user_id": optID(d.OwnerUserID), "due_at": optTime(d.DueAt),
		"record_version": d.RecordVersion, "chain_seq": chainSeq, "occurred_at": at.UTC().Format(time.RFC3339Nano),
	}
}

// IDStrings are ids as payload strings.
func IDStrings(ids []uuid.UUID) []string { return idStrings(ids) }

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// OptString is a payload value of an optional string: the string, or null.
func OptString(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func optInt(n *int64) any {
	if n == nil {
		return nil
	}
	return *n
}

func optTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func optID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}
