// Package identity holds the caller of one request or job run, as the gateway
// or the mesh asserted it (LLD §5.1.1, §12.9).
package identity

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// SystemUser is the x-user-id and role of a service caller on an internal route (§12.9).
const SystemUser = "iam-system"

// Tenant roles (§12.6 rule 8). No role implies another.
const (
	RoleTenderAdmin = "tender_admin"
	RoleTenantAdmin = "tenant_admin"
	RoleTenantOwner = "tenant_owner"
)

// Level is a department role level (§12.6 rule 1).
type Level int

// Department role levels, ranked.
const (
	LevelNone Level = iota
	LevelPreparator
	LevelReviewer
	LevelApprover
)

var levelNames = map[string]Level{
	"preparator": LevelPreparator,
	"reviewer":   LevelReviewer,
	"approver":   LevelApprover,
}

// ParseLevel returns the level named by s, or LevelNone.
func ParseLevel(s string) Level {
	return levelNames[s]
}

// Identity is the caller of one request.
type Identity struct {
	TenantID uuid.UUID
	// UserID is the acting person. It is uuid.Nil for a service caller.
	UserID uuid.UUID
	// System marks a service caller on an internal route.
	System        bool
	Departments   map[uuid.UUID]Level
	Roles         []string
	Plan          string
	FeatureFlags  []string
	ResidencyMode string
	// AuthTime is the raw x-auth-time value, recorded unchanged (§12.8 rule 6).
	AuthTime string
	// RequestID and CorrelationID travel on every peer call the request makes (§16.1.1 rule 7).
	RequestID     string
	CorrelationID string
}

// HasRole reports whether the caller holds the tenant role.
func (i Identity) HasRole(role string) bool {
	return slices.Contains(i.Roles, role)
}

// IsTenantAdmin reports whether the caller is a Tenant Admin (§12.6 rule 8).
func (i Identity) IsTenantAdmin() bool {
	return i.HasRole(RoleTenantAdmin) || i.HasRole(RoleTenantOwner)
}

// LevelIn returns the caller's role level in the department.
func (i Identity) LevelIn(department uuid.UUID) Level {
	return i.Departments[department]
}

// ReadOnly reports whether the tenant is read-only (§5.1.1).
func (i Identity) ReadOnly() bool {
	return slices.Contains(i.FeatureFlags, "read_only")
}

// ParseDepartments parses x-departments. A malformed entry is skipped (§5.1.1 rule 2).
func ParseDepartments(header string) map[uuid.UUID]Level {
	out := map[uuid.UUID]Level{}
	for _, entry := range splitList(header) {
		id, level, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		dep, err := uuid.Parse(id)
		lvl := ParseLevel(level)
		if err != nil || lvl == LevelNone {
			continue
		}
		if lvl > out[dep] {
			out[dep] = lvl
		}
	}
	return out
}

// ParseList splits a comma list header into its trimmed, non-empty values.
func ParseList(header string) []string {
	return splitList(header)
}

func splitList(header string) []string {
	var out []string
	for _, v := range strings.Split(header, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// FreshWithin reports whether the recorded authentication time lies within
// maxAge before now and at most 60 s after it (§12.8 rule 5).
func (i Identity) FreshWithin(now time.Time, maxAge time.Duration) bool {
	at, err := time.Parse(time.RFC3339, i.AuthTime)
	if err != nil {
		return false
	}
	return !at.Before(now.Add(-maxAge)) && !at.After(now.Add(60*time.Second))
}

type contextKey struct{}

// With returns ctx carrying id.
func With(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, contextKey{}, id)
}

// From returns the identity carried by ctx.
func From(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	return id, ok
}
