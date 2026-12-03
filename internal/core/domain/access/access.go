// Package access holds the grant levels and system departments that decide who
// may act on a Tender (LLD §7.1.0, §12.5, §12.6).
package access

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// Level is a grant level of the Tender ACL Service, ranked (§12.6 rule 4).
type Level int

// Grant levels.
const (
	LevelNone Level = iota
	LevelView
	LevelEdit
	LevelApprove
)

var levelNames = map[string]Level{"view": LevelView, "edit": LevelEdit, "approve": LevelApprove}

// ParseLevel returns the level named by s, or LevelNone. The Tender ACL
// Service returns one level and this service ranks it (§12.6 rule 7).
func ParseLevel(s string) Level {
	return levelNames[s]
}

// String returns the level's wire name.
func (l Level) String() string {
	for name, v := range levelNames {
		if v == l {
			return name
		}
	}
	return "none"
}

// Grant is one answer of the grant check.
type Grant struct {
	Level     Level
	ExpiresAt *time.Time
}

// Allows reports whether the grant reaches want at now. A grant whose
// expires_at has passed counts as no grant (§12.6 rule 6).
func (g Grant) Allows(want Level, now time.Time) bool {
	if g.Level == LevelNone || g.Level < want {
		return false
	}
	return g.ExpiresAt == nil || now.Before(*g.ExpiresAt)
}

// SystemDepartments are the ids of the Catalog's system departments in this
// environment, resolved by their immutable codes (§7.1.0, §11.11).
type SystemDepartments struct {
	TenderBD    uuid.UUID
	Procurement uuid.UUID
	Contracts   uuid.UUID
}

// Department codes of the Catalog.
const (
	CodeTenderBD    = "TENDER_BD"
	CodeProcurement = "PROCUREMENT"
	CodeContracts   = "CONTRACTS"
)

// IsTenderBD reports whether the caller is a Tender/BD user: x-departments
// holds the TENDER_BD id at any level (§7.1.0 item 3).
func (s SystemDepartments) IsTenderBD(id identity.Identity) bool {
	return s.TenderBD != uuid.Nil && id.LevelIn(s.TenderBD) != identity.LevelNone
}

// IsProcurement reports whether the caller is a Procurement user.
func (s SystemDepartments) IsProcurement(id identity.Identity) bool {
	return s.Procurement != uuid.Nil && id.LevelIn(s.Procurement) != identity.LevelNone
}

// IsContracts reports whether the caller is a Contracts user.
func (s SystemDepartments) IsContracts(id identity.Identity) bool {
	return s.Contracts != uuid.Nil && id.LevelIn(s.Contracts) != identity.LevelNone
}
