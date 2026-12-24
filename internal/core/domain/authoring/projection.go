package authoring

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"
)

// LogEntry is one ContentSubmitted or ReviewRecorded entry of a Tender's chain (§7.3.26 item 1).
type LogEntry struct {
	Seq     int64
	Type    string
	Payload json.RawMessage
}

type submittedPayload struct {
	ID                       uuid.UUID   `json:"id"`
	TenantID                 uuid.UUID   `json:"tenant_id"`
	SectionID                uuid.UUID   `json:"section_id"`
	VersionNo                int         `json:"version_no"`
	ObjectKey                string      `json:"object_key"`
	ContentHash              string      `json:"content_hash"`
	AuthorID                 uuid.UUID   `json:"author_subject_id"`
	GenerationID             *string     `json:"generation_id"`
	GenerationSectionVersion *string     `json:"generation_section_version"`
	KTIVersionID             *uuid.UUID  `json:"kti_version_id"`
	CausedByCommentID        *uuid.UUID  `json:"caused_by_comment_id"`
	FileName                 *string     `json:"file_name"`
	MediaType                *string     `json:"media_type"`
	SizeBytes                *int64      `json:"size_bytes"`
	Cited                    []uuid.UUID `json:"cited_document_version_ids"`
	CreatedAt                time.Time   `json:"created_at"`
}

// ContentOf is the content version a ContentSubmitted payload records.
func ContentOf(payload json.RawMessage) (ContentVersion, error) {
	var p submittedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return ContentVersion{}, err
	}
	return ContentVersion{
		ID: p.ID, TenantID: p.TenantID, SectionID: p.SectionID, VersionNo: p.VersionNo, ObjectKey: p.ObjectKey, ContentHash: p.ContentHash,
		AuthorID: p.AuthorID, GenerationID: p.GenerationID, GenerationSectionVersion: p.GenerationSectionVersion, KTIVersionID: p.KTIVersionID,
		CausedByCommentID: p.CausedByCommentID, FileName: p.FileName, MediaType: p.MediaType, SizeBytes: p.SizeBytes, CitedDocumentVersions: p.Cited,
		CreatedAt: p.CreatedAt,
	}, nil
}

type reviewedPayload struct {
	ID               uuid.UUID `json:"id"`
	TenantID         uuid.UUID `json:"tenant_id"`
	SectionID        uuid.UUID `json:"section_id"`
	ContentVersionID uuid.UUID `json:"content_version_id"`
	Tier             Tier      `json:"tier"`
	Approved         bool      `json:"approved"`
	ActorID          uuid.UUID `json:"actor_subject_id"`
	ReturnTarget     *string   `json:"return_target_node_key"`
	CreatedAt        time.Time `json:"created_at"`
	// An entry without the key keeps none.
	Waiver *uuid.UUID `json:"two_person_rule_waiver_id"`
}

// OutcomeOf is the review outcome a ReviewRecorded payload records.
func OutcomeOf(payload json.RawMessage) (ReviewOutcome, error) {
	var p reviewedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return ReviewOutcome{}, err
	}
	return ReviewOutcome{
		ID: p.ID, TenantID: p.TenantID, SectionID: p.SectionID, ContentVersionID: p.ContentVersionID, Tier: p.Tier, Approved: p.Approved,
		ActorID: p.ActorID, ReturnTargetNodeKey: p.ReturnTarget, CreatedAt: p.CreatedAt, TwoPersonRuleWaiverID: p.Waiver,
	}, nil
}

// SameContent compares a live content version with the one its entry records, to the microsecond the database keeps.
func SameContent(a, b ContentVersion) bool {
	return a.ID == b.ID && a.SectionID == b.SectionID && a.VersionNo == b.VersionNo && a.ObjectKey == b.ObjectKey &&
		a.ContentHash == b.ContentHash && a.AuthorID == b.AuthorID && eq(a.GenerationID, b.GenerationID) &&
		eq(a.GenerationSectionVersion, b.GenerationSectionVersion) && eq(a.KTIVersionID, b.KTIVersionID) &&
		eq(a.CausedByCommentID, b.CausedByCommentID) && eq(a.FileName, b.FileName) && eq(a.MediaType, b.MediaType) && eq(a.SizeBytes, b.SizeBytes) &&
		slices.Equal(a.CitedDocumentVersions, b.CitedDocumentVersions) && sameTime(a.CreatedAt, b.CreatedAt)
}

// SameOutcome compares a live review outcome with the one its entry records.
func SameOutcome(a, b ReviewOutcome) bool {
	return a.ID == b.ID && a.SectionID == b.SectionID && a.ContentVersionID == b.ContentVersionID && a.Tier == b.Tier &&
		a.Approved == b.Approved && a.ActorID == b.ActorID && eq(a.ReturnTargetNodeKey, b.ReturnTargetNodeKey) &&
		eq(a.TwoPersonRuleWaiverID, b.TwoPersonRuleWaiverID) && sameTime(a.CreatedAt, b.CreatedAt)
}

func eq[T comparable](a, b *T) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func sameTime(a, b time.Time) bool {
	return a.Truncate(time.Microsecond).Equal(b.Truncate(time.Microsecond))
}
