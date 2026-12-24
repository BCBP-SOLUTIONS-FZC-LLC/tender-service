package sealing

import (
	"errors"
	"math/big"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// ErrAlreadySuperseded is a second response that supersedes the same response (§7.4.19 step 4).
var ErrAlreadySuperseded = errors.New("sealing: the response is already superseded")

type ResponseKind string

const (
	ResponseEOIReply                ResponseKind = "eoi_reply"
	ResponseQualificationResult     ResponseKind = "qualification_result"
	ResponseClientVerdict           ResponseKind = "client_verdict"
	ResponseAward                   ResponseKind = "award"
	ResponseValidityExtensionReq    ResponseKind = "validity_extension_request"
	ResponseRevisedOfferRequestKind ResponseKind = "revised_offer_request"
)

// ResponseKinds are the kinds of §2.13.
var ResponseKinds = []ResponseKind{ResponseEOIReply, ResponseQualificationResult, ResponseClientVerdict, ResponseAward,
	ResponseValidityExtensionReq, ResponseRevisedOfferRequestKind}

// AwardConditional is the award kind that leaves the Tender Submitted (§2.13.6 item 10).
const AwardConditional = "conditional_award"

var AwardKinds = []string{"letter_of_intent", AwardConditional, "letter_of_award"}

// The outside answer to the workflow after a response (§7.4.18 steps 13 and 14).
const (
	CompletionCompleted = "completed"
	CompletionNone      = "none"
	CompletionFailed    = "failed"
)

// TableResponse is the protected table of the counterparty's stated reason and the recorder's notes (§3.10).
const TableResponse = "counterparty_response"

// Evidence entry and event of a response (§6.2.4.4).
const (
	EntryResponseRecorded = "CounterpartyResponseRecorded"
	EventResponseReceived = "TenderSubmissionResponseReceived"
)

func init() {
	evidence.RegisterShape(EntryResponseRecorded, "response_id", "kind", "favourable", "award_kind", "supersedes_response_id", "text_hash")
}

var reasonToken = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

var moneyAmount = regexp.MustCompile(`^-?[0-9]{1,16}(\.[0-9]{1,2})?$`)

// IsMoney reports whether s follows the spec's Money pattern: a decimal amount with at most two decimals.
func IsMoney(s string) bool { return moneyAmount.MatchString(s) }

const (
	maxCompetitors     = 50
	maxCompetitorName  = 200
	maxReasonCategory  = 64
	responseTextRunes  = 5000
	responseDateLayout = "2006-01-02"
)

type Competitor struct {
	Name     string  `json:"name"`
	Price    *string `json:"price,omitempty"`
	Currency *string `json:"currency,omitempty"`
	Rank     *int    `json:"rank,omitempty"`
}

// Response is a counterparty response (§2.13). The stated reason and the notes are in Protected.
type Response struct {
	ID                  uuid.UUID
	TenantID            uuid.UUID
	TenderID            uuid.UUID
	Kind                ResponseKind
	SubmissionID        *uuid.UUID
	DocumentVersionID   *uuid.UUID
	ReceivedAt          time.Time
	RecordedBy          uuid.UUID
	Favourable          *bool
	AwardKind           *string
	AwardedOn           *string
	ContractValue       *string
	Currency            *string
	ReasonCategory      *string
	Competitors         []Competitor
	RequestedValidUntil *string
	SupersedesID        *uuid.UUID
	WorkflowCompletion  *string
	Protected           *string
	Superseded          bool
	CreatedAt           time.Time
}

// ResponseText is what a response encrypts: the counterparty's stated reason and the recorder's notes.
type ResponseText struct {
	CounterpartyReason *string `json:"counterparty_reason,omitempty"`
	Notes              *string `json:"notes,omitempty"`
}

func (t ResponseText) Empty() bool { return t.CounterpartyReason == nil && t.Notes == nil }

// ResponseFilter narrows a Tender's response list; After is the last response of the previous page.
type ResponseFilter struct {
	Kind              *ResponseKind
	IncludeSuperseded bool
	After             *Response
	Limit             int
}

var responseStates = map[ResponseKind][]lifecycle.State{
	ResponseEOIReply:            {lifecycle.StateAssessing},
	ResponseQualificationResult: {lifecycle.StateAssessing},
	ResponseClientVerdict: {lifecycle.StateAssessing, lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon,
		lifecycle.StateContracted},
	ResponseAward:                   {lifecycle.StateSubmitted, lifecycle.StateWon},
	ResponseValidityExtensionReq:    {lifecycle.StateSubmitted},
	ResponseRevisedOfferRequestKind: {lifecycle.StateSubmitted},
}

// ResponseAllowedIn reports whether a response of the kind may be recorded on a Tender in the state; an unfavourable
// award on a Tender in Won is refused (§7.4.18 step 3).
func ResponseAllowedIn(kind ResponseKind, favourable *bool, state lifecycle.State) bool {
	if kind == ResponseAward && state == lifecycle.StateWon && favourable != nil && !*favourable {
		return false
	}
	return slices.Contains(responseStates[kind], state)
}

// ResponseFields are the fields of a response that the kind constrains (§7.4.18 step 2).
type ResponseFields struct {
	Kind                ResponseKind
	Favourable          *bool
	AwardKind           *string
	AwardedOn           *string
	ContractValue       *string
	Currency            *string
	RequestedValidUntil *string
	Competitors         []Competitor
}

// Validate checks the fields against the kind; offerValidUntil is the Tender's offer validity end, when it has one.
func (f ResponseFields) Validate(offerValidUntil *time.Time) error {
	invalid := func(msg string) error { return errcode.New(errcode.ResponseFieldsInvalid, msg) }
	graded := f.Kind == ResponseQualificationResult || f.Kind == ResponseAward
	if (f.Favourable != nil) != graded {
		return invalid("favourable is for qualification_result and award only")
	}
	if (f.AwardedOn != nil) != (f.Kind == ResponseAward) {
		return invalid("awarded_on is for award only")
	}
	favourableAward := f.Kind == ResponseAward && f.Favourable != nil && *f.Favourable
	if (f.AwardKind != nil) != favourableAward {
		return invalid("award_kind is for a favourable award only")
	}
	if (f.ContractValue != nil) != (f.Currency != nil) || (f.ContractValue != nil && !favourableAward) {
		return invalid("contract_value and currency are set together, for a favourable award only")
	}
	if f.AwardKind != nil && !slices.Contains(AwardKinds, *f.AwardKind) {
		return invalid("award_kind is not an award kind")
	}
	if (f.RequestedValidUntil != nil) != (f.Kind == ResponseValidityExtensionReq) {
		return invalid("requested_valid_until is for validity_extension_request only")
	}
	if f.RequestedValidUntil != nil && offerValidUntil != nil {
		day, err := time.Parse(responseDateLayout, *f.RequestedValidUntil)
		if err != nil || !endOfDay(day).After(*offerValidUntil) {
			return invalid("requested_valid_until is not after the offer validity end")
		}
	}
	if f.ContractValue != nil {
		if v, ok := new(big.Rat).SetString(*f.ContractValue); !ok || v.Sign() < 0 {
			return invalid("contract_value is not an amount")
		}
	}
	return CheckCompetitors(f.Competitors)
}

// CheckCompetitors limits the list to 50 entries with a name of at most 200 characters (§7.4.18 step 5).
func CheckCompetitors(list []Competitor) error {
	if len(list) > maxCompetitors {
		return errcode.New(errcode.ResponseFieldsInvalid, "competitors has more than 50 entries")
	}
	for _, c := range list {
		if c.Name == "" || utf8.RuneCountInString(c.Name) > maxCompetitorName {
			return errcode.New(errcode.ResponseFieldsInvalid, "a competitor name is 1 to 200 characters")
		}
	}
	return nil
}

func endOfDay(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 23, 59, 59, 0, time.UTC)
}

// CheckReasonCategory is the snake-case token check of a reason category (§7.4.18).
func CheckReasonCategory(category *string) error {
	if category == nil {
		return nil
	}
	if !reasonToken.MatchString(*category) || len(*category) > maxReasonCategory {
		return errcode.New(errcode.ReasonCategoryInvalid, "")
	}
	return nil
}

// CheckResponseText limits the two texts to 5000 characters each.
func CheckResponseText(t ResponseText) error {
	for field, s := range map[string]*string{"counterparty_reason": t.CounterpartyReason, "notes": t.Notes} {
		if s != nil && utf8.RuneCountInString(*s) > responseTextRunes {
			return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: field, Message: "is at most 5000 characters"})
		}
	}
	return nil
}
