package lifecycle

import (
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

var (
	money    = regexp.MustCompile(`^-?\d{1,16}(\.\d{1,2})?$`)
	currency = regexp.MustCompile(`^[A-Z]{3}$`)
)

// NewTender is the input of Tender creation (§5.2.1.1.2).
type NewTender struct {
	Title                  string
	ClientID               *uuid.UUID
	ClientReference        *string
	ReissuesTenderID       *uuid.UUID
	ExpectedIssueDate      *string
	EstimatedValue         *string
	EstimatedValueCurrency *string
	BDOwnerUserID          *uuid.UUID
	WinProbabilityPct      *int
	Sector                 *string
	Region                 *string
}

// Validate trims the title and checks every field against its bound (§7.1.1
// step 2, §12.10). The answer lists each failed field.
func (n *NewTender) Validate() error {
	n.Title = strings.TrimSpace(n.Title)
	v := &validator{}
	v.text("title", &n.Title, 1, 300)
	v.optText("client_reference", n.ClientReference, 1, 200)
	v.optText("sector", n.Sector, 1, 100)
	v.optText("region", n.Region, 1, 100)
	v.date("expected_issue_date", n.ExpectedIssueDate)
	v.amount("estimated_value", "estimated_value_currency", n.EstimatedValue, n.EstimatedValueCurrency)
	v.percent("win_probability_pct", n.WinProbabilityPct)
	return v.err()
}

// Patch is a Tender edit (§5.2.1.1.4). A field with Set false is left as it
// is; Set with a nil value clears it.
type Patch struct {
	RecordVersion          int64
	Title                  *string
	ClientID               Field[uuid.UUID]
	ClientReference        Field[string]
	ExpectedIssueDate      Field[string]
	EstimatedValue         Field[string]
	EstimatedValueCurrency Field[string]
	BDOwnerUserID          Field[uuid.UUID]
	WinProbabilityPct      Field[int]
	Sector                 Field[string]
	Region                 Field[string]
}

// Field is a patch field that may be absent, set or cleared.
type Field[T any] struct {
	Set   bool
	Value *T
}

// Changed lists the names of the fields the patch sets, for TenderUpdated.
func (p *Patch) Changed() []string {
	var out []string
	add := func(name string, set bool) {
		if set {
			out = append(out, name)
		}
	}
	add("title", p.Title != nil)
	add("client_id", p.ClientID.Set)
	add("client_reference", p.ClientReference.Set)
	add("expected_issue_date", p.ExpectedIssueDate.Set)
	add("estimated_value", p.EstimatedValue.Set || p.EstimatedValueCurrency.Set)
	add("bd_owner_user_id", p.BDOwnerUserID.Set)
	add("win_probability_pct", p.WinProbabilityPct.Set)
	add("sector", p.Sector.Set)
	add("region", p.Region.Set)
	return out
}

// Validate checks the patch's fields. The value and its currency are set or
// cleared together.
func (p *Patch) Validate() error {
	v := &validator{}
	if p.Title != nil {
		t := strings.TrimSpace(*p.Title)
		p.Title = &t
		v.text("title", p.Title, 1, 300)
	}
	v.optText("client_reference", p.ClientReference.Value, 0, 200)
	v.optText("sector", p.Sector.Value, 0, 64)
	v.optText("region", p.Region.Value, 0, 64)
	v.date("expected_issue_date", p.ExpectedIssueDate.Value)
	if p.EstimatedValue.Set != p.EstimatedValueCurrency.Set {
		v.fail("estimated_value", "is set together with estimated_value_currency")
	} else {
		v.amount("estimated_value", "estimated_value_currency", p.EstimatedValue.Value, p.EstimatedValueCurrency.Value)
	}
	v.percent("win_probability_pct", p.WinProbabilityPct.Value)
	if len(p.Changed()) == 0 {
		v.fail("", "the request changes no field")
	}
	return v.err()
}

// BidCost is the effort and cost spent on the bid (§5.2.1.1.5).
type BidCost struct {
	RecordVersion int64
	Hours         *string
	Amount        *string
	Currency      *string
}

// Validate checks the bid cost. Amount and currency are set together or both null.
func (b *BidCost) Validate() error {
	v := &validator{}
	if b.Hours != nil && !money.MatchString(*b.Hours) {
		v.fail("hours", "is not a decimal with at most two places")
	}
	v.amount("amount", "currency", b.Amount, b.Currency)
	return v.err()
}

type validator struct {
	fields []errcode.FieldError
}

func (v *validator) fail(field, msg string) {
	v.fields = append(v.fields, errcode.FieldError{Field: field, Message: msg})
}

func (v *validator) text(field string, s *string, minLen, maxLen int) {
	n := utf8.RuneCountInString(*s)
	switch {
	case !utf8.ValidString(*s) || strings.ContainsFunc(*s, badControl):
		v.fail(field, "holds a control character or invalid UTF-8")
	case n < minLen || n > maxLen:
		v.fail(field, "has the wrong length")
	}
}

func (v *validator) optText(field string, s *string, minLen, maxLen int) {
	if s != nil {
		v.text(field, s, minLen, maxLen)
	}
}

func (v *validator) date(field string, s *string) {
	if s == nil {
		return
	}
	if _, err := time.Parse(time.DateOnly, *s); err != nil {
		v.fail(field, "is not a date")
	}
}

func (v *validator) amount(valueField, currencyField string, value, cur *string) {
	if (value == nil) != (cur == nil) {
		v.fail(valueField, "is set together with "+currencyField)
		return
	}
	if value != nil && !money.MatchString(*value) {
		v.fail(valueField, "is not a decimal with at most two places")
	}
	if cur != nil && !currency.MatchString(*cur) {
		v.fail(currencyField, "is not an ISO 4217 code")
	}
}

func (v *validator) percent(field string, p *int) {
	if p != nil && (*p < 0 || *p > 100) {
		v.fail(field, "is not between 0 and 100")
	}
}

func (v *validator) err() error {
	if len(v.fields) == 0 {
		return nil
	}
	return errcode.New(errcode.ValidationFailed, "").WithFields(v.fields...)
}

func badControl(r rune) bool {
	return unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r'
}
