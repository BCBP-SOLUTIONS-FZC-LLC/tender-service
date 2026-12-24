package lifecycle

import (
	"maps"
	"regexp"
	"slices"
)

// category takes at most fourteen integer digits, so the 27 categories a Tender can hold always sum within the
// Tender's bid cost amount, a numeric(18,2) (LLD §2.18.7 item 4).
var category = regexp.MustCompile(`^\d{1,14}(\.\d{1,2})?$`)

// categoryKey is the form of a standard or tenant category key; the database holds the same check.
var categoryKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// MaxBidCostCategories is the 7 standard categories and the 20 a tenant adds.
const MaxBidCostCategories = 27

// BidCostCategory is the key of a bid cost category: a standard one or one of the tenant's own (LLD §2.18.7 item 4).
type BidCostCategory string

const (
	BidCostStaffTime       BidCostCategory = "staff_time"
	BidCostConsultants     BidCostCategory = "consultants"
	BidCostPrintingCourier BidCostCategory = "printing_courier"
	BidCostBonds           BidCostCategory = "bonds"
	BidCostMaterials       BidCostCategory = "materials"
	BidCostEquipment       BidCostCategory = "equipment"
	BidCostOther           BidCostCategory = "other"
)

// StandardBidCostCategories are the categories every tenant has, in display order.
var StandardBidCostCategories = []BidCostCategory{BidCostStaffTime, BidCostConsultants, BidCostPrintingCourier, BidCostBonds,
	BidCostMaterials, BidCostEquipment, BidCostOther}

// RequiredBidCostCategories are the categories a move to Won or Lost needs filled.
var RequiredBidCostCategories = []BidCostCategory{BidCostStaffTime, BidCostConsultants, BidCostPrintingCourier, BidCostBonds}

// TenantBidCostCategory is one of a tenant's own categories, as the tenant settings hold it.
type TenantBidCostCategory struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
}

// BidCostCategoryView is a category a Tender can hold, as the Tender detail lists it. Label is nil for a standard
// category, which the front end names.
type BidCostCategoryView struct {
	Key      BidCostCategory
	Label    *string
	Standard bool
	Required bool
	Active   bool
}

// BidCostItem is a category with its amount in the Tender's bid cost currency.
type BidCostItem struct {
	Category BidCostCategory
	Amount   string
}

// BidCost is the putBidCost request. Hours and Currency replace the stored values, so nil clears them. Categories holds
// only the categories the request names: a value sets or replaces the category, nil clears it, and the others stay.
type BidCost struct {
	RecordVersion int64
	Hours         *string
	Currency      *string
	Categories    map[BidCostCategory]*string
}

// Validate checks the form of the request. Whether a key names a category the Tender can hold is CheckKeys, which
// needs the tenant's list.
func (b *BidCost) Validate() error {
	v := &validator{}
	if b.Hours != nil && !hours.MatchString(*b.Hours) {
		v.fail("hours", "is not a decimal of zero or more with at most seven integer digits and two places")
	}
	if b.Currency != nil && !currency.MatchString(*b.Currency) {
		v.fail("currency", "is not an ISO 4217 code")
	}
	if len(b.Categories) > MaxBidCostCategories {
		v.fail("categories", "names more than 27 categories")
	}
	sets := false
	for _, c := range slices.Sorted(maps.Keys(b.Categories)) {
		amount := b.Categories[c]
		switch {
		case !categoryKey.MatchString(string(c)):
			v.fail("categories."+string(c), "is not a category key of 1 to 64 lowercase letters, digits and underscores starting with a letter")
		case amount != nil && !category.MatchString(*amount):
			sets = true
			v.fail("categories."+string(c), "is not a decimal of zero or more with at most fourteen integer digits and two places")
		case amount != nil:
			sets = true
		}
	}
	if sets && b.Currency == nil {
		v.fail("currency", "is required when a category is set")
	}
	return v.err()
}

// CheckKeys refuses a category key that is neither standard nor one of the tenant's, and an amount for a retired
// tenant category the Tender holds no amount in (LLD §5.2.1.1.5). A Tender is checked under its lock, with the
// tenant's list read in the same transaction (§7.1.2 step 6).
func (b *BidCost) CheckKeys(tenant []TenantBidCostCategory, held []BidCostItem) error {
	v := &validator{}
	for _, c := range slices.Sorted(maps.Keys(b.Categories)) {
		if slices.Contains(StandardBidCostCategories, c) {
			continue
		}
		i := slices.IndexFunc(tenant, func(t TenantBidCostCategory) bool { return t.Key == string(c) })
		switch {
		case i < 0:
			v.fail("categories."+string(c), "is not a bid cost category")
		case !tenant[i].Active && b.Categories[c] != nil && !slices.ContainsFunc(held, func(it BidCostItem) bool { return it.Category == c }):
			v.fail("categories."+string(c), "is a retired category the Tender holds no amount in")
		}
	}
	return v.err()
}

// BidCostCategoryViews lists the categories a Tender can hold: the standard ones, the tenant's active ones, and a
// retired one the Tender holds an amount in (LLD §5.2.1.1.3).
func BidCostCategoryViews(tenant []TenantBidCostCategory, held []BidCostItem) []BidCostCategoryView {
	out := make([]BidCostCategoryView, 0, MaxBidCostCategories)
	for _, c := range StandardBidCostCategories {
		out = append(out, BidCostCategoryView{Key: c, Standard: true, Required: slices.Contains(RequiredBidCostCategories, c), Active: true})
	}
	for _, t := range tenant {
		if !t.Active && !slices.ContainsFunc(held, func(it BidCostItem) bool { return string(it.Category) == t.Key }) {
			continue
		}
		label := t.Label
		out = append(out, BidCostCategoryView{Key: BidCostCategory(t.Key), Label: &label, Active: t.Active})
	}
	return out
}

// MissingRequiredBidCost reports whether any of the four required categories is absent from the items. Zero counts as
// filled, so a stored row is a filled category (LLD §2.18.7 item 4).
func MissingRequiredBidCost(items []BidCostItem) bool {
	for _, c := range RequiredBidCostCategories {
		if !slices.ContainsFunc(items, func(it BidCostItem) bool { return it.Category == c }) {
			return true
		}
	}
	return false
}
