package lifecycle

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

type HandoverState string

const (
	HandoverHeld      HandoverState = "held"
	HandoverAttached  HandoverState = "attached"
	HandoverNewTender HandoverState = "new_tender"
	HandoverRejected  HandoverState = "rejected"
)

// ErrReopenRefused is the trigger's refusal to reopen a handover (LLD §7.1.18 step 4).
var ErrReopenRefused = errors.New("handover reopening refused")

// Filed is true for a handover whose files belong to a Tender.
func (s HandoverState) Filed() bool { return s == HandoverAttached || s == HandoverNewTender }

const (
	RejectedDeclined = "declined"
	RejectedExpired  = "expired"
)

const (
	SenderPassed  = "passed"
	SenderFailed  = "failed"
	SenderUnknown = "unknown"

	MailNewEnquiry = "new_enquiry"
)

type HoldReason string

const (
	HoldUnreadable    HoldReason = "unreadable"
	HoldMatchesTender HoldReason = "matches_tender"
	HoldSenderCheck   HoldReason = "sender_check_not_passed"
	HoldKind          HoldReason = "kind_not_new_enquiry"
	HoldSenderUnknown HoldReason = "sender_not_known"
)

type LinkState string

const (
	LinkFetched       LinkState = "fetched"
	LinkNeedsDownload LinkState = "needs_download"
	LinkUploaded      LinkState = "uploaded"
	LinkNotNeeded     LinkState = "not_needed"
)

const (
	EntryHandoverReceived   = "HandoverReceived"
	EntryHandoverDecided    = "HandoverDecided"
	EntryHandoverReopened   = "HandoverReopened"
	EntryHandoverLinkMarked = "HandoverLinkMarked"

	EventMailLinksPending = "TenderMailLinksPending"
)

func init() {
	evidence.RegisterShape(EntryHandoverReceived, "handover_id", "state", "tender_id", "matched_tender_id", "hold_reasons",
		"attachment_count", "link_count")
	evidence.RegisterShape(EntryHandoverDecided, "handover_id", "tender_id", "outcome", "reason", "actor_kind", "text_sha256")
	evidence.RegisterShape(EntryHandoverReopened, "handover_id", "tender_id")
	evidence.RegisterShape(EntryHandoverLinkMarked, "handover_id", "tender_id", "link_no", "state", "actor_kind", "document_version_ids")
}

// Handover is one delivered mail message (LLD §2.1.4). Protected holds the encrypted HandoverContent and is nil once
// the purge cleared it.
type Handover struct {
	ID                 uuid.UUID
	TenantID           uuid.UUID
	MessageRef         string
	State              HandoverState
	ReceivedAt         time.Time
	HoldExpiresAt      time.Time
	DecidedAt          *time.Time
	DecidedBy          *uuid.UUID
	RejectionReason    *string
	PurgedAt           *time.Time
	InternetMessageID  *string
	ThreadRefs         []string
	SenderCheck        string
	MailKind           string
	MailKindSource     string
	MailKindConfidence *float64
	Unreadable         bool
	HoldReasons        []HoldReason
	MatchedTenderID    *uuid.UUID
	TenderID           *uuid.UUID
	Protected          *string
	RecordVersion      int64
}

// FileLink is the state of one file link of a handover; LinkNo is its position in the content's links.
type FileLink struct {
	HandoverID uuid.UUID
	LinkNo     int
	State      LinkState
	Reason     *string
}

// MailLinkCount is one handover of a Tender that has file links.
type MailLinkCount struct {
	HandoverID  uuid.UUID
	Outstanding int
}

// Outstanding counts the links that still need a download.
func Outstanding(links []FileLink) int {
	n := 0
	for _, l := range links {
		if l.State == LinkNeedsDownload {
			n++
		}
	}
	return n
}

type LeftOutFile struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type MailLink struct {
	URL  string `json:"url"`
	Text string `json:"text"`
}

// HandoverContent is what is encrypted as one object (LLD §7.1.15 step 11).
type HandoverContent struct {
	Subject       string                 `json:"subject"`
	Sender        *string                `json:"sender,omitempty"`
	Text          string                 `json:"message_text"`
	TextTruncated bool                   `json:"text_truncated"`
	LeftOut       []LeftOutFile          `json:"left_out"`
	LeftOutMore   int                    `json:"left_out_more_count"`
	Links         []MailLink             `json:"links"`
	LinksMore     int                    `json:"links_more_count"`
	MailPaths     map[uuid.UUID][]string `json:"mail_paths"`
}

func (c HandoverContent) Encode() ([]byte, error) { return json.Marshal(c) }

func DecodeHandoverContent(b []byte) (HandoverContent, error) {
	var c HandoverContent
	err := json.Unmarshal(b, &c)
	return c, err
}

// HandoverFacts decide whether a delivery files itself or is held (LLD §7.1.15 steps 10 and 12).
type HandoverFacts struct {
	Unreadable  bool
	Matched     *uuid.UUID
	SenderCheck string
	MailKind    string
	// SenderAsked is true when the client match was asked; SenderKnown when it found exactly one client.
	SenderAsked bool
	SenderKnown bool
}

// AsksSender is true when the Company Records match route is asked about a named sender.
func (f HandoverFacts) AsksSender(named bool) bool {
	return named && f.Matched == nil && f.SenderCheck == SenderPassed && f.MailKind == MailNewEnquiry && !f.Unreadable
}

// HoldReasons is every reason that applies, in the design's order; empty files the mail for its known contact.
func (f HandoverFacts) HoldReasons() []HoldReason {
	var out []HoldReason
	add := func(applies bool, r HoldReason) {
		if applies {
			out = append(out, r)
		}
	}
	add(f.Unreadable, HoldUnreadable)
	add(f.Matched != nil, HoldMatchesTender)
	add(f.SenderCheck != SenderPassed, HoldSenderCheck)
	add(f.MailKind != MailNewEnquiry, HoldKind)
	// A mail that names no sender was never asked about, and is held for it only when nothing else holds it.
	add(!f.SenderKnown && (f.SenderAsked || len(out) == 0), HoldSenderUnknown)
	return out
}

type MatchCandidate struct {
	TenderID   uuid.UUID
	ReceivedAt time.Time
}

type ReferenceCandidate struct {
	MatchCandidate
	Reference string
}

const minReferenceRunes = 5

// SuggestTender compares the mail thread first and the client reference second, and takes the most recently received
// Tender of the first signal that matches (LLD §7.1.15 step 9).
func SuggestTender(thread []MatchCandidate, refs []ReferenceCandidate, subject, text string) *uuid.UUID {
	if len(thread) == 0 {
		haystacks := []string{strings.ToLower(subject), strings.ToLower(text)}
		for _, r := range refs {
			needle := strings.ToLower(r.Reference)
			if utf8.RuneCountInString(needle) < minReferenceRunes {
				continue
			}
			if slices.ContainsFunc(haystacks, func(h string) bool { return containsWord(h, needle) }) {
				thread = append(thread, r.MatchCandidate)
			}
		}
	}
	if len(thread) == 0 {
		return nil
	}
	best := slices.MaxFunc(thread, func(a, b MatchCandidate) int {
		return cmp.Or(a.ReceivedAt.Compare(b.ReceivedAt), slices.Compare(a.TenderID[:], b.TenderID[:]))
	})
	return &best.TenderID
}

func containsWord(haystack, needle string) bool {
	for from := 0; ; {
		i := strings.Index(haystack[from:], needle)
		if i < 0 {
			return false
		}
		start := from + i
		before, _ := utf8.DecodeLastRuneInString(haystack[:start])
		after, _ := utf8.DecodeRuneInString(haystack[start+len(needle):])
		if !wordRune(before) && !wordRune(after) {
			return true
		}
		_, size := utf8.DecodeRuneInString(haystack[start:])
		from = start + size
	}
}

// wordRune is false for utf8.RuneError, which the ends of the string decode to.
func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
