package documents

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

const (
	EntryDeleted  = "DocumentVersionDeleted"
	EntryRestored = "DocumentVersionRestored"
	EntryMoved    = "DocumentVersionMoved"
	EntryPurged   = "DocumentVersionPurged"

	EntryAddendumFlagged = "AddendumFlagged"
	EntryAddendumDecided = "AddendumDecided"
)

// Deleted reasons (§2.7).
const (
	ReasonPerson       = "person"
	ReasonMoved        = "moved"
	ReasonForeignPurge = "foreign_purge"
	// ReasonErasure is the reason of a version an erasure request purged (§19.4 step 6).
	ReasonErasure = "erasure"

	// ReasonDeadlineMoved flags a version as a possible addendum when an extraction moves the deadline (§7.2.14 step 8).
	ReasonDeadlineMoved = "deadline_moved"
	// ReasonKeyFieldChanged and ReasonRegimeChanged are the other two addendum reasons (§7.2.13 step 1).
	ReasonKeyFieldChanged = "key_field_changed"
	ReasonRegimeChanged   = "regime_or_structure_changed"
	ReasonUnnamed         = "unnamed"
)

func init() {
	evidence.RegisterShape(EntryDeleted, "document_version_id", "document_id", "tender_id", "version_no", "deleted_reason",
		"purge_due_at", "text_sha256")
	evidence.RegisterShape(EntryRestored, "document_version_id", "document_id", "tender_id", "version_no", "duplicate_of_id")
	evidence.RegisterShape(EntryMoved, "source_tender_id", "target_tender_id", "source_document_version_id", "source_document_id",
		"target_document_version_id", "target_document_id", "text_sha256")
	evidence.RegisterShape(EntryPurged, "document_version_id", "document_id", "version_no", "text_sha256")
	evidence.RegisterShape(EntryAddendumFlagged, "document_version_id", "reasons")
}

// DeletedFacts is the DocumentVersionDeleted payload. A version without a Tender carries identifiers only (§7.2.8).
func DeletedFacts(v Version) map[string]any {
	p := map[string]any{
		"document_version_id": v.ID, "document_id": v.DocumentID, "version_no": v.VersionNo, "deleted_reason": *v.DeletedReason,
		"purge_due_at": v.PurgeDueAt.UTC().Format(evidence.OccurredAtLayout),
	}
	if v.TenderID != nil {
		p["tender_id"] = *v.TenderID
	}
	return p
}

// RestoredFacts is the DocumentVersionRestored payload. A version of a held handover has no Tender (§7.1.18).
func RestoredFacts(v Version) map[string]any {
	p := map[string]any{"document_version_id": v.ID, "document_id": v.DocumentID, "version_no": v.VersionNo}
	if v.TenderID != nil {
		p["tender_id"] = *v.TenderID
	}
	if v.DuplicateOfID != nil {
		p["duplicate_of_id"] = *v.DuplicateOfID
	}
	return p
}

func MovedFacts(source, target Version) map[string]any {
	return map[string]any{
		"source_tender_id": *source.TenderID, "target_tender_id": *target.TenderID,
		"source_document_version_id": source.ID, "source_document_id": source.DocumentID,
		"target_document_version_id": target.ID, "target_document_id": target.DocumentID,
	}
}

func PurgedFacts(v Version) map[string]any {
	return map[string]any{"document_version_id": v.ID, "document_id": v.DocumentID, "version_no": v.VersionNo}
}

// PurgedEvent is the TenderDocumentPurged payload (§6.2.2.6). A tenant-level version carries no tender_id.
func PurgedEvent(v Version) map[string]any {
	p := map[string]any{"document_id": v.DocumentID, "document_version_id": v.ID, "version_number": v.VersionNo}
	if v.TenderID != nil {
		p["tender_id"] = *v.TenderID
	}
	return p
}

// DeletedEvent is the TenderDocumentDeleted payload (§6.2.2.4).
func DeletedEvent(v Version) map[string]any {
	return map[string]any{
		"tender_id": *v.TenderID, "document_id": v.DocumentID, "document_version_id": v.ID, "deleted_reason": *v.DeletedReason,
	}
}

// RestoredEvent is the TenderDocumentRestored payload (§6.2.2.5).
func RestoredEvent(v Version) map[string]any {
	return map[string]any{"tender_id": *v.TenderID, "document_id": v.DocumentID, "document_version_id": v.ID}
}

// RestoreRefused reports whether a deleted version can no longer be restored (§7.2.6 step 3).
func RestoreRefused(v Version, now time.Time) bool {
	switch {
	case v.PurgeDueAt != nil && !v.PurgeDueAt.After(now):
		return true
	case v.DeletedReason == nil || *v.DeletedReason != ReasonPerson:
		return true
	}
	return false
}
