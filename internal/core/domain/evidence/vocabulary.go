package evidence

import (
	"fmt"
	"maps"
	"slices"
	"sync"
)

// Vocabulary is the closed set of entry types of LLD §3.9, across both kinds of chain.
var Vocabulary = setOf(
	// Lifecycle.
	"TenderRecorded", "TenderUpdated", "TenderMoved", "StageStarted", "StageMoved", "StageCancelled",
	"StageStartRefused", "HandoverReceived", "HandoverDecided", "HandoverReopened",
	"ClassificationCorrected", "DepartmentsShared", "DepartmentsUnshared", "RestrictionApplied",
	"GrantRequested", "GrantRevoked", "TerminalFailureRecorded", "TerminalFailureResolved",
	// Documents.
	"DocumentVersionReceived", "DuplicateArrivalRecorded", "DocumentRoleChanged", "DocumentIngestMoved",
	"DocumentVersionDeleted", "DocumentVersionRestored", "DocumentVersionMoved", "DocumentVersionPurged",
	"KeyInformationExtracted", "KeyInformationVerified", "ReturnableMarked", "AddendumFlagged",
	"AddendumDecided",
	// Authoring.
	"DeliverableMoved", "DeliverableProfileMoved", "ContentSubmitted", "ReviewRecorded", "ReviewForced",
	"CommentAdded", "CommentResolved", "CommentReopened", "GapOpened", "GapMoved", "GapClosed",
	"ClarificationMoved", "AutomationRunStarted", "OutlineReleased", "AutomationRunEnded",
	"DepartmentDeclined",
	// Sealing.
	"DecisionRecorded", "DecisionApprovalFilled", "DecisionCancelled", "ArtifactSealed", "ArtifactVoided",
	"ApprovalAttemptUnattached", "SubmissionRecorded", "SubmissionCorrected",
	"CounterpartyResponseRecorded", "RiskProfileComputed", "SubmissionPackageAssembled",
	"PackagingRulesChanged",
	// Procurement.
	"PackageMoved", "PackageAbandoned", "PackageRetendered", "InvitationMoved", "InvitationWithdrawn",
	"PostBidItemRecorded",
	// Commercial.
	"SecurityRecordMoved", "SecurityCancelled", "PricingHandoffMoved", "ComplianceItemWithdrawn",
	"ComplianceItemRestored", "PartnerRecorded", "PartnerChanged", "PartnerRemoved", "OutcomeWritten",
	"LibraryPromotionRecorded",
	// Tenant chain only.
	"StageBindingChanged", "TenantSettingChanged", "TenderPurged", "ErasureRequested", "ErasureApplied",
	"SubjectAccessRequested", "SubjectAccessCompleted", "TenantDepartureMoved", "RestoreApplied",
)

var (
	shapesMu sync.RWMutex
	shapes   = map[string]map[string]bool{}
)

// RegisterShape sets the closed payload shape of an entry type. A module
// registers the shapes of the entry types it writes. Registering a type twice
// with another field set panics, because two writers of one fact must agree.
func RegisterShape(entryType string, fields ...string) {
	if !Vocabulary[entryType] {
		panic(fmt.Sprintf("evidence: %s is not in the vocabulary", entryType))
	}
	shapesMu.Lock()
	defer shapesMu.Unlock()
	want := setOf(fields...)
	if got, ok := shapes[entryType]; ok && !maps.Equal(got, want) {
		panic(fmt.Sprintf("evidence: %s registered with two shapes", entryType))
	}
	shapes[entryType] = want
}

// Shape returns the registered fields of an entry type, sorted.
func Shape(entryType string) ([]string, bool) {
	shapesMu.RLock()
	defer shapesMu.RUnlock()
	s, ok := shapes[entryType]
	return slices.Sorted(maps.Keys(s)), ok
}

func checkShape(entryType string, payload map[string]any) error {
	if !Vocabulary[entryType] {
		return fmt.Errorf("%w: %q", ErrUnknownEntryType, entryType)
	}
	shapesMu.RLock()
	fields, ok := shapes[entryType]
	shapesMu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrShapeUndefined, entryType)
	}
	for k := range payload {
		if !fields[k] {
			return fmt.Errorf("%w: %s.%s", ErrUnknownField, entryType, k)
		}
	}
	return nil
}

func setOf(items ...string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

// Shapes of §7.3.27 that list their fields. ContentSubmitted and ReviewRecorded
// carry every column of their row and are registered by the authoring module.
func init() {
	RegisterShape("DeliverableMoved", "deliverable_id", "from_state", "to_state", "cause", "section_ids", "reason_hash")
	RegisterShape("DeliverableProfileMoved", "deliverable_id", "from_profile_version", "to_profile_version", "moves", "reason_hash")
	RegisterShape("ReviewForced", "deliverable_id", "kind", "from_state", "to_state", "moves", "reason_hash")
	RegisterShape("CommentAdded", "comment_id", "section_id", "content_version_id", "parent_comment_id", "review_outcome_id", "author_id", "system_authored")
	RegisterShape("CommentResolved", "comment_id", "section_id", "resolved_by", "resolved_at")
	RegisterShape("CommentReopened", "comment_id", "section_id", "reopened_by", "earlier_resolved_by", "earlier_resolved_at")
	RegisterShape("GapOpened", "gap_id", "source", "subject_key", "section_id")
	RegisterShape("GapMoved", "gap_id", "from_state", "to_state", "clarification_item_id", "actor_id")
	RegisterShape("GapClosed", "gap_id", "resolution", "closed_by", "assumption_hash")
	RegisterShape("ClarificationMoved", "clarification_id", "from_state", "to_state", "round", "from_counterparty", "package_id", "vendor_id", "parent_item_id", "submission_id", "late", "impact", "actor_id")
	RegisterShape("AutomationRunStarted", "run_id", "deliverable_id", "started_by", "principal_id", "auto_release_outline")
	RegisterShape("OutlineReleased", "run_id", "generation_id", "outline_version", "released_by", "automatic")
	RegisterShape("AutomationRunEnded", "run_id", "end_reason", "source")
	RegisterShape("AddendumDecided", "document_version_id", "material", "decided_by", "stage_id")
	RegisterShape("DepartmentDeclined", "question_id", "stage_id", "package_id", "deliverable_key", "department_id", "answered_by", "on_behalf")
}
