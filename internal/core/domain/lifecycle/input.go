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
	money    = regexp.MustCompile(`^\d{1,16}(\.\d{1,2})?$`)
	hours    = regexp.MustCompile(`^\d{1,7}(\.\d{1,2})?$`)
	currency = regexp.MustCompile(`^[A-Z]{3}$`)
)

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

func (n *NewTender) Validate() error {
	n.Title = strings.TrimSpace(n.Title)
	v := &validator{}
	v.text("title", &n.Title, 1, 300)
	v.optText("client_reference", n.ClientReference, 200)
	v.optText("sector", n.Sector, 64)
	v.optText("region", n.Region, 64)
	v.date("expected_issue_date", n.ExpectedIssueDate)
	v.amount("estimated_value", "estimated_value_currency", n.EstimatedValue, n.EstimatedValueCurrency)
	v.percent("win_probability_pct", n.WinProbabilityPct)
	return v.err()
}

// TakeClientDetails fills the sector and region the request left out from the client it names (§7.6.1 rule 1).
func (n *NewTender) TakeClientDetails(sector, region *string) {
	if n.Sector == nil {
		n.Sector = sector
	}
	if n.Region == nil {
		n.Region = region
	}
}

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

type Field[T any] struct {
	Set   bool
	Value *T
}

// TakeClientDetails fills a sector and region the Tender lacks and the request does not mention from the client the
// request gives it (§7.6.1 rule 1).
func (p *Patch) TakeClientDetails(t Tender, sector, region *string) {
	if !p.Sector.Set && t.Sector == nil && sector != nil {
		p.Sector = Field[string]{Set: true, Value: sector}
	}
	if !p.Region.Set && t.Region == nil && region != nil {
		p.Region = Field[string]{Set: true, Value: region}
	}
}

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

func (p *Patch) Validate() error {
	v := &validator{}
	if p.Title != nil {
		t := strings.TrimSpace(*p.Title)
		p.Title = &t
		v.text("title", p.Title, 1, 300)
	}
	v.optText("client_reference", p.ClientReference.Value, 200)
	v.optText("sector", p.Sector.Value, 64)
	v.optText("region", p.Region.Value, 64)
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

// optText checks a text that is left out or null when it has no value, and is never empty (§5.1).
func (v *validator) optText(field string, s *string, maxLen int) {
	if s != nil {
		v.text(field, s, 1, maxLen)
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
		v.fail(valueField, "is not a decimal of zero or more with at most two places")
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
