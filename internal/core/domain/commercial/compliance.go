// Package commercial holds the records of the Commercial Records module that phase 1 builds: compliance items and the
// tenant's settings (LLD §2.18).
package commercial

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// ErrNotFound is a missing row, or a row that a stale record version no longer matches.
var ErrNotFound = errors.New("commercial record not found")

// TableComplianceItem names the table in the key service's encryption context.
const TableComplianceItem = "compliance_item"

// Statement is the company's answer to a requirement (§2.18.8 step 7).
type Statement string

const (
	StatementComplies  Statement = "complies"
	StatementDeviates  Statement = "deviates"
	StatementClarifies Statement = "clarifies"
)

// Valid reports whether the statement is one of the three.
func (s Statement) Valid() bool {
	return s == StatementComplies || s == StatementDeviates || s == StatementClarifies
}

// Position results and handlings of a contract-review deviation (§2.18.8 step 8).
const (
	ResultWithinAccepted = "within_accepted"
	ResultWithinFallback = "within_fallback"
	ResultBeyond         = "beyond"

	HandlingAccept  = "accept"
	HandlingQualify = "qualify"
	HandlingClarify = "clarify"
)

// ValidResult reports whether s is a position result.
func ValidResult(s string) bool {
	return s == ResultWithinAccepted || s == ResultWithinFallback || s == ResultBeyond
}

// ValidHandling reports whether s is a handling.
func ValidHandling(s string) bool {
	return s == HandlingAccept || s == HandlingQualify || s == HandlingClarify
}

// Evidence entries of a compliance item's withdrawal and return (§2.18.8 step 20).
const (
	EntryWithdrawn = "ComplianceItemWithdrawn"
	EntryRestored  = "ComplianceItemRestored"
)

func init() {
	for _, entry := range []string{EntryWithdrawn, EntryRestored} {
		evidence.RegisterShape(entry, "item_id", "from_contract_review", "statement", "actor_id", "at")
	}
}

// Text is the protected object of an item: the requirement, the company's wording and any qualification (§3.8).
type Text struct {
	Requirement          string  `json:"requirement"`
	CompanyStatement     *string `json:"company_statement,omitempty"`
	QualificationWording *string `json:"qualification_wording,omitempty"`
}

// Item is one item of a Tender's compliance matrix, or one deviation of its contract review (§2.18.8 step 6).
type Item struct {
	ID                  uuid.UUID
	TenantID            uuid.UUID
	TenderID            uuid.UUID
	FromContractReview  bool
	FieldKey            *string
	PackageID           *uuid.UUID
	Statement           Statement
	PositionResult      *string
	Handling            *string
	SectionID           *uuid.UUID
	ClarificationItemID *uuid.UUID
	RecordedBy          uuid.UUID
	WithdrawnAt         *time.Time
	WithdrawnBy         *uuid.UUID
	Protected           string
	Text                Text
	RecordVersion       int64
	UpdatedAt           time.Time
}

// Withdrawn reports whether the item is out of the matrix.
func (i Item) Withdrawn() bool { return i.WithdrawnAt != nil }

// Deviation reports whether the item is a contract-review deviation or states a deviation. Only such an item
// enters the Risk Profile's inputs (§7.6.10 step 10).
func (i Item) Deviation() bool { return i.FromContractReview || i.Statement == StatementDeviates }

// Check names the fields whose combination the item refuses (§7.6.10 steps 3 and 4).
func (i Item) Check() []errcode.FieldError {
	var bad []errcode.FieldError
	if i.PositionResult != nil && !i.FromContractReview {
		bad = append(bad, errcode.FieldError{Field: "position_result", Message: "belongs to a contract-review item"})
	}
	if i.Handling != nil && !i.FromContractReview {
		bad = append(bad, errcode.FieldError{Field: "handling", Message: "belongs to a contract-review item"})
	}
	clarify := i.Handling != nil && *i.Handling == HandlingClarify
	switch {
	case clarify && i.ClarificationItemID == nil:
		bad = append(bad, errcode.FieldError{Field: "clarification_item_id", Message: "is required with the handling clarify"})
	case !clarify && i.ClarificationItemID != nil:
		bad = append(bad, errcode.FieldError{Field: "clarification_item_id", Message: "belongs to the handling clarify"})
	}
	return bad
}

// Field is a value of a request body whose absence and explicit null differ: a null clears the stored value.
type Field[T any] struct {
	Set   bool
	Value *T
}

// UnmarshalJSON marks the field set and keeps a null as an empty value.
func (f *Field[T]) UnmarshalJSON(b []byte) error {
	f.Set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		f.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	f.Value = &v
	return nil
}

// ItemPatch is the body of an update: each field present replaces the stored one (§5.2.6.4.4).
type ItemPatch struct {
	FieldKey             Field[string]    `json:"field_key"`
	PackageID            Field[uuid.UUID] `json:"package_id"`
	Statement            *Statement       `json:"statement"`
	PositionResult       Field[string]    `json:"position_result"`
	Handling             Field[string]    `json:"handling"`
	SectionID            Field[uuid.UUID] `json:"section_id"`
	ClarificationItemID  Field[uuid.UUID] `json:"clarification_item_id"`
	Requirement          *string          `json:"requirement"`
	CompanyStatement     Field[string]    `json:"company_statement"`
	QualificationWording Field[string]    `json:"qualification_wording"`
}

// ChangesText reports whether the patch touches the protected object.
func (p ItemPatch) ChangesText() bool {
	return p.Requirement != nil || p.CompanyStatement.Set || p.QualificationWording.Set
}

// Touches reports whether the patch changes any field of the item.
func (p ItemPatch) Touches() bool {
	return p.ChangesText() || p.FieldKey.Set || p.PackageID.Set || p.Statement != nil || p.PositionResult.Set || p.Handling.Set ||
		p.SectionID.Set || p.ClarificationItemID.Set
}

func pick[T any](f Field[T], old *T) *T {
	if f.Set {
		return f.Value
	}
	return old
}

// Apply returns the item with the patch's columns written over it.
func (p ItemPatch) Apply(i Item) Item {
	i.FieldKey = pick(p.FieldKey, i.FieldKey)
	i.PackageID = pick(p.PackageID, i.PackageID)
	i.PositionResult = pick(p.PositionResult, i.PositionResult)
	i.Handling = pick(p.Handling, i.Handling)
	i.SectionID = pick(p.SectionID, i.SectionID)
	i.ClarificationItemID = pick(p.ClarificationItemID, i.ClarificationItemID)
	if p.Statement != nil {
		i.Statement = *p.Statement
	}
	return i
}

// ApplyText returns the protected object with the patch's text fields written over it.
func (p ItemPatch) ApplyText(t Text) Text {
	if p.Requirement != nil {
		t.Requirement = *p.Requirement
	}
	t.CompanyStatement = pick(p.CompanyStatement, t.CompanyStatement)
	t.QualificationWording = pick(p.QualificationWording, t.QualificationWording)
	return t
}

// ToggleFacts is the payload of a withdrawal or a return: no wording, only identifiers and the enumerated statement.
func ToggleFacts(i Item, actor uuid.UUID, at time.Time) map[string]any {
	return map[string]any{
		"item_id": i.ID, "from_contract_review": i.FromContractReview, "statement": string(i.Statement), "actor_id": actor,
		"at": at.UTC().Format(time.RFC3339Nano),
	}
}
