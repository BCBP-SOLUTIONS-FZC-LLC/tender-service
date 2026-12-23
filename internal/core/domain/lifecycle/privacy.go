package lifecycle

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// Evidence entries and events of the privacy requests (§19.4, §19.5).
const (
	EntryErasureRequested       = "ErasureRequested"
	EntryErasureApplied         = "ErasureApplied"
	EntrySubjectAccessRequested = "SubjectAccessRequested"
	EntrySubjectAccessCompleted = "SubjectAccessCompleted"

	EventErasureRequested = "TenderErasureRequested"
	EventErasureApplied   = "TenderErasureApplied"
)

const (
	PrivacyKindErasure       = "erasure"
	PrivacyKindSubjectAccess = "subject_access"

	PrivacyPending   = "pending"
	PrivacyCompleted = "completed"
	PrivacyExpired   = "expired"

	SubjectUser            = "user"
	SubjectContact         = "contact"
	SubjectDocumentVersion = "document_version"

	OwnerTenderPartner  = "tender_partner"
	OwnerHandoverSender = "handover_sender"

	BasisDataSubject      = "data_subject_request"
	BasisLegalInstruction = "legal_instruction"

	// ReferenceMax bounds the external ticket reference of a request (§3.9).
	ReferenceMax = 100
)

func init() {
	evidence.RegisterShape(EntryErasureRequested, "request_id", "subject_kind", "subject_id", "owner_kind", "owner_id", "tender_id",
		"basis", "reference", "requested_by", "auth_time")
	evidence.RegisterShape(EntryErasureApplied, "request_id", "subject_kind", "counts")
	evidence.RegisterShape(EntrySubjectAccessRequested, "request_id", "subject_id", "reference", "requested_by", "auth_time")
	evidence.RegisterShape(EntrySubjectAccessCompleted, "request_id", "subject_id", "export_expires_at", "export_sha256")
}

// PrivacyRequest is one erasure or subject access request of the tenant (§3.9).
type PrivacyRequest struct {
	ID                    uuid.UUID
	TenantID              uuid.UUID
	Kind                  string
	State                 string
	SubjectKind           string
	SubjectUserID         *uuid.UUID
	ContactOwnerKind      *string
	ContactOwnerID        *uuid.UUID
	ContactEntryID        *uuid.UUID
	TenderID              *uuid.UUID
	DocumentVersionID     *uuid.UUID
	LegalDeterminationRef *string
	Basis                 *string
	Reference             string
	RequestedBy           uuid.UUID
	RowCounts             map[string]int64
	ExportObjectKey       *string
	// ExportPlainSize and ExportPlainHash are the size and SHA-256 of the export document before it is encrypted, which the
	// download checks the decrypted bytes against (§7.2.19).
	ExportPlainSize *int64
	ExportPlainHash *string
	ExportExpiresAt *time.Time
	CompletedAt     *time.Time
	CreatedAt       time.Time
}

// SubjectID is the id the request's subject is known by in an entry or an event: the user, the contact entry or the
// document version.
func (r PrivacyRequest) SubjectID() uuid.UUID {
	switch {
	case r.SubjectUserID != nil:
		return *r.SubjectUserID
	case r.ContactEntryID != nil:
		return *r.ContactEntryID
	case r.DocumentVersionID != nil:
		return *r.DocumentVersionID
	}
	return uuid.Nil
}

// ExportObjectKeyOf is the key of a subject access export, derived from the request id so that a repeat overwrites the
// same object (§19.5 step 8, §15.2).
func ExportObjectKeyOf(tenantID, requestID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/privacy/" + requestID.String() + "/export.json"
}

// ErasureInput is the body of an erasure request (§5.2.1.13.1). A field the subject kind does not use stays nil.
type ErasureInput struct {
	SubjectKind           string
	UserID                *uuid.UUID
	OwnerKind             *string
	OwnerID               *uuid.UUID
	EntryID               *uuid.UUID
	TenderID              *uuid.UUID
	DocumentVersionID     *uuid.UUID
	LegalDeterminationRef *string
	Basis                 string
	Reference             string
}

// Check refuses a body whose fields do not fit its subject kind, naming each field (§19.4).
func (in ErasureInput) Check() error {
	var bad []errcode.FieldError
	add := func(field, msg string) { bad = append(bad, errcode.FieldError{Field: field, Message: msg}) }
	need := func(field string, present bool) {
		if !present {
			add(field, "is required for this subject kind")
		}
	}
	forbid := func(field string, present bool) {
		if present {
			add(field, "is not used by this subject kind")
		}
	}
	if in.Basis != BasisDataSubject && in.Basis != BasisLegalInstruction {
		add("basis", "is not data_subject_request or legal_instruction")
	}
	if msg := referenceProblem(in.Reference); msg != "" {
		add("reference", msg)
	}
	user := in.UserID != nil
	switch in.SubjectKind {
	case SubjectUser:
		need("user_id", user)
		forbid("owner_kind", in.OwnerKind != nil)
		forbid("owner_id", in.OwnerID != nil)
		forbid("entry_id", in.EntryID != nil)
		forbid("tender_id", in.TenderID != nil)
		forbid("document_version_id", in.DocumentVersionID != nil)
		forbid("legal_determination_ref", in.LegalDeterminationRef != nil)
	case SubjectContact:
		forbid("user_id", user)
		if in.OwnerKind == nil || (*in.OwnerKind != OwnerTenderPartner && *in.OwnerKind != OwnerHandoverSender) {
			add("owner_kind", "is not tender_partner or handover_sender")
		}
		need("owner_id", in.OwnerID != nil)
		need("entry_id", in.EntryID != nil)
		forbid("tender_id", in.TenderID != nil)
		forbid("document_version_id", in.DocumentVersionID != nil)
		forbid("legal_determination_ref", in.LegalDeterminationRef != nil)
	case SubjectDocumentVersion:
		forbid("user_id", user)
		forbid("owner_kind", in.OwnerKind != nil)
		forbid("owner_id", in.OwnerID != nil)
		forbid("entry_id", in.EntryID != nil)
		need("tender_id", in.TenderID != nil)
		need("document_version_id", in.DocumentVersionID != nil)
		if in.LegalDeterminationRef == nil {
			need("legal_determination_ref", false)
		} else if msg := referenceProblem(*in.LegalDeterminationRef); msg != "" {
			add("legal_determination_ref", msg)
		}
	default:
		add("subject_kind", "is not user, contact or document_version")
	}
	if len(bad) > 0 {
		return errcode.New(errcode.ValidationFailed, "").WithFields(bad...)
	}
	return nil
}

func referenceProblem(s string) string {
	switch {
	case strings.TrimSpace(s) == "":
		return "is required"
	case utf8.RuneCountInString(s) > ReferenceMax:
		return "is longer than 100 characters"
	}
	return ""
}

// SubjectAccessInput is the body of a subject access request (§5.2.1.13.3).
type SubjectAccessInput struct {
	UserID    uuid.UUID
	Reference string
}

func (in SubjectAccessInput) Check() error {
	var bad []errcode.FieldError
	if in.UserID == uuid.Nil {
		bad = append(bad, errcode.FieldError{Field: "user_id", Message: "is required"})
	}
	if msg := referenceProblem(in.Reference); msg != "" {
		bad = append(bad, errcode.FieldError{Field: "reference", Message: msg})
	}
	if len(bad) > 0 {
		return errcode.New(errcode.ValidationFailed, "").WithFields(bad...)
	}
	return nil
}

// ErasureRequestedFacts is the ErasureRequested entry (§19.4 step 1). authTime is the x-auth-time header as received.
func ErasureRequestedFacts(r PrivacyRequest, authTime string) map[string]any {
	p := map[string]any{
		"request_id": r.ID, "subject_kind": r.SubjectKind, "subject_id": r.SubjectID(), "basis": *r.Basis, "reference": r.Reference,
		"requested_by": r.RequestedBy, "auth_time": authTime,
	}
	if r.ContactOwnerKind != nil {
		p["owner_kind"], p["owner_id"] = *r.ContactOwnerKind, *r.ContactOwnerID
	}
	if r.TenderID != nil {
		p["tender_id"] = *r.TenderID
	}
	return p
}

// ErasureRequestedEvent is the TenderErasureRequested payload (§6.2.1.29). It carries what a restore needs to file the
// request again with its original id.
func ErasureRequestedEvent(r PrivacyRequest) map[string]any {
	p := map[string]any{
		"request_id": r.ID, "subject_kind": r.SubjectKind, "subject_id": r.SubjectID(), "reference": r.Reference,
		"requested_by_subject_id": r.RequestedBy, "basis": *r.Basis, "requested_at": r.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	if r.ContactOwnerKind != nil {
		p["owner_kind"], p["owner_id"], p["entry_id"] = *r.ContactOwnerKind, *r.ContactOwnerID, *r.ContactEntryID
	}
	if r.TenderID != nil {
		p["tender_id"] = *r.TenderID
	}
	if r.LegalDeterminationRef != nil {
		p["legal_determination_ref"] = *r.LegalDeterminationRef
	}
	return p
}

// ParseErasureRequested rebuilds the pending request an ErasureRequestedEvent payload describes, with its original id and
// requester. An incomplete payload, or one whose basis or subject kind is unknown, answers an error that names the
// fields and carries none of their values (§20.6 row Erasures and departures).
func ParseErasureRequested(tenantID uuid.UUID, payload []byte) (PrivacyRequest, error) {
	var p struct {
		RequestID             *uuid.UUID `json:"request_id"`
		SubjectKind           string     `json:"subject_kind"`
		SubjectID             *uuid.UUID `json:"subject_id"`
		OwnerKind             *string    `json:"owner_kind"`
		OwnerID               *uuid.UUID `json:"owner_id"`
		EntryID               *uuid.UUID `json:"entry_id"`
		TenderID              *uuid.UUID `json:"tender_id"`
		LegalDeterminationRef *string    `json:"legal_determination_ref"`
		Reference             string     `json:"reference"`
		Basis                 string     `json:"basis"`
		RequestedBy           *uuid.UUID `json:"requested_by_subject_id"`
		RequestedAt           string     `json:"requested_at"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return PrivacyRequest{}, errors.New("the payload is not an erasure request event")
	}
	in := ErasureInput{SubjectKind: p.SubjectKind, Basis: p.Basis, Reference: p.Reference}
	switch p.SubjectKind {
	case SubjectUser:
		in.UserID = p.SubjectID
	case SubjectContact:
		in.OwnerKind, in.OwnerID, in.EntryID = p.OwnerKind, p.OwnerID, p.EntryID
	case SubjectDocumentVersion:
		in.TenderID, in.DocumentVersionID, in.LegalDeterminationRef = p.TenderID, p.SubjectID, p.LegalDeterminationRef
	}
	var problems []string
	if p.RequestID == nil {
		problems = append(problems, "request_id: is required")
	}
	if p.RequestedBy == nil {
		problems = append(problems, "requested_by_subject_id: is required")
	}
	if err := in.Check(); err != nil {
		if e, ok := errcode.As(err); ok {
			for _, f := range e.Fields {
				problems = append(problems, f.Field+": "+f.Message)
			}
		}
	}
	if len(problems) > 0 {
		return PrivacyRequest{}, errors.New(strings.Join(problems, "; "))
	}
	r := PrivacyRequest{
		ID: *p.RequestID, TenantID: tenantID, Kind: PrivacyKindErasure, State: PrivacyPending, SubjectKind: in.SubjectKind,
		SubjectUserID: in.UserID, ContactOwnerKind: in.OwnerKind, ContactOwnerID: in.OwnerID, ContactEntryID: in.EntryID,
		TenderID: in.TenderID, DocumentVersionID: in.DocumentVersionID, LegalDeterminationRef: in.LegalDeterminationRef,
		Basis: &in.Basis, Reference: in.Reference, RequestedBy: *p.RequestedBy,
	}
	if at, err := time.Parse(time.RFC3339Nano, p.RequestedAt); err == nil {
		r.CreatedAt = at.UTC()
	}
	return r, nil
}

// SubjectAccessRequestedFacts is the SubjectAccessRequested entry (§19.5 step 1).
func SubjectAccessRequestedFacts(r PrivacyRequest, authTime string) map[string]any {
	return map[string]any{
		"request_id": r.ID, "subject_id": r.SubjectID(), "reference": r.Reference, "requested_by": r.RequestedBy, "auth_time": authTime,
	}
}

func counts(in map[string]int64) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ErasureAppliedFacts is the ErasureApplied entry: the request and the rows changed per table (§19.4 step 7).
func ErasureAppliedFacts(r PrivacyRequest, rows map[string]int64) map[string]any {
	return map[string]any{"request_id": r.ID, "subject_kind": r.SubjectKind, "counts": counts(rows)}
}

// ErasureAppliedEvent is the TenderErasureApplied payload (§6.2.1.18).
func ErasureAppliedEvent(r PrivacyRequest, rows map[string]int64) map[string]any {
	p := map[string]any{"request_id": r.ID, "subject_kind": r.SubjectKind, "subject_id": r.SubjectID(), "counts": counts(rows)}
	if r.ContactOwnerKind != nil {
		p["owner_kind"], p["owner_id"] = *r.ContactOwnerKind, *r.ContactOwnerID
	}
	return p
}

// SubjectAccessCompletedFacts is the SubjectAccessCompleted entry (§19.5 step 8).
func SubjectAccessCompletedFacts(r PrivacyRequest, expires time.Time, exportSHA256 string) map[string]any {
	return map[string]any{
		"request_id": r.ID, "subject_id": r.SubjectID(), "export_expires_at": expires.UTC().Format(evidence.OccurredAtLayout),
		"export_sha256": exportSHA256,
	}
}

// Tombstone is the plain object an erasure encrypts in place of a person's text (§19.3 item 1).
func Tombstone(at time.Time, requestID uuid.UUID) []byte {
	b, _ := json.Marshal(map[string]any{"erased_at": at.UTC().Format(time.RFC3339Nano), "erasure_request_id": requestID})
	return b
}

// IsTombstone reports whether a decrypted protected value is an erasure tombstone, so an erasure skips it.
func IsTombstone(plain []byte) bool {
	var f struct {
		ErasedAt  *string    `json:"erased_at"`
		RequestID *uuid.UUID `json:"erasure_request_id"`
	}
	return json.Unmarshal(plain, &f) == nil && f.ErasedAt != nil && f.RequestID != nil
}

// Redacted is the marker that replaces the text of a decision or a counterparty response, which the database lets only
// the retention purge role write (§7.4.3 step 2).
const Redacted = "redacted"

// Protected tables an erasure of a person tombstones, by their author column (§19.4 step 3).
const (
	TableComment       = "comment"
	TableClarification = "clarification_item"
	TableGap           = "gap"
	TablePostBidItem   = "post_bid_item"
	TableWaiver        = "two_person_rule_waiver"
	TableEntryText     = "evidence_entry_text"
	TableDecision      = "decision_record"
	TableResponse      = "counterparty_response"
	TableDraft         = "section_draft"
	TablePreference    = "drafting_preference"
	TableCompliance    = "compliance_item"
)

// ErasureTables lists the tables an erasure of a user reaches by encrypted tombstone, in the order the job takes them.
var ErasureTables = []string{TableComment, TableGap, TablePostBidItem, TableWaiver, TableEntryText, TableClarification, TableCompliance}

// RedactedTables lists the tables whose text an erasure of a user replaces with the Redacted marker.
var RedactedTables = []string{TableDecision, TableResponse}

// AuthoredRow is one protected value a person authored, with the Tender it belongs to when it has one.
type AuthoredRow struct {
	ID        uuid.UUID
	TenderID  *uuid.UUID
	Protected string
}

// RowChange replaces the stored ciphertext Old of a row with New.
type RowChange struct {
	ID  uuid.UUID
	Old string
	New string
}
