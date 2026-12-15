package commercial

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func partner(share string, lead bool) Partner {
	return Partner{ID: uuid.New(), Organisation: "Org", SharePct: json.Number(share), Lead: lead, EntryVersion: 1}
}

func removed(p Partner) Partner {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	p.RemovedAt = &at
	return p
}

// entries is a list of n removed entries with no share, so only the list size can refuse it.
func entries(n int) Partners {
	l := make(Partners, n)
	for i := range l {
		l[i] = removed(partner("0", false))
	}
	return l
}

func TestPartnersCheck(t *testing.T) {
	cases := map[string]struct {
		list Partners
		ok   bool
	}{
		"empty":                        {list: Partners{}, ok: true},
		"one lead":                     {list: Partners{partner("50", true), partner("50", false)}, ok: true},
		"two leads":                    {list: Partners{partner("10", true), partner("10", true)}, ok: false},
		"total of exactly 100":         {list: Partners{partner("33.3", false), partner("66.7", false)}, ok: true},
		"total above 100":              {list: Partners{partner("60", false), partner("40.0001", false)}, ok: false},
		"removed lead is not counted":  {list: Partners{removed(partner("10", true)), partner("10", true)}, ok: true},
		"removed share is not counted": {list: Partners{removed(partner("90", false)), partner("90", false)}, ok: true},
		"a share that is no number":    {list: Partners{partner("abc", false)}, ok: false},
		"a share with an exponent":     {list: Partners{partner("1e-999999", false)}, ok: false},
		"a share with five decimals":   {list: Partners{partner("40.00001", false)}, ok: false},
		"a share with four decimals":   {list: Partners{partner("40.0001", false)}, ok: true},
		"a list of 100 entries":        {list: entries(100), ok: true},
		"a list of 101 entries":        {list: entries(101), ok: false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := c.list.Check()
			if c.ok {
				require.NoError(t, err)
				return
			}
			e, isCode := errcode.As(err)
			require.True(t, isCode)
			assert.Equal(t, errcode.PartnerRuleViolated, e.Code)
		})
	}
}

func TestPartnersCompanyShare(t *testing.T) {
	assert.Equal(t, json.Number("100"), Partners{}.CompanyShare())
	assert.Equal(t, json.Number("74.5"), Partners{partner("25.5", false)}.CompanyShare())
	assert.Equal(t, json.Number("0"), Partners{partner("100", false)}.CompanyShare())
	assert.Equal(t, json.Number("60"), Partners{partner("40", false), removed(partner("50", false))}.CompanyShare())
}

func TestPartnersRolesAndFind(t *testing.T) {
	lead, member, gone := partner("10", true), partner("10", false), removed(partner("10", false))
	list := Partners{lead, gone, member}

	assert.Equal(t, []PartnerRole{{ID: lead.ID, Role: RoleLead}, {ID: member.ID, Role: RoleMember}}, list.Roles())
	assert.Empty(t, Partners{}.Roles())
	assert.NotNil(t, Partners{}.Roles(), "an empty snapshot is a list, not null")

	i, ok := list.Find(gone.ID)
	assert.True(t, ok)
	assert.Equal(t, 1, i)
	_, ok = list.Find(uuid.New())
	assert.False(t, ok)
}

func TestPartnerPatch(t *testing.T) {
	assert.False(t, PartnerPatch{}.Touches())
	org := "New"
	assert.True(t, PartnerPatch{Organisation: &org}.Touches())

	cur := partner("20", true)
	got := PartnerPatch{Organisation: &org, Lead: new(false)}.Apply(cur)
	assert.Equal(t, "New", got.Organisation)
	assert.False(t, got.Lead)
	assert.Equal(t, cur.SharePct, got.SharePct)
	assert.Equal(t, int64(2), got.EntryVersion)
}

func TestPartnerPatch_ClearContactName_RemovesTheContact(t *testing.T) {
	patch := PartnerPatch{ClearContactName: true}
	assert.True(t, patch.Touches())

	cur := partner("20", true)
	cur.ContactName = new("Sam")
	got := patch.Apply(cur)
	assert.Nil(t, got.ContactName)
	assert.Equal(t, int64(2), got.EntryVersion)

	kept := PartnerPatch{Lead: new(false)}.Apply(cur)
	assert.Equal(t, "Sam", *kept.ContactName, "a patch without the flag leaves the contact")
}

func TestPartnerEntriesAreChainShaped(t *testing.T) {
	for _, entry := range []string{EntryPartnerRecorded, EntryPartnerChanged, EntryPartnerRemoved} {
		fields, ok := evidence.Shape(entry)
		require.True(t, ok, entry)
		assert.Equal(t, []string{"actor_id", "at", "partner_id"}, fields)
	}
	facts := PartnerFacts(uuid.New(), uuid.New(), time.Now())
	assert.NotContains(t, facts, "organisation")
}
