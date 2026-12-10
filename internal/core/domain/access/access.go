// Package access holds the grant levels and system departments that decide who
// may act on a Tender (LLD §7.1.0, §12.5, §12.6).
package access

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

type Level int

const (
	LevelNone Level = iota
	LevelView
	LevelEdit
	LevelApprove
)

var levelNames = map[string]Level{"view": LevelView, "edit": LevelEdit, "approve": LevelApprove}

func ParseLevel(s string) Level {
	return levelNames[s]
}

func (l Level) String() string {
	for name, v := range levelNames {
		if v == l {
			return name
		}
	}
	return "none"
}

type Grant struct {
	Level     Level
	ExpiresAt *time.Time
}

func (g Grant) Allows(want Level, now time.Time) bool {
	if g.Level == LevelNone || g.Level < want {
		return false
	}
	return g.ExpiresAt == nil || now.Before(*g.ExpiresAt)
}

type SystemDepartments struct {
	TenderBD    uuid.UUID
	Procurement uuid.UUID
	Contracts   uuid.UUID
}

const (
	CodeTenderBD    = "TENDER_BD"
	CodeProcurement = "PROCUREMENT"
	CodeContracts   = "CONTRACTS"
)

func (s SystemDepartments) IsTenderBD(id identity.Identity) bool {
	return s.TenderBD != uuid.Nil && id.LevelIn(s.TenderBD) != identity.LevelNone
}

func (s SystemDepartments) IsProcurement(id identity.Identity) bool {
	return s.Procurement != uuid.Nil && id.LevelIn(s.Procurement) != identity.LevelNone
}

func (s SystemDepartments) IsContracts(id identity.Identity) bool {
	return s.Contracts != uuid.Nil && id.LevelIn(s.Contracts) != identity.LevelNone
}
