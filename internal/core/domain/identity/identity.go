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

const (
	SystemUser = "iam-system"
	// NotificationSystem is the system user of the Notification Service's routes (§12.9).
	NotificationSystem = "notification-system"
)

const (
	RoleTenderAdmin = "tender_admin"
	RoleTenantAdmin = "tenant_admin"
	RoleTenantOwner = "tenant_owner"
)

type Level int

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

// String names the level as x-departments does; LevelNone is empty.
func (l Level) String() string {
	for name, v := range levelNames {
		if v == l {
			return name
		}
	}
	return ""
}

func ParseLevel(s string) Level {
	return levelNames[s]
}

type Identity struct {
	TenantID      uuid.UUID
	UserID        uuid.UUID
	System        bool
	Departments   map[uuid.UUID]Level
	Roles         []string
	Plan          string
	FeatureFlags  []string
	ResidencyMode string
	AuthTime      string
	RequestID     string
	CorrelationID string
}

func (i Identity) HasRole(role string) bool {
	return slices.Contains(i.Roles, role)
}

func (i Identity) IsTenantAdmin() bool {
	return i.HasRole(RoleTenantAdmin) || i.HasRole(RoleTenantOwner)
}

func (i Identity) LevelIn(department uuid.UUID) Level {
	return i.Departments[department]
}

func (i Identity) ReadOnly() bool {
	return slices.Contains(i.FeatureFlags, "read_only")
}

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

// FormatDepartments writes departments as x-departments does, in id order, so ParseDepartments reads them back.
func FormatDepartments(departments map[uuid.UUID]Level) string {
	parts := make([]string, 0, len(departments))
	for dept, level := range departments {
		parts = append(parts, dept.String()+":"+level.String())
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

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

func (i Identity) FreshWithin(now time.Time, maxAge time.Duration) bool {
	at, err := time.Parse(time.RFC3339, i.AuthTime)
	if err != nil {
		return false
	}
	return !at.Before(now.Add(-maxAge)) && !at.After(now.Add(60*time.Second))
}

type contextKey struct{}

func With(ctx context.Context, id Identity) context.Context {
	if run := RunID(ctx); run != "" {
		id.RequestID, id.CorrelationID = run, run
	}
	return context.WithValue(ctx, contextKey{}, id)
}

type runKey struct{}

// WithRun marks the context as one job run, whose id is the request and correlation id of every item identity
// made inside it (§13.6 rule 5).
func WithRun(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, runKey{}, runID)
}

// RunID is the id of the job run the context belongs to, or empty outside a run.
func RunID(ctx context.Context) string {
	run, _ := ctx.Value(runKey{}).(string)
	return run
}

func From(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	return id, ok
}
