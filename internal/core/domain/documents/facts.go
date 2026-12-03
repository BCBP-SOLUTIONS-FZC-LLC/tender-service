package documents

import (
	"path"
	"strings"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

const (
	EntryReceived    = "DocumentVersionReceived"
	EntryDuplicate   = "DuplicateArrivalRecorded"
	EntryRoleChanged = "DocumentRoleChanged"
	EntryIngestMoved = "DocumentIngestMoved"
)

func init() {
	received := []string{"document_version_id", "document_id", "tender_id", "version_no", "content_hash", "size_bytes",
		"media_type", "document_role", "role_source", "name_sha256"}
	evidence.RegisterShape(EntryReceived, received...)
	evidence.RegisterShape(EntryDuplicate, append(received, "duplicate_of_id")...)
	evidence.RegisterShape(EntryRoleChanged, "document_version_id", "document_id", "document_role", "role_source", "role_version")
	evidence.RegisterShape(EntryIngestMoved, "document_version_id", "from_state", "to_state")
}

// ReceivedEvent is the TenderDocumentVersionReceived payload (§6.2.2).
func ReceivedEvent(v Version, restricted bool) map[string]any {
	p := map[string]any{
		"document_id": v.DocumentID, "document_version_id": v.ID, "version_number": v.VersionNo, "object_key": v.ObjectKey,
		"object_version_id": deref(v.ObjectVersionID), "wrapped_data_key": deref(v.WrappedDataKey), "media_type": v.MediaType,
		"size_bytes": v.SizeBytes, "sha256": v.ContentHash, "claimed_role": v.Role, "role_confidence": v.RoleConfidence,
		"role_set_by_person": v.RoleSource == RolePerson, "role_version": v.RoleVersion, "tender_restricted": restricted,
		"is_replacement": v.VersionNo > 1,
	}
	if v.TenderID != nil {
		p["tender_id"] = *v.TenderID
	}
	if v.DataKeyVersion != nil {
		p["data_key_version"] = *v.DataKeyVersion
	}
	if v.DuplicateOfID != nil {
		p["duplicate_of_version_id"] = *v.DuplicateOfID
	}
	if ext := strings.TrimPrefix(path.Ext(deref(v.Name)), "."); ext != "" {
		p["extension"] = strings.ToLower(ext)
	}
	return p
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
