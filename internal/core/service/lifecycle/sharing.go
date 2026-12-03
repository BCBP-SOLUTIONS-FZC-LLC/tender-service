package lifecycle

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// securityEpochTTL outlives a dashboard item's 120 second freshness (§11.2).
const securityEpochTTL = 180 * time.Second

type DepartmentList struct {
	Version int64
	Items   []lifecycle.Department
}

// Sharing reads a Tender's departments and shares it with departments (§7.1.28).
type Sharing struct {
	access    *Access
	tx        port.Transactor
	store     portlc.Store
	directory port.DepartmentDirectory
	evidence  port.EvidenceLog
	outbox    port.Outbox
	cache     port.Cache
	now       func() time.Time
	newID     func() uuid.UUID
}

func NewSharing(a *Access, tx port.Transactor, store portlc.Store, dir port.DepartmentDirectory, log port.EvidenceLog,
	out port.Outbox, cache port.Cache,
) *Sharing {
	return &Sharing{access: a, tx: tx, store: store, directory: dir, evidence: log, outbox: out, cache: cache, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

func (s *Sharing) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (DepartmentList, error) {
	t, err := s.load(ctx, id, tenderID, access.LevelView)
	if err != nil {
		return DepartmentList{}, err
	}
	return s.list(ctx, t)
}

func (s *Sharing) Share(ctx context.Context, id identity.Identity, tenderID, departmentID uuid.UUID) (DepartmentList, error) {
	if err := s.requireAdmin(id); err != nil {
		return DepartmentList{}, err
	}
	t, err := s.load(ctx, id, tenderID, access.LevelEdit)
	if err != nil {
		return DepartmentList{}, err
	}
	if t.Restricted {
		return DepartmentList{}, errcode.New(errcode.ShareRefusedRestricted, "")
	}
	active, err := s.directory.Active(ctx, id.TenantID)
	if err != nil {
		return DepartmentList{}, err
	}
	if _, ok := active[departmentID]; !ok {
		return DepartmentList{}, errcode.New(errcode.DepartmentNotActive, "")
	}
	return s.change(ctx, id, tenderID, departmentID, lifecycle.EntryShared, s.store.ShareDepartment)
}

func (s *Sharing) Unshare(ctx context.Context, id identity.Identity, tenderID, departmentID uuid.UUID) (DepartmentList, error) {
	if err := s.requireAdmin(id); err != nil {
		return DepartmentList{}, err
	}
	if _, err := s.load(ctx, id, tenderID, access.LevelEdit); err != nil {
		return DepartmentList{}, err
	}
	return s.change(ctx, id, tenderID, departmentID, lifecycle.EntryUnshared, s.store.UnshareDepartment)
}

type shareFn func(ctx context.Context, tenantID, tenderID, departmentID uuid.UUID) (lifecycle.Tender, bool, error)

// change writes the share or its removal with its entry and event. An unchanged
// share answers the current list and writes nothing (§7.1.28 steps 3 to 6).
func (s *Sharing) change(ctx context.Context, id identity.Identity, tenderID, departmentID uuid.UUID, entryType string,
	apply shareFn,
) (DepartmentList, error) {
	var after lifecycle.Tender
	var changed bool
	err := s.tx.RunInTx(ctx, func(ctx context.Context) error {
		cur, err := s.store.GetForUpdate(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		if entryType == lifecycle.EntryShared && cur.Restricted {
			return errcode.New(errcode.ShareRefusedRestricted, "")
		}
		after, changed, err = apply(ctx, id.TenantID, tenderID, departmentID)
		if errors.Is(err, lifecycle.ErrShareLimit) {
			return errcode.New(errcode.ShareLimitReached, "")
		}
		if err != nil || !changed {
			return err
		}
		e, err := s.evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: entryType,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID,
			Payload: map[string]any{"tender_id": tenderID, "department_id": departmentID, "departments_version": after.DepartmentsVersion},
		})
		if err != nil {
			return err
		}
		working, err := s.store.WorkingDepartments(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		return s.outbox.Enqueue(ctx, port.Event{
			Type: "TenderDepartmentsChanged", TenantID: id.TenantID, OrderingKey: tenderID, Subject: tenderID.String(),
			Payload: lifecycle.DepartmentsEvent(after, working, e.Seq),
		})
	})
	if err != nil {
		return DepartmentList{}, err
	}
	if changed {
		s.setSecurityEpoch(ctx, id.TenantID, tenderID)
	}
	t, err := s.store.Get(ctx, id.TenantID, tenderID)
	if err != nil {
		return DepartmentList{}, err
	}
	return s.list(ctx, t)
}

func (s *Sharing) list(ctx context.Context, t lifecycle.Tender) (DepartmentList, error) {
	working, err := s.store.WorkingDepartments(ctx, t.TenantID, t.ID)
	if err != nil {
		return DepartmentList{}, err
	}
	names := s.directory.Names(ctx, t.TenantID)
	items := lifecycle.Departments(working, t.SharedDepartmentIDs)
	for i := range items {
		if n, ok := names[items[i].ID]; ok {
			items[i].Name = &n
		}
	}
	return DepartmentList{Version: t.DepartmentsVersion, Items: items}, nil
}

// setSecurityEpoch makes dashboard items built before this change stale (§11.2).
func (s *Sharing) setSecurityEpoch(ctx context.Context, tenantID, tenderID uuid.UUID) {
	key := "tnd:dashx:" + tenantID.String() + ":" + tenderID.String()
	s.cache.Set(ctx, key, []byte(strconv.FormatInt(s.now().UnixMilli(), 10)), securityEpochTTL)
}

func (s *Sharing) requireAdmin(id identity.Identity) error {
	if !id.HasRole(identity.RoleTenderAdmin) && !id.IsTenantAdmin() {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

func (s *Sharing) load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level) (lifecycle.Tender, error) {
	t, err := s.store.Get(ctx, id.TenantID, tenderID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return t, notFound()
	}
	if err != nil {
		return t, err
	}
	return t, s.access.Standing(ctx, id, t, need, need == access.LevelEdit)
}
