package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestParseDepartments(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	tests := []struct {
		name   string
		header string
		want   map[uuid.UUID]Level
	}{
		{name: "empty", header: "", want: map[uuid.UUID]Level{}},
		{
			name:   "two departments",
			header: a.String() + ":reviewer, " + b.String() + ":approver",
			want:   map[uuid.UUID]Level{a: LevelReviewer, b: LevelApprover},
		},
		{
			name:   "malformed entries are skipped",
			header: "nope," + a.String() + ":chief," + a.String() + "," + b.String() + ":preparator",
			want:   map[uuid.UUID]Level{b: LevelPreparator},
		},
		{
			name:   "the higher level of a repeated department wins",
			header: a.String() + ":approver," + a.String() + ":preparator",
			want:   map[uuid.UUID]Level{a: LevelApprover},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseDepartments(tt.header))
		})
	}
}

func TestRoles(t *testing.T) {
	tests := []struct {
		name        string
		roles       []string
		tenderAdmin bool
		tenantAdmin bool
	}{
		{name: "none", roles: nil},
		{name: "tender admin only", roles: []string{RoleTenderAdmin}, tenderAdmin: true},
		{name: "tenant owner is a tenant admin", roles: []string{RoleTenantOwner}, tenantAdmin: true},
		{name: "tenant admin is not a tender admin", roles: []string{RoleTenantAdmin}, tenantAdmin: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := Identity{Roles: tt.roles}
			assert.Equal(t, tt.tenderAdmin, id.HasRole(RoleTenderAdmin))
			assert.Equal(t, tt.tenantAdmin, id.IsTenantAdmin())
		})
	}
}

func TestFreshWithin(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		authTime string
		want     bool
	}{
		{name: "missing", authTime: "", want: false},
		{name: "malformed", authTime: "yesterday", want: false},
		{name: "within the window", authTime: "2026-12-03T11:50:00Z", want: true},
		{name: "at the window's edge", authTime: "2026-12-03T11:45:00Z", want: true},
		{name: "older than the window", authTime: "2026-12-03T11:44:59Z", want: false},
		{name: "60 s ahead is allowed", authTime: "2026-12-03T12:01:00Z", want: true},
		{name: "more than 60 s ahead", authTime: "2026-12-03T12:01:01Z", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Identity{AuthTime: tt.authTime}.FreshWithin(now, 15*time.Minute))
		})
	}
}

func TestContextRoundTrip(t *testing.T) {
	_, ok := From(context.Background())
	assert.False(t, ok)
	id := Identity{TenantID: uuid.New(), Plan: "pro", FeatureFlags: []string{"read_only"}}
	got, ok := From(With(context.Background(), id))
	assert.True(t, ok)
	assert.Equal(t, id, got)
	assert.True(t, got.ReadOnly())
	assert.Equal(t, []string{"a", "b"}, ParseList(" a, ,b "))
	assert.Equal(t, LevelNone, id.LevelIn(uuid.New()))
}
