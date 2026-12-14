package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBidCostValidate(t *testing.T) {
	assert.Nil(t, fieldsOf(t, (&BidCost{Hours: ptr("12.5")}).Validate()))
	assert.Nil(t, fieldsOf(t, (&BidCost{}).Validate()), "clearing everything")
	assert.Equal(t, []string{"hours"}, fieldsOf(t, (&BidCost{Hours: ptr("x")}).Validate()))
	assert.Nil(t, fieldsOf(t, (&BidCost{Hours: ptr("9999999.99")}).Validate()), "largest numeric(9,2) value")
	assert.Equal(t, []string{"hours"}, fieldsOf(t, (&BidCost{Hours: ptr("10000000")}).Validate()), "eight integer digits")
	assert.Equal(t, []string{"currency"}, fieldsOf(t, (&BidCost{Currency: ptr("usd")}).Validate()))
}

func TestBidCostValidateCategories(t *testing.T) {
	usd := ptr("USD")
	set := func(m map[BidCostCategory]*string, cur *string) error {
		return (&BidCost{Categories: m, Currency: cur}).Validate()
	}

	assert.Nil(t, fieldsOf(t, set(map[BidCostCategory]*string{BidCostStaffTime: ptr("999999999999999.99"), BidCostBonds: ptr("0")}, usd)))
	assert.Equal(t, []string{"categories.staff_time"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostStaffTime: ptr("1000000000000000")}, usd)),
		"sixteen integer digits, so that four categories still sum within the amount column")
	assert.Nil(t, fieldsOf(t, set(map[BidCostCategory]*string{BidCostConsultants: nil}, nil)), "clearing a category needs no currency")
	assert.Equal(t, []string{"currency"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostStaffTime: ptr("10")}, nil)), "a category set with no currency")
	assert.Equal(t, []string{"categories.consultants"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostConsultants: ptr("-1")}, usd)), "below zero")
	assert.Equal(t, []string{"categories.bonds"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostBonds: ptr("1.234")}, usd)), "three places")
	assert.Equal(t, []string{"categories.printing_courier"}, fieldsOf(t, set(map[BidCostCategory]*string{BidCostPrintingCourier: ptr("x")}, usd)))
	assert.Equal(t, []string{"categories.a_other", "categories.z_other"},
		fieldsOf(t, set(map[BidCostCategory]*string{"z_other": nil, "a_other": ptr("1")}, usd)), "an unknown category, in a fixed order")
}
