package sealing

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// ErrAlreadyCorrected is a second record that corrects the same Submission record (§7.4.16 step 7).
var ErrAlreadyCorrected = errors.New("sealing: the Submission record is already corrected")

type SubmissionKind string

const (
	SubmissionMainOffer     SubmissionKind = "main_offer"
	SubmissionRevisedOffer  SubmissionKind = "revised_offer"
	SubmissionEOI           SubmissionKind = "expression_of_interest"
	SubmissionPrequal       SubmissionKind = "prequalification"
	SubmissionClarification SubmissionKind = "clarification"
	SubmissionVendorPackage SubmissionKind = "vendor_package"
	SubmissionClientLetter  SubmissionKind = "client_letter"
)

// SubmissionKinds are the kinds of §2.13.
var SubmissionKinds = []SubmissionKind{SubmissionMainOffer, SubmissionRevisedOffer, SubmissionEOI, SubmissionPrequal,
	SubmissionClarification, SubmissionVendorPackage, SubmissionClientLetter}

var Channels = []string{"portal", "physical_delivery", "email"}

// Kinds of a proof of delivery (§2.13.5 item 5).
const (
	ProofPortalReceipt        = "portal_receipt"
	ProofEmailWithReceipt     = "email_with_receipt"
	ProofCourierReceipt       = "courier_receipt"
	ProofSignedStampedReceipt = "signed_stamped_receipt"
)

// ProofKinds are the kinds of a proof of delivery.
var ProofKinds = []string{ProofPortalReceipt, ProofEmailWithReceipt, ProofCourierReceipt, ProofSignedStampedReceipt}

var proofKindsOfChannel = map[string][]string{
	"portal":            {ProofPortalReceipt},
	"email":             {ProofEmailWithReceipt},
	"physical_delivery": {ProofCourierReceipt, ProofSignedStampedReceipt},
}

// Envelopes of a two-envelope submission.
const (
	EnvelopeTechnical  = "technical"
	EnvelopeCommercial = "commercial"
)

// Source of a record: a person, or a completed connector step (§7.4.17).
const (
	SourceManual    = "manual"
	SourceConnector = "connector_step"
)

// Document roles and Key Tender Information a Submission record reads.
const (
	RoleProofOfDelivery  = "proof_of_delivery"
	RoleCompiledOffer    = "compiled_offer"
	FieldEnvelopes       = "submission_envelopes"
	EnvelopesTwo         = "two"
	TableSubmission      = "submission_record"
	TableArtifact        = "artifact"
	sentAtFuture         = 5 * time.Minute
	maxIncluded          = 200
	maxExternalInputs    = 100
	maxAttachments       = 100
	maxExternalInputName = 200
)

// Evidence entries and events of a Submission record (§7.4.15, §7.4.16, §6.2.4.3).
const (
	EntrySubmissionRecorded  = "SubmissionRecorded"
	EntrySubmissionCorrected = "SubmissionCorrected"
	EventSubmissionIssued    = "TenderSubmissionIssued"
)

func init() {
	evidence.RegisterShape(EntrySubmissionRecorded, "submission_id", "kind", "channel", "sent_at", "sealed_hash", "seal_key_version",
		"envelope", "submission_group_id")
	evidence.RegisterShape(EntrySubmissionCorrected, "corrected_submission_id", "submission_id", "sealed_hash")
}

// Submission is a Submission record (§2.13). Its channel, external inputs, attachments, invitations and Register items
// live only in the sealed object.
type Submission struct {
	ID                     uuid.UUID
	TenantID               uuid.UUID
	TenderID               uuid.UUID
	Kind                   SubmissionKind
	Channel                string
	SentAt                 time.Time
	IssuedBy               uuid.UUID
	Envelope               *string
	GroupID                *uuid.UUID
	RevisesID              *uuid.UUID
	CorrectsID             *uuid.UUID
	PackageID              *uuid.UUID
	AboutDocumentVersionID *uuid.UUID
	ProofDocumentVersionID *uuid.UUID
	ProofKind              *string
	IncludedArtifactIDs    []uuid.UUID
	SubmissionPackageID    *uuid.UUID
	SubmissionPackageHash  *string
	SealedObjectKey        string
	SealedHash             string
	SealKeyVersion         int
	SealVersion            int
	TSAProfile             string
	SealedAt               time.Time
	Source                 string
	Corrected              bool
	CreatedAt              time.Time
}

// SubmissionFilter narrows a Tender's Submission list; After is the last record of the previous page.
type SubmissionFilter struct {
	Kind             *SubmissionKind
	PackageID        *uuid.UUID
	IncludeCorrected bool
	After            *Submission
	Limit            int
}

// EnvelopeRecord is a current main offer record of a two-envelope submission.
type EnvelopeRecord struct {
	ID       uuid.UUID
	Envelope string
	GroupID  uuid.UUID
}

// SealedArtifactRef is a sealed artifact of a Deliverable of the Tender.
type SealedArtifactRef struct {
	ID            uuid.UUID
	DeliverableID uuid.UUID
	SealedHash    string
	SealedAt      time.Time
}

// OfferRecord is a main-offer or revised-offer record that no record corrects.
type OfferRecord struct {
	ID   uuid.UUID
	Kind SubmissionKind
}

// CurrentOffer names the records a revised offer may revise: the latest current revised offer, or else the current
// main-offer records (§7.4.15 step 7). records are oldest sent first.
func CurrentOffer(records []OfferRecord) []uuid.UUID {
	for _, r := range slices.Backward(records) {
		if r.Kind == SubmissionRevisedOffer {
			return []uuid.UUID{r.ID}
		}
	}
	out := make([]uuid.UUID, 0, len(records))
	for _, r := range records {
		out = append(out, r.ID)
	}
	return out
}

// DocumentRef is a document version a record names, with what the sealed record covers.
type DocumentRef struct {
	ID          uuid.UUID
	Role        string
	ContentHash string
}

// ExternalInput is a document the offer rests on that sits outside the Tender Service, named and hashed.
type ExternalInput struct {
	Name string `json:"name"`
	Hash string `json:"hash"`
}

var submissionStates = map[SubmissionKind][]lifecycle.State{
	SubmissionMainOffer:     {lifecycle.StateActive},
	SubmissionRevisedOffer:  {lifecycle.StateActive},
	SubmissionEOI:           {lifecycle.StateAssessing},
	SubmissionPrequal:       {lifecycle.StateAssessing},
	SubmissionClarification: {lifecycle.StateAssessing, lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon},
	// Procurement ends at Contracted, when every open Package is abandoned (§7.5.10).
	SubmissionVendorPackage: {lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon},
}

// SubmissionAllowedIn reports whether a record of the kind may be made on a Tender in the state (§7.4.15 step 3). A
// client letter is allowed in every state but Received.
func SubmissionAllowedIn(kind SubmissionKind, state lifecycle.State) bool {
	if kind == SubmissionClientLetter {
		return state != lifecycle.StateReceived
	}
	return slices.Contains(submissionStates[kind], state)
}

// SubmissionState answers the refusal of the state check: a closed Tender, or a state the kind does not allow.
func SubmissionState(kind SubmissionKind, state lifecycle.State) error {
	switch {
	case SubmissionAllowedIn(kind, state):
		return nil
	case state.Closed():
		return errcode.New(errcode.TenderClosed, "")
	}
	return errcode.New(errcode.SubmissionNotAllowedInState, "")
}

// SubmissionBody is what a record states about itself and what it names (§7.4.15, §7.4.16 step 4).
type SubmissionBody struct {
	Kind                 SubmissionKind
	Channel              string
	SentAt               time.Time
	Envelope             *string
	GroupID              *uuid.UUID
	RevisesID            *uuid.UUID
	PackageID            *uuid.UUID
	SubmissionPackageID  *uuid.UUID
	AboutDocumentVersion *uuid.UUID
	ProofDocumentVersion *uuid.UUID
	ProofKind            *string
	ArtifactIDs          []uuid.UUID
	ExternalInputs       []ExternalInput
	AttachmentVersions   []uuid.UUID
	InvitationIDs        []uuid.UUID
	RegisterItemIDs      []uuid.UUID
}

// CheckReturnables refuses a main or revised offer while the tenant's hard stop is on and a required returnable is
// outstanding (§7.4.15 step 5, §2.13.5 item 6).
func CheckReturnables(kind SubmissionKind, hardStop bool, outstanding int) error {
	if hardStop && outstanding > 0 && kind.IsOffer() {
		return errcode.New(errcode.ReturnablesOutstanding, "")
	}
	return nil
}

// IsOffer reports whether the kind is a main or revised offer, the kinds the returnables hard stop applies to.
func (k SubmissionKind) IsOffer() bool {
	return k == SubmissionMainOffer || k == SubmissionRevisedOffer
}

// CheckSentAt requires a sent time no more than 5 minutes after the server time and no earlier than the Tender's
// received time (§7.4.15 step 4).
func CheckSentAt(sentAt, now, receivedAt time.Time) error {
	if sentAt.After(now.Add(sentAtFuture)) || sentAt.Before(receivedAt) {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "sent_at",
			Message: "is later than 5 minutes from now or earlier than the Tender's received time"})
	}
	return nil
}

// CheckShape limits the lists of a record.
func (b SubmissionBody) CheckShape() error {
	bad := func(field, msg string) error {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: field, Message: msg})
	}
	switch {
	case len(b.ArtifactIDs) > maxIncluded:
		return bad("included_artifact_ids", "has more than 200 entries")
	case len(b.ExternalInputs) > maxExternalInputs:
		return bad("external_inputs", "has more than 100 entries")
	case len(b.AttachmentVersions) > maxAttachments:
		return bad("attachment_document_version_ids", "has more than 100 entries")
	case !slices.Contains(Channels, b.Channel):
		return bad("channel", "is not a channel")
	}
	for _, in := range b.ExternalInputs {
		if in.Name == "" || len([]rune(in.Name)) > maxExternalInputName {
			return bad("external_inputs", "a name is 1 to 200 characters")
		}
	}
	return nil
}

// CheckProof applies the proof checks of §7.4.15 step 5 that need no read: an offer names a proof, a proof names a kind
// that fits the channel, and a kind needs a proof.
func (b SubmissionBody) CheckProof() error {
	offer := b.Kind == SubmissionMainOffer || b.Kind == SubmissionRevisedOffer
	switch {
	case b.ProofDocumentVersion == nil && offer:
		return errcode.New(errcode.ProofOfDeliveryRequired, "")
	case b.ProofDocumentVersion == nil && b.ProofKind != nil:
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "proof_kind",
			Message: "needs a proof_document_version_id"})
	case b.ProofDocumentVersion != nil && (b.ProofKind == nil || !ProofKindFits(b.Channel, *b.ProofKind)):
		return errcode.New(errcode.ProofOfDeliveryRequired, "the proof_kind is missing or does not fit the channel")
	}
	return nil
}

// ProofKindFits reports whether a proof of the kind is one the channel takes (§2.13.5 item 5).
func ProofKindFits(channel, kind string) bool {
	return slices.Contains(proofKindsOfChannel[channel], kind)
}

// CheckEnvelope applies the envelope rules of §7.4.15 step 11. current are the current main offer records of the
// Tender that carry an envelope.
func CheckEnvelope(two bool, kind SubmissionKind, envelope *string, group *uuid.UUID, current []EnvelopeRecord) error {
	invalid := errcode.New(errcode.EnvelopeInvalid, "")
	if (envelope == nil) != (group == nil) {
		return invalid
	}
	carries := envelope != nil
	if kind != SubmissionMainOffer || !two {
		if carries {
			return invalid
		}
		return nil
	}
	if !carries || (*envelope != EnvelopeTechnical && *envelope != EnvelopeCommercial) {
		return invalid
	}
	for _, r := range current {
		if r.GroupID == *group && r.Envelope == *envelope {
			return invalid
		}
	}
	return nil
}

// PairComplete reports whether the group holds both envelopes once the new record is counted: the second envelope moves
// the Tender (§7.4.15 step 16).
func PairComplete(group uuid.UUID, envelope string, current []EnvelopeRecord) bool {
	seen := map[string]bool{envelope: true}
	for _, r := range current {
		if r.GroupID == group {
			seen[r.Envelope] = true
		}
	}
	return seen[EnvelopeTechnical] && seen[EnvelopeCommercial]
}
