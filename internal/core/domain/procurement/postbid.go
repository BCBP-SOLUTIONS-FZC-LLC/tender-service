package procurement

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

type PostBidKind string

const (
	PostBidGrading    PostBidKind = "grading"
	PostBidQuery      PostBidKind = "query"
	PostBidAnswer     PostBidKind = "answer"
	PostBidMeeting    PostBidKind = "meeting"
	PostBidConcession PostBidKind = "concession"
	// PostBidCondition records the condition a favourable conditional award leaves open (LLD §2.13.6 item 10).
	PostBidCondition PostBidKind = "condition"
)

const (
	// TablePostBidItem is the table name that is the context of an item's encrypted text (LLD §7.5.9 step 5).
	TablePostBidItem = "post_bid_item"
	// EntryPostBidItemRecorded is the evidence entry of a recorded or edited item (LLD §7.5.9 steps 6 and 7).
	EntryPostBidItemRecorded = "PostBidItemRecorded"
	// PostBidTextMax is the longest item text, in characters.
	PostBidTextMax = 20000
)

func (k PostBidKind) Valid() bool {
	switch k {
	case PostBidGrading, PostBidQuery, PostBidAnswer, PostBidMeeting, PostBidConcession, PostBidCondition:
		return true
	}
	return false
}

// PostBidItem is one entry of the post-bid register (§2.14). Text is the decrypted text; Protected is its ciphertext.
type PostBidItem struct {
	ID            uuid.UUID
	TenantID      uuid.UUID
	TenderID      uuid.UUID
	Kind          PostBidKind
	ParentItemID  *uuid.UUID
	SubmissionID  *uuid.UUID
	OccurredOn    *string
	RecordedBy    uuid.UUID
	RecordedAt    time.Time
	Text          string
	Protected     string
	RecordVersion int64
	UpdatedAt     time.Time
}

// NewPostBidItem is a creation request (§5.2.5.2.2).
type NewPostBidItem struct {
	Kind         PostBidKind
	Text         string
	ParentItemID *uuid.UUID
	SubmissionID *uuid.UUID
	OccurredOn   *string
}

// PostBidPatch names the fields an edit replaces (§5.2.5.2.4).
type PostBidPatch struct {
	Text         *string
	ParentItemID *uuid.UUID
	SubmissionID *uuid.UUID
	OccurredOn   *string
}

// Shape returns the field errors of an item whose references do not fit its kind (§7.5.9 step 3).
func (i PostBidItem) Shape() []errcode.FieldError {
	var bad []errcode.FieldError
	if i.Kind == PostBidAnswer && i.ParentItemID == nil {
		bad = append(bad, errcode.FieldError{Field: "parent_item_id", Message: "is required for an answer"})
	}
	if i.Kind == PostBidConcession && i.SubmissionID == nil {
		bad = append(bad, errcode.FieldError{Field: "submission_id", Message: "is required for a concession"})
	}
	switch {
	case i.Kind == PostBidMeeting && i.OccurredOn == nil:
		bad = append(bad, errcode.FieldError{Field: "occurred_on", Message: "is required for a meeting"})
	case i.Kind != PostBidMeeting && i.OccurredOn != nil:
		bad = append(bad, errcode.FieldError{Field: "occurred_on", Message: "is for a meeting only"})
	case i.OccurredOn != nil:
		if _, err := time.Parse(time.DateOnly, *i.OccurredOn); err != nil {
			bad = append(bad, errcode.FieldError{Field: "occurred_on", Message: "is not a date"})
		}
	}
	return bad
}

// Apply returns the item with the patch laid over it.
func (i PostBidItem) Apply(p PostBidPatch) PostBidItem {
	if p.Text != nil {
		i.Text = *p.Text
	}
	if p.ParentItemID != nil {
		i.ParentItemID = p.ParentItemID
	}
	if p.SubmissionID != nil {
		i.SubmissionID = p.SubmissionID
	}
	if p.OccurredOn != nil {
		i.OccurredOn = p.OccurredOn
	}
	return i
}

// Changed reports whether the patch alters the item.
func (i PostBidItem) Changed(p PostBidPatch) bool {
	n := i.Apply(p)
	return n.Text != i.Text || !sameID(n.ParentItemID, i.ParentItemID) || !sameID(n.SubmissionID, i.SubmissionID) ||
		!sameDate(n.OccurredOn, i.OccurredOn)
}

func sameID(a, b *uuid.UUID) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func sameDate(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// RecordedFacts are the facts of PostBidItemRecorded (§7.5.9 steps 6 and 7).
func RecordedFacts(itemID uuid.UUID, kind PostBidKind, textHash string) map[string]any {
	return map[string]any{"item_id": itemID, "kind": string(kind), "text_hash": textHash}
}

func init() {
	evidence.RegisterShape(EntryPostBidItemRecorded, "item_id", "kind", "text_hash")
}
