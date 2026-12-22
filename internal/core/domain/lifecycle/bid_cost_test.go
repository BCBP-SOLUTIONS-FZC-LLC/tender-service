package lifecycle

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBidCostValidate(t *testing.T) {
	assert.Nil(t, fieldsOf(t, (&BidCost{Hours: ptr("12.5")}).Validate()))
	assert.Nil(t, fieldsOf(t, (&BidCost{}).Validate()), "clearing everything")
	assert.Equal(t, []string{"hours"}, fieldsOf(t, (&BidCost{Hours: ptr("x")}).Validate()))
	assert.Nil(t, fieldsOf(t, (&BidCost{Hours: ptr("9999999.99")}).Validate()), "largest numeric(9,2) value")
	assert.Equal(t, []string{"hours"}, fieldsOf(t, (&BidCost{Hours: ptr("10000000")}).Validate()), "eight integer digits")
	assert.Nil(t, fieldsOf(t, (&BidCost{Hours: ptr("0")}).Validate()))
	assert.Equal(t, []string{"hours"}, fieldsOf(t, (&BidCost{Hours: ptr("-0.5")}).Validate()), "below zero")
	assert.Equal(t, []string{"currency"}, fieldsOf(t, (&BidCost{Currency: ptr("usd")}).Validate()))
}

func TestBidCostValidateCategories(t *testing.T) {
	usd := ptr("USD")
	set := func(m map[BidCostCategory]*string, cur *string) error {
		return (&BidCost{Categories: m, Currency: cur}).Validate()
	}

	assert.Nil(t, fieldsOf(t, set(map[BidCostCategory]*string{BidCostStaffTime: ptr("99999999999999.99"), BidCostBonds: ptr("0")}, usd)))
	assert.Equal(t, []string{"categories.staff_time"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostStaffTime: ptr("100000000000000")}, usd)),
		"fifteen integer digits, so that 27 categories still sum within the amount column")
	assert.Nil(t, fieldsOf(t, set(map[BidCostCategory]*string{BidCostConsultants: nil}, nil)), "clearing a category needs no currency")
	assert.Equal(t, []string{"currency"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostStaffTime: ptr("10")}, nil)), "a category set with no currency")
	assert.Equal(t, []string{"categories.consultants"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostConsultants: ptr("-1")}, usd)), "below zero")
	assert.Equal(t, []string{"categories.bonds"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostBonds: ptr("1.234")}, usd)), "three places")
	assert.Equal(t, []string{"categories.printing_courier"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostPrintingCourier: ptr("x")}, usd)))
	assert.Nil(t, fieldsOf(t, set(map[BidCostCategory]*string{"z_other": nil, "a_other": ptr("1")}, usd)), "a tenant key is checked by the service, not by shape")
	assert.Equal(t, []string{"categories.9x", "categories.Bad", "categories.x-y"},
		fieldsOf(t, set(map[BidCostCategory]*string{"Bad": nil, "9x": nil, "x-y": nil}, usd)), "keys outside the key form, in a fixed order")
	long := BidCostCategory("a" + strings.Repeat("b", 64))
	assert.Equal(t, []string{"categories." + string(long)}, fieldsOf(t, set(map[BidCostCategory]*string{long: nil}, usd)), "a key of 65 characters")
}

func TestBidCostValidateCategories_MoreThan27Keys(t *testing.T) {
	many := map[BidCostCategory]*string{}
	for i := range MaxBidCostCategories + 1 {
		many[BidCostCategory(fmt.Sprintf("k%02d", i))] = nil
	}
	assert.Equal(t, []string{"categories"}, fieldsOf(t, (&BidCost{Categories: many}).Validate()))
	delete(many, "k00")
	assert.Nil(t, fieldsOf(t, (&BidCost{Categories: many}).Validate()))
}

func TestBidCostAmountsFitTheColumn(t *testing.T) {
	// 27 amounts of the largest accepted value sum within numeric(18,2), whose largest value has 16 integer digits.
	top, ok := new(big.Rat).SetString("99999999999999.99")
	require.True(t, ok)
	sum := new(big.Rat).Mul(top, big.NewRat(MaxBidCostCategories, 1))
	limit, ok := new(big.Rat).SetString("9999999999999999.99")
	require.True(t, ok)
	assert.LessOrEqual(t, sum.Cmp(limit), 0)
	assert.True(t, category.MatchString("99999999999999.99"))
	assert.False(t, category.MatchString("100000000000000.00"))
}

func TestBidCostCheckKeys(t *testing.T) {
	tenant := []TenantBidCostCategory{{Key: "legal", Label: "Legal", Active: true}, {Key: "old", Label: "Old", Active: false}}
	held := []BidCostItem{{Category: "old", Amount: "5.00"}}
	check := func(m map[BidCostCategory]*string, held []BidCostItem) []string {
		return fieldsOf(t, (&BidCost{Categories: m}).CheckKeys(tenant, held))
	}

	assert.Nil(t, check(map[BidCostCategory]*string{BidCostMaterials: ptr("1"), BidCostEquipment: ptr("1"), BidCostOther: ptr("1"), "legal": ptr("1")}, nil),
		"standard keys and an active tenant key")
	assert.Equal(t, []string{"categories.nope"}, check(map[BidCostCategory]*string{"nope": ptr("1")}, nil), "an unknown key")
	assert.Equal(t, []string{"categories.nope"}, check(map[BidCostCategory]*string{"nope": nil}, nil), "an unknown key cleared")
	assert.Equal(t, []string{"categories.old"}, check(map[BidCostCategory]*string{"old": ptr("1")}, nil), "an amount for a retired category the Tender holds nothing in")
	assert.Nil(t, check(map[BidCostCategory]*string{"old": ptr("9")}, held), "a retired category the Tender holds can change")
	assert.Nil(t, check(map[BidCostCategory]*string{"old": nil}, held), "and clear")
	assert.Nil(t, check(map[BidCostCategory]*string{"old": nil}, nil), "clearing a retired category that holds nothing writes no amount")
	assert.Equal(t, []string{"categories.a_other", "categories.z_other"},
		check(map[BidCostCategory]*string{"z_other": nil, "a_other": ptr("1")}, nil), "in a fixed order")
}

func TestBidCostCategoryViews(t *testing.T) {
	tenant := []TenantBidCostCategory{{Key: "legal", Label: "Legal", Active: true}, {Key: "old", Label: "Old", Active: false}, {Key: "gone", Label: "Gone", Active: false}}
	views := BidCostCategoryViews(tenant, []BidCostItem{{Category: "old", Amount: "5.00"}, {Category: "bonds", Amount: "0.00"}})

	keys := make([]string, 0, len(views))
	for _, v := range views {
		keys = append(keys, string(v.Key))
	}
	require.Equal(t, []string{"staff_time", "consultants", "printing_courier", "bonds", "materials", "equipment", "other", "legal", "old"}, keys,
		"standard in display order, then the tenant's active ones and a retired one the Tender holds")
	assert.Equal(t, BidCostCategoryView{Key: "bonds", Standard: true, Required: true, Active: true}, views[3])
	assert.Equal(t, BidCostCategoryView{Key: "materials", Standard: true, Required: false, Active: true}, views[4])
	assert.Equal(t, BidCostCategoryView{Key: "legal", Label: ptr("Legal"), Active: true}, views[7])
	assert.Equal(t, BidCostCategoryView{Key: "old", Label: ptr("Old")}, views[8])
}

func TestMissingRequiredBidCost(t *testing.T) {
	item := func(c BidCostCategory) BidCostItem { return BidCostItem{Category: c, Amount: "0.00"} }
	four := []BidCostItem{item("staff_time"), item("consultants"), item("printing_courier"), item("bonds")}

	assert.False(t, MissingRequiredBidCost(four))
	assert.False(t, MissingRequiredBidCost(append([]BidCostItem{item("legal"), item("other")}, four...)), "optional ones beside the four")
	assert.True(t, MissingRequiredBidCost(four[:3]))
	assert.True(t, MissingRequiredBidCost([]BidCostItem{item("staff_time"), item("consultants"), item("printing_courier"), item("legal"), item("other"), item("materials")}),
		"more items than required, but not the required ones")
	assert.True(t, MissingRequiredBidCost(nil))
}
