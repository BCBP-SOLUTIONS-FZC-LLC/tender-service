package access

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

func TestGrantAllows(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Second), now.Add(time.Hour)
	tests := []struct {
		name  string
		grant Grant
		want  Level
		ok    bool
	}{
		{name: "no grant", grant: Grant{}, want: LevelView},
		{name: "same level", grant: Grant{Level: LevelEdit}, want: LevelEdit, ok: true},
		{name: "higher level reaches lower", grant: Grant{Level: LevelApprove}, want: LevelView, ok: true},
		{name: "lower level does not reach higher", grant: Grant{Level: LevelView}, want: LevelEdit},
		{name: "expired grant counts as none (§12.6 rule 6)", grant: Grant{Level: LevelApprove, ExpiresAt: &past}, want: LevelView},
		{name: "grant before its expiry", grant: Grant{Level: LevelView, ExpiresAt: &future}, want: LevelView, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.ok, tt.grant.Allows(tt.want, now))
		})
	}
}

func TestLevelNames(t *testing.T) {
	for _, s := range []string{"view", "edit", "approve"} {
		assert.Equal(t, s, ParseLevel(s).String())
	}
	assert.Equal(t, LevelNone, ParseLevel("owner"))
	assert.Equal(t, "none", LevelNone.String())
}

func TestSystemDepartments(t *testing.T) {
	bd, proc, con := uuid.New(), uuid.New(), uuid.New()
	s := SystemDepartments{TenderBD: bd, Procurement: proc, Contracts: con}
	member := identity.Identity{Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator, con: identity.LevelApprover}}
	assert.True(t, s.IsTenderBD(member), "any level counts (§7.1.0 item 3)")
	assert.False(t, s.IsProcurement(member))
	assert.True(t, s.IsContracts(member))
	assert.False(t, SystemDepartments{}.IsTenderBD(identity.Identity{Departments: map[uuid.UUID]identity.Level{uuid.Nil: identity.LevelApprover}}))
}
