package commercial

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// TablePartners and the Tender id name the partner list in the key service's encryption context (§2.18.6 step 2).
const TablePartners = "tender"

// Evidence entries of the partner list (§7.6.11 step 9).
const (
	EntryPartnerRecorded = "PartnerRecorded"
	EntryPartnerChanged  = "PartnerChanged"
	EntryPartnerRemoved  = "PartnerRemoved"
)

func init() {
	for _, entry := range []string{EntryPartnerRecorded, EntryPartnerChanged, EntryPartnerRemoved} {
		evidence.RegisterShape(entry, "partner_id", "actor_id", "at")
	}
}

// PartnerFacts is the payload of the three partner entries: the id of the entry and no name (§2.18.6 step 13).
func PartnerFacts(partnerID, actor uuid.UUID, at time.Time) map[string]any {
	return map[string]any{"partner_id": partnerID, "actor_id": actor, "at": at.UTC().Format(time.RFC3339Nano)}
}

// Contribution names a Deliverable, or a Section of one, that a partner contributes to (§7.6.11 step 6).
type Contribution struct {
	DeliverableID *uuid.UUID `json:"deliverable_id,omitempty"`
	SectionID     *uuid.UUID `json:"section_id,omitempty"`
}

// Partner is one entry of a Tender's joint-venture partner list. Share is a decimal number kept as written, so the total
// of the shares is exact.
type Partner struct {
	ID            uuid.UUID      `json:"id"`
	Organisation  string         `json:"organisation"`
	SharePct      json.Number    `json:"share_pct"`
	Lead          bool           `json:"lead"`
	ContactName   *string        `json:"contact_name,omitempty"`
	Contributions []Contribution `json:"contributions"`
	RemovedAt     *time.Time     `json:"removed_at,omitempty"`
	RemovedBy     *uuid.UUID     `json:"removed_by_user_id,omitempty"`
	EntryVersion  int64          `json:"entry_version"`
}

func (p Partner) Removed() bool { return p.RemovedAt != nil }

// PartnerPatch holds the fields an update sends; a nil field stays as it is.
type PartnerPatch struct {
	Organisation *string
	SharePct     *json.Number
	Lead         *bool
	ContactName  *string
	// ClearContactName removes the contact; it wins over ContactName.
	ClearContactName bool
	Contributions    *[]Contribution
}

func (p PartnerPatch) Touches() bool {
	return p.Organisation != nil || p.SharePct != nil || p.Lead != nil || p.ContactName != nil || p.ClearContactName || p.Contributions != nil
}

// Apply returns the entry with the patch's fields set and its entry version raised.
func (p PartnerPatch) Apply(cur Partner) Partner {
	if p.Organisation != nil {
		cur.Organisation = *p.Organisation
	}
	if p.SharePct != nil {
		cur.SharePct = *p.SharePct
	}
	if p.Lead != nil {
		cur.Lead = *p.Lead
	}
	if p.ClearContactName {
		cur.ContactName = nil
	} else if p.ContactName != nil {
		cur.ContactName = p.ContactName
	}
	if p.Contributions != nil {
		cur.Contributions = *p.Contributions
	}
	cur.EntryVersion++
	return cur
}

// Partners is the decrypted partner list, in the order the entries were recorded.
type Partners []Partner

func (l Partners) Find(id uuid.UUID) (int, bool) {
	i := slices.IndexFunc(l, func(p Partner) bool { return p.ID == id })
	return i, i >= 0
}

// Active lists the entries that are not removed.
func (l Partners) Active() Partners {
	var out Partners
	for _, p := range l {
		if !p.Removed() {
			out = append(out, p)
		}
	}
	return out
}

var (
	hundred = big.NewRat(100, 1)
	// A plain decimal only: an exponent such as 1e-999999 would make every later write parse a huge rational.
	shareFormat = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,4})?$`)
)

// MaxPartners bounds a Tender's list, removed entries included, since each write decrypts and checks the whole list.
const MaxPartners = 100

// ParseShare reads a share as an exact decimal, false for text that is not a plain decimal of at most three integer
// digits and four decimals.
func ParseShare(n json.Number) (*big.Rat, bool) {
	if !shareFormat.MatchString(n.String()) {
		return nil, false
	}
	return new(big.Rat).SetString(n.String())
}

// Check applies the list size, the lead rule and the share total to the entries that are not removed (§7.6.11 step 5).
func (l Partners) Check() error {
	if len(l) > MaxPartners {
		return errcode.New(errcode.PartnerRuleViolated, fmt.Sprintf("a Tender has at most %d partner entries", MaxPartners))
	}
	leads, total := 0, new(big.Rat)
	for _, p := range l.Active() {
		share, ok := ParseShare(p.SharePct)
		if !ok {
			return errcode.New(errcode.PartnerRuleViolated, "")
		}
		total.Add(total, share)
		if p.Lead {
			leads++
		}
	}
	if leads > 1 {
		return errcode.New(errcode.PartnerRuleViolated, "a Tender has at most one lead partner")
	}
	if total.Cmp(hundred) > 0 {
		return errcode.New(errcode.PartnerRuleViolated, "the shares total more than 100 percent")
	}
	return nil
}

// CompanyShare is 100 minus the shares of the entries that are not removed, as a number (§2.18.6 step 5).
func (l Partners) CompanyShare() json.Number {
	total := new(big.Rat)
	for _, p := range l.Active() {
		if share, ok := ParseShare(p.SharePct); ok {
			total.Add(total, share)
		}
	}
	left := new(big.Rat).Sub(hundred, total)
	s := left.FloatString(6)
	// Trim the zeros of the fixed six decimals.
	for len(s) > 0 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	return json.Number(s)
}

// PartnerRole is a partner as a Submission record names it: the id and the role, no name (§7.4.15 step 13).
type PartnerRole struct {
	ID   uuid.UUID
	Role string
}

// Roles of a partner in a Submission record.
const (
	RoleLead   = "lead"
	RoleMember = "partner"
)

// Roles lists the entries that are not removed with their roles.
func (l Partners) Roles() []PartnerRole {
	out := make([]PartnerRole, 0, len(l))
	for _, p := range l.Active() {
		role := RoleMember
		if p.Lead {
			role = RoleLead
		}
		out = append(out, PartnerRole{ID: p.ID, Role: role})
	}
	return out
}
