package commercial

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gowebpki/jcs"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// The reasons a limit's tenant role no longer qualifies (§7.6.14 step 8a).
const (
	RoleNotFound      = "not_found"
	RoleRetired       = "retired"
	RoleNotAssignable = "not_assignable"
)

// RoleWarning names a limit's tenant role that no longer qualifies.
type RoleWarning struct {
	ApproverRole string `json:"approver_role"`
	Reason       string `json:"reason"`
}

// RoleCheck is the comparison of the limits' tenant roles with the Catalog. Checked is false when it was not made, so a
// missing check is not shown as a clean one.
type RoleCheck struct {
	Checked  bool
	Warnings []RoleWarning
}

// ApprovalLimit is the tenant setting the Sealing module reads when it makes a decision's approval slots (§2.18.9).
type ApprovalLimit = sealing.ApprovalLimit

// ExchangeRate is the company's rate of one currency into its base currency, which the limits are compared at (§2.18.9).
type ExchangeRate = sealing.ExchangeRate

// DecisionKind is the kind of decision a limit names.
type DecisionKind = sealing.DecisionKind

// The settings the tenant chain's entries name (§2.18.13 step 13).
const (
	SettingTwoPersonRule                = "two_person_rule"
	SettingHandoverHoldDays             = "handover_hold_days"
	SettingDeletedDocumentRetentionDays = "deleted_document_retention_days"
	SettingRecordRetentionYears         = "record_retention_years"
	SettingWonReviewDays                = "won_review_days"
	SettingDeadlineWarningDays          = "deadline_warning_days"
	SettingApprovalLimits               = "approval_limits"
	SettingContractPositions            = "contract_positions"
	SettingBaseCurrency                 = "base_currency"
	SettingExchangeRates                = "exchange_rates"
	SettingSingleSeniorApprover         = "single_senior_approver"
	SettingReturnablesHardStop          = "returnables_hard_stop"
	SettingBidCostCategories            = "bid_cost_categories"
)

// FieldTwoPersonRuleOffReason names the reason of a switch-off in a failing patch and in the settings answer.
const FieldTwoPersonRuleOffReason = "two_person_rule_off_reason"

// EntrySettingChanged is the tenant-chain entry of a changed setting.
const EntrySettingChanged = "TenantSettingChanged"

// EventExchangeRatesChanged tells the Tender Reporting Service the tenant's base currency and rates (§6.2.1.37).
const EventExchangeRatesChanged = "TenderTenantExchangeRatesChanged"

// ExchangeRatesChangedEvent is the payload of TenderTenantExchangeRatesChanged: the base currency, the rates in force
// without their source text, the settings row's version after the update and the time of the change (§6.2.1.37).
func ExchangeRatesChangedEvent(base *string, rates []ExchangeRate, version int64, at time.Time) map[string]any {
	out := make([]map[string]string, 0, len(rates))
	for _, r := range rates {
		out = append(out, map[string]string{"currency": r.Currency, "rate": r.Rate, "as_of": r.AsOf})
	}
	return map[string]any{"base_currency": base, "rates": out, "settings_version": version, "changed_at": at.UTC()}
}

func init() {
	evidence.RegisterShape(EntrySettingChanged, "setting", "record_version", "value_sha256")
}

// Limits of the lists and the position directions (§7.6.14).
const (
	MaxApprovalLimits    = 100
	MaxContractPositions = 200
	MaxExchangeRates     = 200
	maxRateSource        = 200
	// MaxBidCostCategories is the tenant's own categories, beside the 7 standard ones (§2.18.7 item 4).
	MaxBidCostCategories = 20
	maxCategoryLabel     = 100
	DirectionAtMost      = "at_most"
	DirectionAtLeast     = "at_least"
	maxFieldKey          = 200
	maxUnit              = 30
)

// ContractPosition is one standard contract position: a Key Tender Information field that carries risk, the bound a
// term within which complies and an optional looser bound a term within which is a deviation the contract review may
// accept (§2.18.8 steps 1 to 5). The Risk Profile reads this JSON shape from the settings row.
type ContractPosition struct {
	FieldKey      string   `json:"field_key"`
	Direction     string   `json:"direction"`
	AcceptedBound float64  `json:"accepted_bound"`
	FallbackBound *float64 `json:"fallback_bound,omitempty"`
	Unit          *string  `json:"unit,omitempty"`
}

// BidCostCategory is one of the tenant's own bid cost categories (§2.18.7 item 4). A retired one stays in the list
// with Active false, because a Tender stores the key only.
type BidCostCategory struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
}

// BidCostCategoryEntry is an entry of the list a patch carries; each field is required (§5.2.6.7.2).
type BidCostCategoryEntry struct {
	Key    *string `json:"key"`
	Label  *string `json:"label"`
	Active *bool   `json:"active"`
}

// Settings is the tenant's settings row (§3.8).
type Settings struct {
	TenantID      uuid.UUID
	TwoPersonRule bool
	// TwoPersonRuleWaiverID is the open waiver, set exactly while the rule is off (§3.8).
	TwoPersonRuleWaiverID *uuid.UUID
	// TwoPersonRuleOffReason is the open waiver's reason, read for a Tenant Admin only and absent after an erasure.
	TwoPersonRuleOffReason       *string
	ApprovalLimits               []ApprovalLimit
	ContractPositions            []ContractPosition
	HandoverHoldDays             int
	DeletedDocumentRetentionDays int
	RecordRetentionYears         int
	WonReviewDays                int
	DeadlineWarningDays          []int
	// BaseCurrency is the ISO 4217 currency of the limits' minimum values; nil until the Tenant Admin sets it.
	BaseCurrency *string
	// ExchangeRates hold one rate per currency; a change of the base currency empties them.
	ExchangeRates []ExchangeRate
	// SingleSeniorApprover lets one person fill several approval slots of a decision (§7.4.6 step 7).
	SingleSeniorApprover bool
	// ReturnablesHardStop refuses a main or revised offer while a required returnable is outstanding (§2.13.5).
	ReturnablesHardStop bool
	// BidCostCategories are the tenant's own bid cost categories in display order (§7.6.14 step 18).
	BidCostCategories []BidCostCategory
	RecordVersion     int64
	UpdatedAt         time.Time
}

// SettingsPatch is the scalar part of an update: each field present replaces the stored one (§5.2.6.7.2).
type SettingsPatch struct {
	TwoPersonRule                *bool   `json:"two_person_rule"`
	HandoverHoldDays             *int    `json:"handover_hold_days"`
	DeletedDocumentRetentionDays *int    `json:"deleted_document_retention_days"`
	RecordRetentionYears         *int    `json:"record_retention_years"`
	WonReviewDays                *int    `json:"won_review_days"`
	DeadlineWarningDays          *[]int  `json:"deadline_warning_days"`
	BaseCurrency                 *string `json:"base_currency"`
	TwoPersonRuleOffReason       *string `json:"two_person_rule_off_reason"`
	SingleSeniorApprover         *bool   `json:"single_senior_approver"`
	ReturnablesHardStop          *bool   `json:"returnables_hard_stop"`
	// BidCostCategories is the whole list; null or absent keeps the stored one (§7.6.14 step 18).
	BidCostCategories *[]BidCostCategoryEntry `json:"bid_cost_categories"`
	// WaiverID and ClearWaiver carry the waiver step of the update to the store; a request body never sets them.
	WaiverID    *uuid.UUID `json:"-"`
	ClearWaiver bool       `json:"-"`
}

// SetsRuleOff reports whether the patch sets the two-person rule to false. Whether that switches the rule off depends on
// the stored value, which only the locked row gives.
func (p SettingsPatch) SetsRuleOff() bool { return p.TwoPersonRule != nil && !*p.TwoPersonRule }

// CheckReason names the reason when it breaks §7.6.14 step 5 for a patch that sets the rule to false: a switch-off needs
// a reason of 1 to 2000 characters, and a patch that finds the rule already off is no switch-off, so a reason in it is
// refused.
func (p SettingsPatch) CheckReason(cur Settings) []errcode.FieldError {
	r := p.TwoPersonRuleOffReason
	switch {
	case cur.TwoPersonRule && r == nil:
		return []errcode.FieldError{{Field: FieldTwoPersonRuleOffReason, Message: "is required when the patch switches the rule off"}}
	case cur.TwoPersonRule && !validReason(*r):
		return []errcode.FieldError{{Field: FieldTwoPersonRuleOffReason, Message: "is not 1 to 2000 characters"}}
	case !cur.TwoPersonRule && r != nil:
		return []errcode.FieldError{{Field: FieldTwoPersonRuleOffReason, Message: "is accepted only in the patch that switches the rule off"}}
	}
	return nil
}

func validReason(s string) bool {
	n := utf8.RuneCountInString(s)
	return n >= 1 && n <= MaxReasonChars
}

// outside refuses a value that is not a whole number from 1 to hi.
func outside(v *int, hi int, field string) *errcode.FieldError {
	if v == nil || (*v >= 1 && *v <= hi) {
		return nil
	}
	return &errcode.FieldError{Field: field, Message: fmt.Sprintf("is not between 1 and %d", hi)}
}

// Check names the fields the ranges of §7.6.14 steps 4 and 5 refuse.
func (p SettingsPatch) Check() []errcode.FieldError {
	var bad []errcode.FieldError
	for _, f := range []*errcode.FieldError{
		outside(p.HandoverHoldDays, 365, SettingHandoverHoldDays),
		outside(p.DeletedDocumentRetentionDays, 3650, SettingDeletedDocumentRetentionDays),
		outside(p.RecordRetentionYears, 50, SettingRecordRetentionYears),
		outside(p.WonReviewDays, 3650, SettingWonReviewDays),
	} {
		if f != nil {
			bad = append(bad, *f)
		}
	}
	if d := p.DeadlineWarningDays; d != nil {
		distinct := make(map[int]bool, len(*d))
		inRange := true
		for _, v := range *d {
			distinct[v] = true
			inRange = inRange && v >= 1 && v <= 90
		}
		if len(*d) < 1 || len(*d) > 5 || !inRange || len(distinct) != len(*d) {
			bad = append(bad, errcode.FieldError{Field: SettingDeadlineWarningDays, Message: "is one to five distinct whole days, each from 1 to 90"})
		}
	}
	if p.BaseCurrency != nil && !currencyCode.MatchString(*p.BaseCurrency) {
		bad = append(bad, errcode.FieldError{Field: SettingBaseCurrency, Message: "is not three upper-case letters"})
	}
	if p.TwoPersonRuleOffReason != nil && !p.SetsRuleOff() {
		bad = append(bad, errcode.FieldError{Field: FieldTwoPersonRuleOffReason, Message: "is accepted only in the patch that switches the rule off"})
	}
	return bad
}

// CheckBidCostCategories names the entries of a bid cost category list that §7.6.14 step 18 refuses. The standard keys
// are the bid cost module's to say, so the caller passes them.
func (p SettingsPatch) CheckBidCostCategories(cur Settings, standard []string) []errcode.FieldError {
	if p.BidCostCategories == nil {
		return nil
	}
	entries := *p.BidCostCategories
	var bad []errcode.FieldError
	at := func(i int, field, msg string) {
		bad = append(bad, errcode.FieldError{Field: FieldAt(SettingBidCostCategories, i, field), Message: msg})
	}
	if len(entries) > MaxBidCostCategories {
		return []errcode.FieldError{{Field: SettingBidCostCategories, Message: fmt.Sprintf("holds more than %d categories", MaxBidCostCategories)}}
	}
	keys, labels := map[string]bool{}, map[string]bool{}
	for i, e := range entries {
		switch {
		case e.Key == nil:
			at(i, "key", "is required")
		case !bidCostKey.MatchString(*e.Key):
			at(i, "key", "is not 1 to 64 lowercase letters, digits and underscores starting with a letter")
		case slices.Contains(standard, *e.Key):
			at(i, "key", "is a standard category")
		case keys[*e.Key]:
			at(i, "key", "appears more than once")
		default:
			keys[*e.Key] = true
		}
		switch {
		case e.Label == nil:
			at(i, "label", "is required")
		case !validLabel(strings.TrimSpace(*e.Label)):
			at(i, "label", "is not 1 to 100 characters")
		case labels[strings.ToLower(strings.TrimSpace(*e.Label))]:
			at(i, "label", "appears more than once")
		default:
			labels[strings.ToLower(strings.TrimSpace(*e.Label))] = true
		}
		if e.Active == nil {
			at(i, "active", "is required")
		}
	}
	for _, c := range cur.BidCostCategories {
		if !keys[c.Key] {
			bad = append(bad, errcode.FieldError{Field: SettingBidCostCategories, Message: fmt.Sprintf("leaves out the category %q, which is retired with active false", c.Key)})
		}
	}
	return bad
}

func validLabel(s string) bool {
	n := utf8.RuneCountInString(s)
	return utf8.ValidString(s) && n >= 1 && n <= maxCategoryLabel && !strings.ContainsFunc(s, unicode.IsControl)
}

// NewBidCostCategories is the list a patch carries with its labels trimmed, nil when the patch carries none. The
// patch has passed CheckBidCostCategories.
func (p SettingsPatch) NewBidCostCategories() []BidCostCategory {
	if p.BidCostCategories == nil {
		return nil
	}
	out := make([]BidCostCategory, 0, len(*p.BidCostCategories))
	for _, e := range *p.BidCostCategories {
		out = append(out, BidCostCategory{Key: *e.Key, Label: strings.TrimSpace(*e.Label), Active: *e.Active})
	}
	return out
}

// Changed names, in a fixed order, the settings the patch gives another value than the stored one.
func (p SettingsPatch) Changed(cur Settings) []string {
	var out []string
	if p.TwoPersonRule != nil && *p.TwoPersonRule != cur.TwoPersonRule {
		out = append(out, SettingTwoPersonRule)
	}
	for _, s := range []struct {
		name string
		new  *int
		cur  int
	}{
		{SettingHandoverHoldDays, p.HandoverHoldDays, cur.HandoverHoldDays},
		{SettingDeletedDocumentRetentionDays, p.DeletedDocumentRetentionDays, cur.DeletedDocumentRetentionDays},
		{SettingRecordRetentionYears, p.RecordRetentionYears, cur.RecordRetentionYears},
		{SettingWonReviewDays, p.WonReviewDays, cur.WonReviewDays},
	} {
		if s.new != nil && *s.new != s.cur {
			out = append(out, s.name)
		}
	}
	if p.DeadlineWarningDays != nil && !slices.Equal(*p.DeadlineWarningDays, cur.DeadlineWarningDays) {
		out = append(out, SettingDeadlineWarningDays)
	}
	if p.BaseCurrency != nil && (cur.BaseCurrency == nil || *p.BaseCurrency != *cur.BaseCurrency) {
		out = append(out, SettingBaseCurrency)
		if len(cur.ExchangeRates) > 0 {
			out = append(out, SettingExchangeRates)
		}
	}
	if p.SingleSeniorApprover != nil && *p.SingleSeniorApprover != cur.SingleSeniorApprover {
		out = append(out, SettingSingleSeniorApprover)
	}
	if p.ReturnablesHardStop != nil && *p.ReturnablesHardStop != cur.ReturnablesHardStop {
		out = append(out, SettingReturnablesHardStop)
	}
	if p.BidCostCategories != nil && !slices.Equal(p.NewBidCostCategories(), OrEmpty(cur.BidCostCategories)) {
		out = append(out, SettingBidCostCategories)
	}
	return out
}

// ValueHash is the SHA-256 of the RFC 8785 form of one setting's value, as TenantSettingChanged records it.
func (s Settings) ValueHash(setting string) (string, error) {
	var v any
	switch setting {
	case SettingTwoPersonRule:
		v = s.TwoPersonRule
	case SettingHandoverHoldDays:
		v = s.HandoverHoldDays
	case SettingDeletedDocumentRetentionDays:
		v = s.DeletedDocumentRetentionDays
	case SettingRecordRetentionYears:
		v = s.RecordRetentionYears
	case SettingWonReviewDays:
		v = s.WonReviewDays
	case SettingDeadlineWarningDays:
		v = s.DeadlineWarningDays
	case SettingApprovalLimits:
		v = OrEmpty(s.ApprovalLimits)
	case SettingContractPositions:
		v = OrEmpty(s.ContractPositions)
	case SettingBaseCurrency:
		v = s.BaseCurrency
	case SettingExchangeRates:
		v = OrEmpty(s.ExchangeRates)
	case SettingSingleSeniorApprover:
		v = s.SingleSeniorApprover
	case SettingReturnablesHardStop:
		v = s.ReturnablesHardStop
	case SettingBidCostCategories:
		v = OrEmpty(s.BidCostCategories)
	default:
		return "", fmt.Errorf("unknown setting %q", setting)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	canon, err := jcs.Transform(bytes.TrimRight(buf.Bytes(), "\n"))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// FieldAt names the field of one entry of a list setting, as a validation failure reports it.
func FieldAt(list string, i int, field string) string {
	return fmt.Sprintf("%s[%d].%s", list, i, field)
}

// OrEmpty answers an empty list for a nil one, so a list never marshals as null.
func OrEmpty[T any](l []T) []T {
	if l == nil {
		return []T{}
	}
	return l
}

// ChangedFacts is the payload of TenantSettingChanged: the setting, the row's new version and the hash of the new value.
func ChangedFacts(setting string, recordVersion int64, valueSHA256 string) map[string]any {
	return map[string]any{"setting": setting, "record_version": recordVersion, "value_sha256": valueSHA256}
}

var (
	roleCode     = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	money        = regexp.MustCompile(`^-?[0-9]{1,16}(\.[0-9]{1,2})?$`)
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	bidCostKey   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	exchangeRate = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,10})?$`)
)

func limitKind(k sealing.DecisionKind) bool {
	return k == sealing.KindBid || k == sealing.KindPrice || k == sealing.KindContractAcceptance
}

// CheckLimits names the fields of an approval-limit list that §7.6.14 steps 6 to 9 refuse.
func CheckLimits(limits []ApprovalLimit) []errcode.FieldError {
	if len(limits) > MaxApprovalLimits {
		return []errcode.FieldError{{Field: "limits", Message: fmt.Sprintf("holds more than %d limits", MaxApprovalLimits)}}
	}
	var bad []errcode.FieldError
	for i, l := range limits {
		at := func(field, msg string) {
			name := fmt.Sprintf("limits[%d]", i)
			if field != "" {
				name += "." + field
			}
			bad = append(bad, errcode.FieldError{Field: name, Message: msg})
		}
		if !limitKind(l.DecisionKind) {
			at("decision_kind", "is not bid, price or contract_acceptance")
		}
		if l.MinValue == nil && l.MinRiskScore == nil {
			at("", "names no minimum value and no minimum risk score")
		}
		if l.MinValue != nil && !nonNegativeMoney(*l.MinValue) {
			at("min_value", "is not a decimal amount of at most two decimals that is not negative")
		}
		if s := l.MinRiskScore; s != nil && (math.IsNaN(*s) || *s < 0 || *s > 100) {
			at("min_risk_score", "is not between 0 and 100")
		}
		role, dept := l.ApproverRole != nil, l.ApproverDepartmentID != nil || l.ApproverRoleLevel != nil
		switch {
		case role && dept:
			at("", "names two approvers")
		case !role && !dept:
			at("", "names no approver")
		case role && !roleCode.MatchString(*l.ApproverRole):
			at("approver_role", "is not 1 to 64 characters of lowercase letters, digits, hyphen and underscore")
		case dept && (l.ApproverDepartmentID == nil || l.ApproverRoleLevel == nil):
			at("", "a department approver needs a department and a role level")
		case dept && !validLevel(*l.ApproverRoleLevel):
			at("approver_role_level", "is not preparator, reviewer or approver")
		}
	}
	return bad
}

func validLevel(s string) bool { return s == "preparator" || s == "reviewer" || s == "approver" }

func nonNegativeMoney(s string) bool {
	if !money.MatchString(s) {
		return false
	}
	r, ok := new(big.Rat).SetString(s)
	return ok && r.Sign() >= 0
}

// CheckRates names the fields of an exchange-rate list that §7.6.14 step 19 refuses, given the tenant's base currency.
func CheckRates(rates []ExchangeRate, base *string, now time.Time) []errcode.FieldError {
	switch {
	case len(rates) == 0:
		return nil
	case len(rates) > MaxExchangeRates:
		return []errcode.FieldError{{Field: "rates", Message: fmt.Sprintf("holds more than %d rates", MaxExchangeRates)}}
	case base == nil:
		return []errcode.FieldError{{Field: SettingBaseCurrency, Message: "is not set, so a rate has nothing to convert into"}}
	}
	// The latest calendar day anywhere, so a company east of the server can enter today's rate.
	latest := now.UTC().Add(14 * time.Hour).Format(time.DateOnly)
	var bad []errcode.FieldError
	seen := map[string]bool{}
	for i, r := range rates {
		at := func(field, msg string) {
			bad = append(bad, errcode.FieldError{Field: FieldAt("rates", i, field), Message: msg})
		}
		switch {
		case !currencyCode.MatchString(r.Currency):
			at("currency", "is not three upper-case letters")
		case r.Currency == *base:
			at("currency", "is the base currency")
		case seen[r.Currency]:
			at("currency", "is named by another rate")
		}
		seen[r.Currency] = true
		if v, ok := new(big.Rat).SetString(r.Rate); !exchangeRate.MatchString(r.Rate) || !ok || v.Sign() <= 0 {
			at("rate", "is not a decimal above zero with at most ten digits on each side of the point")
		}
		if d, err := time.Parse(time.DateOnly, r.AsOf); err != nil {
			at("as_of", "is not a date")
		} else if d.Format(time.DateOnly) > latest {
			at("as_of", "is in the future")
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(r.Source)); n < 1 || n > maxRateSource || strings.ContainsFunc(r.Source, unicode.IsControl) {
			at("source", "is not 1 to 200 characters of plain text")
		}
	}
	return bad
}

// CheckPositions names the fields of a contract-position list that §7.6.14 step 10 refuses. Whether a field carries
// risk is the profile's to say, and the service checks it.
func CheckPositions(positions []ContractPosition) []errcode.FieldError {
	if len(positions) > MaxContractPositions {
		return []errcode.FieldError{{Field: "positions", Message: fmt.Sprintf("holds more than %d positions", MaxContractPositions)}}
	}
	var bad []errcode.FieldError
	seen := map[string]bool{}
	for i, p := range positions {
		at := func(field, msg string) {
			bad = append(bad, errcode.FieldError{Field: fmt.Sprintf("positions[%d].%s", i, field), Message: msg})
		}
		switch n := utf8.RuneCountInString(p.FieldKey); {
		case n < 1 || n > maxFieldKey:
			at("field_key", "is not 1 to 200 characters")
		case seen[p.FieldKey]:
			at("field_key", "is named by another position")
		}
		seen[p.FieldKey] = true
		if p.Direction != DirectionAtMost && p.Direction != DirectionAtLeast {
			at("direction", "is not at_most or at_least")
		}
		if p.Unit != nil && utf8.RuneCountInString(*p.Unit) > maxUnit {
			at("unit", "is longer than 30 characters")
		}
		if f := p.FallbackBound; f != nil && ((p.Direction == DirectionAtMost && *f < p.AcceptedBound) || (p.Direction == DirectionAtLeast && *f > p.AcceptedBound)) {
			at("fallback_bound", "is stricter than the accepted bound")
		}
	}
	return bad
}
