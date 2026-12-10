package documents

import (
	"encoding/json"
	"reflect"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// KeyTable is the protected table of Key Tender Information versions.
const KeyTable = "kti_version"

const ReturnablesGroup = "returnables"

const (
	OutcomeFound            = "found"
	OutcomeNotApplicable    = "not_applicable"
	OutcomeNoSupport        = "no_supporting_evidence"
	ProvenanceDocument      = "document"
	ProvenancePerson        = "person"
	Unverified              = "unverified"
	Verified                = "verified"
	Disputed                = "disputed"
	ReturnableSupplied      = "supplied"
	ReturnableNotApplicable = "not_applicable"
	ReturnableOutstanding   = "outstanding"
)

// Changes a person makes to a field (§7.2.16 step 5).
const (
	ChangeConfirm       = "confirm"
	ChangeDispute       = "dispute"
	ChangeChooseExtract = "choose_extract"
	ChangeCorrect       = "correct_interpretation"
	ChangeSupply        = "supply_value"
)

// KeyVersion is one row of kti_version; the fields live in its protected object.
type KeyVersion struct {
	ID                      uuid.UUID
	TenantID                uuid.UUID
	TenderID                uuid.UUID
	VersionNo               int
	SourceDocumentVersionID *uuid.UUID
	ExtractionRef           *string
	ProfileVersion          string
	Protected               string
	RecordVersion           int64
	CreatedAt               time.Time
}

// KeyInformation is the decrypted object of a version (§2.8).
type KeyInformation struct {
	EvidenceGrade string     `json:"evidence_grade,omitempty"`
	Fields        []KeyField `json:"fields"`
}

type Extract struct {
	ID                string     `json:"extract_id"`
	Text              string     `json:"text"`
	DocumentVersionID *uuid.UUID `json:"document_version_id,omitempty"`
	Path              *string    `json:"path,omitempty"`
	Page              *int       `json:"page,omitempty"`
	Preview           *string    `json:"preview,omitempty"`
}

type KeyField struct {
	Key                string         `json:"field_key"`
	Group              string         `json:"group"`
	Outcome            string         `json:"outcome"`
	Extracts           []Extract      `json:"extracts"`
	Interpretation     map[string]any `json:"interpretation,omitempty"`
	ChosenExtractID    *string        `json:"chosen_extract_id,omitempty"`
	Provenance         string         `json:"provenance_kind"`
	SuppliedBy         *uuid.UUID     `json:"supplied_by,omitempty"`
	SuppliedAt         *time.Time     `json:"supplied_at,omitempty"`
	Verification       string         `json:"verification"`
	VerifiedBy         *uuid.UUID     `json:"verified_by,omitempty"`
	VerifiedAt         *time.Time     `json:"verified_at,omitempty"`
	ChangedBy          *uuid.UUID     `json:"changed_by,omitempty"`
	ChangedAt          *time.Time     `json:"changed_at,omitempty"`
	ReturnableMark     *string        `json:"returnable_mark,omitempty"`
	ReturnableMarkedBy *uuid.UUID     `json:"returnable_marked_by,omitempty"`
	ReturnableMarkedAt *time.Time     `json:"returnable_marked_at,omitempty"`
	Revision           int            `json:"field_revision"`
}

func ParseKeyInformation(b []byte) (KeyInformation, error) {
	var k KeyInformation
	err := json.Unmarshal(b, &k)
	return k, err
}

func (k KeyInformation) Field(key string) (*KeyField, bool) {
	for i := range k.Fields {
		if k.Fields[i].Key == key {
			return &k.Fields[i], true
		}
	}
	return nil, false
}

// ChangedKeys lists the fields whose extracts or interpretation differ from the previous version (§7.2.15 step 4).
func ChangedKeys(prev, cur KeyInformation) []string {
	out := []string{}
	for _, f := range cur.Fields {
		p, ok := prev.Field(f.Key)
		if !ok || !reflect.DeepEqual(p.Extracts, f.Extracts) || !reflect.DeepEqual(p.Interpretation, f.Interpretation) {
			out = append(out, f.Key)
		}
	}
	return out
}

type FieldChange struct {
	Kind           string
	ExtractID      string
	Interpretation map[string]any
}

// Apply makes a person's change to the field against the move table of §2.8 and raises its revision.
func (f *KeyField) Apply(c FieldChange, by uuid.UUID, at time.Time) error {
	if err := f.apply(c, by, at); err != nil {
		return err
	}
	f.ChangedBy, f.ChangedAt = &by, &at
	f.Revision++
	return nil
}

func (f *KeyField) apply(c FieldChange, by uuid.UUID, at time.Time) error {
	invalid := errcode.New(errcode.KeyFieldMoveInvalid, "")
	switch c.Kind {
	case ChangeConfirm:
		if f.Verification == Verified || f.Interpretation == nil {
			return invalid
		}
		f.Verification, f.VerifiedBy, f.VerifiedAt = Verified, &by, &at
	case ChangeDispute:
		if f.Verification == Disputed {
			return invalid
		}
		f.Verification, f.VerifiedBy, f.VerifiedAt = Disputed, &by, &at
	case ChangeChooseExtract:
		if !f.hasExtract(c.ExtractID) {
			return errcode.New(errcode.KeyExtractNotFound, "")
		}
		id := c.ExtractID
		f.ChosenExtractID = &id
		if c.Interpretation != nil {
			f.Interpretation = c.Interpretation
		}
		if f.Verification == Verified {
			f.Verification = Unverified
		}
	case ChangeCorrect:
		if f.Verification == Verified || f.Outcome == OutcomeNoSupport {
			return invalid
		}
		if len(c.Interpretation) == 0 {
			return errcode.New(errcode.KeyValueInvalid, "")
		}
		f.Interpretation = c.Interpretation
	case ChangeSupply:
		if f.Outcome != OutcomeNoSupport {
			return invalid
		}
		if len(c.Interpretation) == 0 {
			return errcode.New(errcode.KeyValueInvalid, "")
		}
		f.Interpretation, f.Outcome, f.Provenance = c.Interpretation, OutcomeFound, ProvenancePerson
		f.SuppliedBy, f.SuppliedAt, f.Verification = &by, &at, Unverified
	default:
		return invalid
	}
	return nil
}

func (f *KeyField) hasExtract(id string) bool {
	for _, e := range f.Extracts {
		if e.ID == id {
			return true
		}
	}
	return false
}

// Returnable reports whether the field is a required returnable: in the returnables group with outcome found.
func (f *KeyField) Returnable() bool {
	return f.Group == ReturnablesGroup && f.Outcome == OutcomeFound
}

// ReturnableStatus is computed on read (§7.2.17 step 5).
func (f *KeyField) ReturnableStatus() string {
	switch {
	case f.Outcome == OutcomeNotApplicable:
		return ReturnableNotApplicable
	case f.ReturnableMark != nil:
		return *f.ReturnableMark
	}
	return ReturnableOutstanding
}

// Mark moves a returnable's mark by the table of §2.8.1 and raises the field's revision.
func (f *KeyField) Mark(status string, by uuid.UUID, at time.Time) error {
	if !f.Returnable() {
		return errcode.New(errcode.ReturnableNotFound, "")
	}
	switch status {
	case ReturnableSupplied, ReturnableNotApplicable, ReturnableOutstanding:
	default:
		return errcode.New(errcode.KeyFieldMoveInvalid, "")
	}
	if status == f.ReturnableStatus() {
		return errcode.New(errcode.KeyFieldMoveInvalid, "")
	}
	f.ReturnableMark = nil
	if status != ReturnableOutstanding {
		f.ReturnableMark = &status
	}
	f.ReturnableMarkedBy, f.ReturnableMarkedAt = &by, &at
	f.Revision++
	return nil
}

const (
	EntryKeyExtracted   = "KeyInformationExtracted"
	EntryKeyVerified    = "KeyInformationVerified"
	EntryReturnableMark = "ReturnableMarked"
)

func init() {
	evidence.RegisterShape(EntryKeyVerified, "field_key", "kti_version_no", "change", "text_sha256")
	evidence.RegisterShape(EntryReturnableMark, "field_key", "kti_version_no", "status")
}

func VerifiedFacts(field string, versionNo int, change string) map[string]any {
	return map[string]any{"field_key": field, "kti_version_no": versionNo, "change": change}
}

func MarkedFacts(field string, versionNo int, status string) map[string]any {
	return map[string]any{"field_key": field, "kti_version_no": versionNo, "status": status}
}

// Kinds of the dates copied onto the Tender (§2.8, §16.12 fact_keys).
const (
	DateSubmission    = "submission_deadline"
	DateClarification = "clarification_deadline"
	DateOfferValidity = "offer_validity"
)

// KeyDate reads a date field's interpretation: "value" as an RFC 3339 time or a date, or for the
// offer validity a whole number of days, in "value" or "duration_days", counted from the submission deadline.
func KeyDate(kind string, interp map[string]any, submission *time.Time) (time.Time, error) {
	invalid := errcode.New(errcode.KeyValueInvalid, "")
	if s, ok := interp["value"].(string); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC(), nil
		}
		if t, err := time.Parse(time.DateOnly, s); err == nil {
			return t, nil
		}
		return time.Time{}, invalid
	}
	d, ok := interp["value"].(float64)
	if !ok {
		d, ok = interp["duration_days"].(float64)
	}
	if ok && kind == DateOfferValidity && submission != nil && d > 0 && d == float64(int(d)) {
		return submission.AddDate(0, 0, int(d)), nil
	}
	return time.Time{}, invalid
}

func init() {
	evidence.RegisterShape(EntryKeyExtracted, "kti_version_no", "extraction_ref", "profile_version", "source_document_version_id",
		"found_count", "not_applicable_count", "no_supporting_evidence_count")
}

// CarryForward keeps a person's verification, correction, choice, supplied value and returnable mark for
// each field whose extracts are unchanged from the previous version; a field whose extracts changed starts
// unverified (§2.8, §7.2.14 step 3).
func CarryForward(prev, next KeyInformation) KeyInformation {
	for i := range next.Fields {
		f := &next.Fields[i]
		f.Verification, f.Revision = Unverified, 0
		p, ok := prev.Field(f.Key)
		if !ok || !reflect.DeepEqual(p.Extracts, f.Extracts) {
			continue
		}
		f.Verification, f.VerifiedBy, f.VerifiedAt = p.Verification, p.VerifiedBy, p.VerifiedAt
		f.ReturnableMark, f.ReturnableMarkedBy, f.ReturnableMarkedAt = p.ReturnableMark, p.ReturnableMarkedBy, p.ReturnableMarkedAt
		if p.ChangedBy != nil {
			f.Interpretation, f.ChosenExtractID, f.ChangedBy, f.ChangedAt = p.Interpretation, p.ChosenExtractID, p.ChangedBy, p.ChangedAt
		}
		if p.Provenance == ProvenancePerson {
			f.Outcome, f.Provenance, f.SuppliedBy, f.SuppliedAt = p.Outcome, p.Provenance, p.SuppliedBy, p.SuppliedAt
		}
	}
	return next
}

// OutcomeCounts counts the fields by outcome.
func (k KeyInformation) OutcomeCounts() map[string]int {
	out := map[string]int{OutcomeFound: 0, OutcomeNotApplicable: 0, OutcomeNoSupport: 0}
	for _, f := range k.Fields {
		out[f.Outcome]++
	}
	return out
}

// ExtractedFacts is the KeyInformationExtracted payload.
func ExtractedFacts(v KeyVersion, info KeyInformation) map[string]any {
	c := info.OutcomeCounts()
	p := map[string]any{
		"kti_version_no": v.VersionNo, "profile_version": v.ProfileVersion, "found_count": c[OutcomeFound],
		"not_applicable_count": c[OutcomeNotApplicable], "no_supporting_evidence_count": c[OutcomeNoSupport],
	}
	if v.ExtractionRef != nil {
		p["extraction_ref"] = *v.ExtractionRef
	}
	if v.SourceDocumentVersionID != nil {
		p["source_document_version_id"] = *v.SourceDocumentVersionID
	}
	return p
}
