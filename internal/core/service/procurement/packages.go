// Package procurement holds the use cases of the Procurement module (LLD §7.5).
package procurement

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type PackageDeps struct {
	Tx          port.Transactor
	Store       portproc.PackageStore
	Issues      portproc.VendorIssues
	Tenders     portlc.TenderAccess
	SysDepts    port.SystemDepartments
	Departments port.DepartmentDirectory
	Profiles    port.ProfileSource
	Stages      portlc.ServiceStages
	Invitations portproc.InvitationEffects
	Evidence    port.EvidenceLog
	Writes      *write.Runner
}

// Packages creates, changes and reads the Packages of a Tender (§7.5.1).
type Packages struct {
	d     PackageDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewPackages(d PackageDeps) *Packages {
	return &Packages{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

const (
	resultPackage = "package"
	// insertTries bounds the retries of a creation whose ordinal a concurrent creation took (§7.5.1 step 4).
	insertTries = 3
	// rolePackageList is the profile role that names the package list Deliverable (§7.4.13 step 32).
	rolePackageList = "package_list"
)

// List reads a page of the Tender's Packages in package-list order and reports whether more follow.
func (s *Packages) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portproc.PackageFilter) ([]procurement.Package, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	limit := f.Limit
	f.Limit++
	page, err := s.d.Store.List(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(page) > limit
	if more {
		page = page[:limit]
	}
	return page, more, nil
}

// Get reads one Package with its counts and every issue sent to its vendors.
func (s *Packages) Get(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID) (procurement.Package, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return procurement.Package{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, packageID)
}

// Create adds a Package at the next free position. A repeated key answers the first Package before any check.
func (s *Packages) Create(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in procurement.NewPackage) (
	procurement.Package, bool, error,
) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return procurement.Package{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	t, err := s.writable(ctx, id, tenderID)
	if err != nil {
		return procurement.Package{}, false, err
	}
	if err := s.references(ctx, id.TenantID, tenderID, &in.OwningDepartmentID, in.SectionID); err != nil {
		return procurement.Package{}, false, err
	}
	packageID := s.newID()
	start, err := s.packageStage(ctx, id, t, packageID, procurement.CausePackageCreated)
	if err != nil {
		return procurement.Package{}, false, err
	}
	for try := 1; ; try++ {
		res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
			return s.insert(ctx, id, tenderID, packageID, in, start)
		})
		if errors.Is(err, procurement.ErrOrdinalTaken) && try < insertTries {
			continue
		}
		if err != nil {
			return procurement.Package{}, false, err
		}
		got, err := s.read(ctx, id.TenantID, tenderID, res.ID)
		return got, replayed, err
	}
}

// insert locks the Tender, inserts the Package, appends PackageMoved and, after the package list approval, inserts its
// package workflow Stage (§7.5.1 steps 4 to 6 and 12).
func (s *Packages) insert(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, in procurement.NewPackage,
	start *portlc.ServicePlan,
) (idempotency.Result, error) {
	locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if locked.State.Closed() {
		return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
	}
	p, err := s.d.Store.Insert(ctx, packageID, id.TenantID, tenderID, in)
	if errors.Is(err, procurement.ErrPackageLimit) {
		return idempotency.Result{}, errcode.New(errcode.PackageLimitReached, "")
	}
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := s.append(ctx, id, tenderID, procurement.EntryPackageMoved, procurement.MovedFacts(p, "", procurement.PackageDrafting)); err != nil {
		return idempotency.Result{}, err
	}
	if start != nil {
		if err := s.d.Stages.InsertService(ctx, id, tenderID, s.newID(), *start); err != nil {
			return idempotency.Result{}, err
		}
	}
	return idempotency.Result{Status: 201, Type: resultPackage, ID: p.ID}, nil
}

// packageStage plans a Package's package workflow before the transaction that inserts it; nil before the package list
// approval, which starts one for every drafting Package itself (§7.5.1 step 12, §7.5.4 step 8).
func (s *Packages) packageStage(ctx context.Context, id identity.Identity, t lifecycle.Tender, packageID uuid.UUID, cause string) (
	*portlc.ServicePlan, error,
) {
	approved, err := s.packageListApproved(ctx, id.TenantID, t.ID)
	if err != nil || !approved {
		return nil, err
	}
	plan, err := s.d.Stages.PlanService(ctx, id, t, portlc.ServiceStart{
		StageType: lifecycle.StageSubcontractorProcurement, PackageID: &packageID, Cause: cause,
	})
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

// packageListApproved reports whether an approved Deliverable of a Stage-level procurement Stage is the one its pinned
// profile version names package_list.
func (s *Packages) packageListApproved(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	candidates, err := s.d.Store.ApprovedPackageListCandidates(ctx, tenantID, tenderID)
	if err != nil {
		return false, err
	}
	for _, c := range candidates {
		prof, err := s.d.Profiles.Pinned(ctx, tenantID, c.ProfileVersion)
		if err != nil {
			return false, err
		}
		if st, ok := prof.StageType(lifecycle.StageSubcontractorProcurement); ok && st.DeliverableRoles[rolePackageList] == c.Key {
			return true, nil
		}
	}
	return false, nil
}

// Update replaces the named fields of a Package that is not selected or abandoned (§7.5.1 steps 7 to 10).
func (s *Packages) Update(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, version int64, p procurement.Patch) (
	procurement.Package, error,
) {
	if _, err := s.writable(ctx, id, tenderID); err != nil {
		return procurement.Package{}, err
	}
	cur, err := s.read(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return procurement.Package{}, err
	}
	if err := s.guard(cur, version, p); err != nil {
		return procurement.Package{}, err
	}
	if err := s.references(ctx, id.TenantID, tenderID, p.OwningDepartmentID, p.SectionID); err != nil {
		return procurement.Package{}, err
	}
	err = s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		if locked.State.Closed() {
			return errcode.New(errcode.TenderClosed, "")
		}
		row, err := s.d.Store.GetForUpdate(ctx, id.TenantID, tenderID, packageID)
		if err != nil {
			return missing(err)
		}
		if err := s.guard(row, version, p); err != nil {
			return err
		}
		if err := s.d.Store.Update(ctx, id.TenantID, packageID, version, p); errors.Is(err, procurement.ErrNotFound) {
			return staleVersion(row.RecordVersion)
		} else if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return procurement.Package{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, packageID)
}

// guard refuses a Package in a state that takes no update, a stale version, and an issued Package's due date that is
// not in the future (§7.5.1 steps 7 to 9).
func (s *Packages) guard(cur procurement.Package, version int64, p procurement.Patch) error {
	if !cur.State.Editable() {
		return errcode.New(errcode.PackageStateInvalid, "").With("state", string(cur.State))
	}
	if cur.RecordVersion != version {
		return staleVersion(cur.RecordVersion)
	}
	if p.OfferDueAt != nil && cur.State == procurement.PackageIssued && !p.OfferDueAt.After(s.now()) {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "offer_due_at", Message: "is not in the future"})
	}
	return nil
}

// writable admits a Procurement user with edit standing on a Tender that is not closed (§7.5.1 steps 1 and 2).
func (s *Packages) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	sys, err := s.d.SysDepts.Resolve(ctx, id.TenantID)
	if err != nil {
		return lifecycle.Tender{}, err
	}
	if !sys.IsProcurement(id) {
		return lifecycle.Tender{}, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return t, err
	}
	if t.State.Closed() {
		return t, errcode.New(errcode.TenderClosed, "")
	}
	return t, nil
}

// references refuses an owning department that is not an active department of the tenant, and a scope Section that is
// not the Tender's (§7.5.1 step 3).
func (s *Packages) references(ctx context.Context, tenantID, tenderID uuid.UUID, departmentID, sectionID *uuid.UUID) error {
	var bad []errcode.FieldError
	if departmentID != nil {
		active, err := s.d.Departments.Active(ctx, tenantID)
		if err != nil {
			return err
		}
		if _, ok := active[*departmentID]; !ok {
			bad = append(bad, errcode.FieldError{Field: "owning_department_id", Message: "is not an active department of the tenant"})
		}
	}
	if sectionID != nil {
		ok, err := s.d.Store.SectionOfTender(ctx, tenantID, tenderID, *sectionID)
		if err != nil {
			return err
		}
		if !ok {
			bad = append(bad, errcode.FieldError{Field: "section_id", Message: "is not a Section of the Tender"})
		}
	}
	if len(bad) > 0 {
		return errcode.New(errcode.PackageReferenceInvalid, "").WithFields(bad...)
	}
	return nil
}

// read reads a Package with every issue sent to its vendors; another Tender's Package answers PACKAGE_NOT_FOUND.
func (s *Packages) read(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error) {
	p, err := s.d.Store.Get(ctx, tenantID, tenderID, packageID)
	if err != nil {
		return p, missing(err)
	}
	p.Issues, err = s.d.Issues.VendorIssues(ctx, tenantID, packageID)
	return p, err
}

func (s *Packages) append(ctx context.Context, id identity.Identity, tenderID uuid.UUID, entry string, facts map[string]any) error {
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: entry,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	return err
}

func staleVersion(current int64) error {
	return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current)
}

func missing(err error) error {
	if errors.Is(err, procurement.ErrNotFound) {
		return errcode.New(errcode.PackageNotFound, "")
	}
	return err
}
