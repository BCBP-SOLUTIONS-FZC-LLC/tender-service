package lifecycle

import (
	"maps"
	"regexp"
	"slices"
)

// category takes at most fifteen integer digits, so the four categories always sum within the Tender's bid cost
// amount, a numeric(18,2).
var category = regexp.MustCompile(`^\d{1,15}(\.\d{1,2})?$`)

// BidCostCategory is one of the four closed categories a Tender's bid cost is recorded in (LLD §7.6.12 rule 8).
type BidCostCategory string

const (
	BidCostStaffTime       BidCostCategory = "staff_time"
	BidCostConsultants     BidCostCategory = "consultants"
	BidCostPrintingCourier BidCostCategory = "printing_courier"
	BidCostBonds           BidCostCategory = "bonds"
)

// BidCostCategories is the closed set, in the order the database enum holds it.
var BidCostCategories = []BidCostCategory{BidCostStaffTime, BidCostConsultants, BidCostPrintingCourier, BidCostBonds}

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

func (b *BidCost) Validate() error {
	v := &validator{}
	if b.Hours != nil && !hours.MatchString(*b.Hours) {
		v.fail("hours", "is not a decimal with at most seven integer digits and two places")
	}
	if b.Currency != nil && !currency.MatchString(*b.Currency) {
		v.fail("currency", "is not an ISO 4217 code")
	}
	sets := false
	for _, c := range BidCostCategories {
		amount, named := b.Categories[c]
		if named && amount != nil {
			sets = true
			if !category.MatchString(*amount) {
				v.fail("categories."+string(c), "is not a decimal of zero or more with at most fifteen integer digits and two places")
			}
		}
	}
	for _, c := range slices.Sorted(maps.Keys(b.Categories)) {
		if !slices.Contains(BidCostCategories, c) {
			v.fail("categories."+string(c), "is not a bid cost category")
		}
	}
	if sets && b.Currency == nil {
		v.fail("currency", "is required when a category is set")
	}
	return v.err()
}
