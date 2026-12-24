package procurement

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// errPkFault is the failure a pkRig injects into one dependency call.
var errPkFault = errors.New("injected dependency failure")

// pkRig is the Packages service over fakes that count every dependency call. The call numbered at fails with
// errPkFault, so a sweep walks each error return of a flow and checks the failure reaches the caller.
type pkRig struct {
	at, steps int

	svc    *Packages
	id     identity.Identity
	tenant uuid.UUID
	tender lifecycle.Tender
	dept   uuid.UUID
	now    time.Time

	pkg         procurement.Package
	list        []procurement.Package
	abandoned   []procurement.Package
	candidates  []portproc.PackageListDeliverable
	plan        portlc.ServicePlan
	activeDept  bool
	sectionOK   bool
	live        bool
	offerMoved  bool
	roundOffers int
	retenderRnd int
	issues      []procurement.Issue
	vendors     []uuid.UUID
	appended    []string
	withdrawn   int
	stageEnds   int
	stageStarts int
	profileBody string
	claims      [][]portproc.PackageRef
	// locked holds the Packages the next row-locked reads answer, in order, before the pkg that follows; lockErr and
	// insertErrs make those calls fail; lockTender is what the Tender row lock reads.
	locked     []procurement.Package
	lockErr    error
	insertErrs []error
	lockTender *lifecycle.Tender
	inserts    int
	findErr    error
	updateErr  error
	closeErr   error
	planErr    error
	loadErr    error
	getErr     error
	vendorErr  error
	inserted   []portlc.ServicePlan
	// listMoves makes every read of the package list find one more candidate than the last.
	listMoves bool
}

func newPkRig(t *testing.T) *pkRig {
	t.Helper()
	tenant, dept := uuid.New(), uuid.New()
	r := &pkRig{
		tenant: tenant, dept: dept, now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), RequestID: "req-1", Roles: []string{identity.RoleTenderAdmin},
			Departments: map[uuid.UUID]identity.Level{dept: identity.LevelApprover}},
		activeDept: true, sectionOK: true, offerMoved: true, retenderRnd: 2,
		profileBody: `{"intake_flow":{"stage_types":{"subcontractor_procurement":{"deliverable_roles":{"package_list":"pl"}}}}}`,
	}
	tenderID := uuid.New()
	r.tender = lifecycle.Tender{ID: tenderID, TenantID: tenant, State: lifecycle.StateSubmitted}
	due := r.now.Add(48 * time.Hour)
	r.pkg = procurement.Package{
		ID: uuid.New(), TenantID: tenant, TenderID: tenderID, Ordinal: 1, Name: "Steel", OwningDepartmentID: dept,
		State: procurement.PackageDrafting, Round: 1, OfferDueAt: &due, RecordVersion: 3,
	}
	r.plan = portlc.ServicePlan{Start: portlc.ServiceStart{StageType: lifecycle.StageVendorBidEvaluation}}
	tx := &pkTx{r: r}
	r.svc = NewPackages(PackageDeps{
		Tx: tx, Store: &pkStore{r: r}, Issues: &pkIssues{r: r}, Tenders: &pkTenders{r: r}, SysDepts: &pkSys{r: r},
		Departments: &pkDepts{r: r}, Profiles: &pkProfiles{r: r}, Stages: &pkStages{r: r}, Invitations: &pkInv{r: r},
		Evidence: &pkEvidence{r: r}, Writes: write.NewRunner(tx, &pkKeys{r: r}),
	})
	r.svc.now = func() time.Time { return r.now }
	r.svc.newID = uuid.New
	return r
}

func (r *pkRig) step() error {
	r.steps++
	if r.steps == r.at {
		return errPkFault
	}
	return nil
}

// pkSweep runs the flow once with every dependency answering, then once more per dependency call with that call failing.
func pkSweep(t *testing.T, build func(t *testing.T) *pkRig, run func(r *pkRig) error) {
	t.Helper()
	clean := build(t)
	require.NoError(t, run(clean), "the flow runs through with every dependency answering")
	total := clean.steps
	require.Positive(t, total)
	for n := 1; n <= total; n++ {
		r := build(t)
		r.at = n
		err := run(r)
		require.ErrorIs(t, err, errPkFault, "dependency call %d of %d fails and the failure reaches the caller", n, total)
	}
}

func pkKey() *write.Key { return &write.Key{Value: "k-1", Fingerprint: "f-1"} }

type pkTx struct{ r *pkRig }

func (x *pkTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	if err := x.r.step(); err != nil {
		return err
	}
	return fn(ctx)
}
func (x *pkTx) RunSerializable(ctx context.Context, fn func(context.Context) error) error {
	return x.RunInTx(ctx, fn)
}
func (x *pkTx) RunInTenantTx(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return x.RunInTx(ctx, fn)
}

type pkKeys struct {
	port.IdempotencyStore
	r *pkRig
}

func (k *pkKeys) Lookup(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
	return nil, k.r.step()
}
func (k *pkKeys) Claim(context.Context, uuid.UUID, string, string, *time.Time) (*idempotency.Record, error) {
	return nil, k.r.step()
}
func (k *pkKeys) Complete(context.Context, uuid.UUID, string, idempotency.Result) error {
	return k.r.step()
}

type pkEvidence struct {
	port.EvidenceLog
	r *pkRig
}

func (e *pkEvidence) Append(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
	if err := e.r.step(); err != nil {
		return evidence.Entry{}, err
	}
	e.r.appended = append(e.r.appended, d.EntryType)
	return evidence.Entry{}, nil
}

type pkSys struct{ r *pkRig }

func (s *pkSys) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{Procurement: s.r.dept}, s.r.step()
}

type pkDepts struct {
	port.DepartmentDirectory
	r *pkRig
}

func (d *pkDepts) Active(context.Context, uuid.UUID) (map[uuid.UUID]string, error) {
	if err := d.r.step(); err != nil {
		return nil, err
	}
	if !d.r.activeDept {
		return map[uuid.UUID]string{}, nil
	}
	return map[uuid.UUID]string{d.r.dept: "Procurement"}, nil
}

type pkProfiles struct {
	port.ProfileSource
	r *pkRig
}

func (p *pkProfiles) Pinned(context.Context, uuid.UUID, string) (profile.Profile, error) {
	if err := p.r.step(); err != nil {
		return profile.Profile{}, err
	}
	return profile.Parse([]byte(p.r.profileBody))
}

type pkIssues struct{ r *pkRig }

func (i *pkIssues) VendorIssues(context.Context, uuid.UUID, uuid.UUID) ([]procurement.Issue, error) {
	return i.r.issues, i.r.step()
}

type pkTenders struct {
	portlc.TenderAccess
	r *pkRig
}

func (x *pkTenders) Load(context.Context, identity.Identity, uuid.UUID, access.Level, bool) (lifecycle.Tender, error) {
	if err := x.r.step(); err != nil {
		return lifecycle.Tender{}, err
	}
	if x.r.loadErr != nil {
		return lifecycle.Tender{}, x.r.loadErr
	}
	return x.r.tender, nil
}
func (x *pkTenders) Lock(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
	if err := x.r.step(); err != nil {
		return lifecycle.Tender{}, err
	}
	if x.r.lockTender != nil {
		return *x.r.lockTender, nil
	}
	return x.r.tender, nil
}

type pkStages struct {
	portlc.ServiceStages
	r *pkRig
}

func (s *pkStages) PlanService(context.Context, identity.Identity, lifecycle.Tender, portlc.ServiceStart) (portlc.ServicePlan, error) {
	if s.r.planErr != nil {
		return portlc.ServicePlan{}, s.r.planErr
	}
	return s.r.plan, s.r.step()
}
func (s *pkStages) InsertService(_ context.Context, _ identity.Identity, _ uuid.UUID, _ uuid.UUID, p portlc.ServicePlan) error {
	s.r.inserted = append(s.r.inserted, p)
	s.r.stageStarts++
	return s.r.step()
}
func (s *pkStages) EndPackageStages(context.Context, identity.Identity, uuid.UUID, uuid.UUID, map[string]string, string) error {
	s.r.stageEnds++
	return s.r.step()
}

type pkInv struct {
	portproc.InvitationEffects
	r *pkRig
}

func (i *pkInv) WithdrawOpen(context.Context, evidence.Actor, string, uuid.UUID, uuid.UUID, []uuid.UUID) error {
	i.r.withdrawn++
	return i.r.step()
}
func (i *pkInv) WithdrawSelected(context.Context, evidence.Actor, string, uuid.UUID, uuid.UUID, uuid.UUID, int, string) error {
	i.r.withdrawn++
	return i.r.step()
}
func (i *pkInv) IssueVendors(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int, []uuid.UUID) ([]uuid.UUID, error) {
	return i.r.vendors, i.r.step()
}
func (i *pkInv) RecordVendors(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, []uuid.UUID) ([]uuid.UUID, error) {
	return i.r.vendors, i.r.step()
}
func (i *pkInv) MarkIssued(context.Context, uuid.UUID, uuid.UUID, int, []uuid.UUID, uuid.UUID) error {
	return i.r.step()
}
func (i *pkInv) CloseRound(context.Context, evidence.Actor, uuid.UUID, uuid.UUID, uuid.UUID, int) error {
	return i.r.step()
}
func (i *pkInv) RoundOffers(context.Context, uuid.UUID, uuid.UUID, int) (int, error) {
	return i.r.roundOffers, i.r.step()
}
func (i *pkInv) CheckSelectable(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int, uuid.UUID) error {
	return i.r.step()
}
func (i *pkInv) Select(context.Context, uuid.UUID, uuid.UUID, int, uuid.UUID, time.Time) error {
	return i.r.step()
}
func (i *pkInv) CheckVendor(context.Context, uuid.UUID, uuid.UUID) error {
	if i.r.vendorErr != nil {
		return i.r.vendorErr
	}
	return i.r.step()
}
func (i *pkInv) OfferArrived(context.Context, evidence.Actor, string, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	return i.r.offerMoved, i.r.step()
}

type pkStore struct {
	portproc.PackageStore
	r *pkRig
}

func (s *pkStore) List(context.Context, uuid.UUID, uuid.UUID, portproc.PackageFilter) ([]procurement.Package, error) {
	return s.r.list, s.r.step()
}
func (s *pkStore) read() (procurement.Package, error) {
	if err := s.r.step(); err != nil {
		return procurement.Package{}, err
	}
	return s.r.pkg, nil
}
func (s *pkStore) Get(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (procurement.Package, error) {
	if s.r.getErr != nil {
		return procurement.Package{}, s.r.getErr
	}
	return s.read()
}
func (s *pkStore) GetForUpdate(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (procurement.Package, error) {
	if s.r.lockErr != nil {
		return procurement.Package{}, s.r.lockErr
	}
	if len(s.r.locked) > 0 {
		next := s.r.locked[0]
		s.r.locked = s.r.locked[1:]
		if err := s.r.step(); err != nil {
			return procurement.Package{}, err
		}
		return next, nil
	}
	return s.read()
}
func (s *pkStore) Find(context.Context, uuid.UUID, uuid.UUID) (procurement.Package, error) {
	if s.r.findErr != nil {
		return procurement.Package{}, s.r.findErr
	}
	return s.read()
}
func (s *pkStore) Insert(_ context.Context, id, _, _ uuid.UUID, in procurement.NewPackage) (procurement.Package, error) {
	if err := s.r.step(); err != nil {
		return procurement.Package{}, err
	}
	s.r.inserts++
	if len(s.r.insertErrs) > 0 {
		err := s.r.insertErrs[0]
		s.r.insertErrs = s.r.insertErrs[1:]
		return procurement.Package{}, err
	}
	p := s.r.pkg
	p.ID, p.Name = id, in.Name
	return p, nil
}
func (s *pkStore) Update(context.Context, uuid.UUID, uuid.UUID, int64, procurement.Patch) error {
	if s.r.updateErr != nil {
		return s.r.updateErr
	}
	return s.r.step()
}
func (s *pkStore) SectionOfTender(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error) {
	return s.r.sectionOK, s.r.step()
}
func (s *pkStore) ApprovedPackageListCandidates(context.Context, uuid.UUID, uuid.UUID) ([]portproc.PackageListDeliverable, error) {
	if s.r.listMoves {
		s.r.candidates = append(s.r.candidates[:len(s.r.candidates):len(s.r.candidates)], portproc.PackageListDeliverable{})
	}
	return s.r.candidates, s.r.step()
}
func (s *pkStore) Abandon(context.Context, uuid.UUID, uuid.UUID) error { return s.r.step() }
func (s *pkStore) AbandonOpenOnClose(context.Context, uuid.UUID, uuid.UUID) ([]procurement.Package, error) {
	return s.r.abandoned, s.r.step()
}
func (s *pkStore) MoveToIssued(context.Context, uuid.UUID, uuid.UUID) error { return s.r.step() }
func (s *pkStore) Retender(context.Context, uuid.UUID, uuid.UUID, *time.Time) (int, error) {
	return s.r.retenderRnd, s.r.step()
}
func (s *pkStore) Close(context.Context, uuid.UUID, uuid.UUID) error {
	if s.r.closeErr != nil {
		return s.r.closeErr
	}
	return s.r.step()
}
func (s *pkStore) MoveToEvaluation(context.Context, uuid.UUID, uuid.UUID) error {
	return s.r.step()
}
func (s *pkStore) MoveToSelected(context.Context, uuid.UUID, uuid.UUID) error { return s.r.step() }
func (s *pkStore) HasLiveStage(context.Context, uuid.UUID, uuid.UUID, string) (bool, error) {
	return s.r.live, s.r.step()
}

// claim answers the next page of Packages a deadline job claimed; an empty page ends the job.
func (s *pkStore) claim() ([]portproc.PackageRef, error) {
	if err := s.r.step(); err != nil {
		return nil, err
	}
	if len(s.r.claims) == 0 {
		return nil, nil
	}
	page := s.r.claims[0]
	s.r.claims = s.r.claims[1:]
	return page, nil
}
func (s *pkStore) ClaimCloses(context.Context, int, time.Duration) ([]portproc.PackageRef, error) {
	return s.claim()
}
func (s *pkStore) ClaimReminders(context.Context, time.Time, time.Time, int, time.Duration) ([]portproc.PackageRef, error) {
	return s.claim()
}

func TestPackagesReadsPassOnADependencyFailure(t *testing.T) {
	pkSweep(t, newPkRig, func(r *pkRig) error {
		r.list = []procurement.Package{r.pkg}
		_, _, err := r.svc.List(context.Background(), r.id, r.tender.ID, portproc.PackageFilter{Limit: 5})
		return err
	})
	pkSweep(t, newPkRig, func(r *pkRig) error {
		_, err := r.svc.Get(context.Background(), r.id, r.tender.ID, r.pkg.ID)
		return err
	})
}

func TestPackagesListReportsMoreWhenAnotherPageFollows(t *testing.T) {
	r := newPkRig(t)
	r.list = []procurement.Package{r.pkg, r.pkg, r.pkg}

	page, more, err := r.svc.List(context.Background(), r.id, r.tender.ID, portproc.PackageFilter{Limit: 2})

	require.NoError(t, err)
	assert.Len(t, page, 2, "§7.5.1 a page holds its limit")
	assert.True(t, more, "§7.5.1 a further Package follows")
}

func TestPackagesCreatePassesOnADependencyFailure(t *testing.T) {
	approved := func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.candidates = []portproc.PackageListDeliverable{{Key: "other", ProfileVersion: "v1"}, {Key: "pl", ProfileVersion: "v1"}}
		return r
	}
	for name, build := range map[string]func(*testing.T) *pkRig{"before the package list approval": newPkRig, "after the package list approval": approved} {
		t.Run(name, func(t *testing.T) {
			pkSweep(t, build, func(r *pkRig) error {
				sec := uuid.New()
				_, _, err := r.svc.Create(context.Background(), r.id, pkKey(), r.tender.ID,
					procurement.NewPackage{Name: "Steel", OwningDepartmentID: r.dept, SectionID: &sec})
				return err
			})
		})
	}
}

func TestPackagesCreateStartsAPackageStageOnlyAfterThePackageListApproval(t *testing.T) {
	r := newPkRig(t)
	r.candidates = []portproc.PackageListDeliverable{{Key: "pl", ProfileVersion: "v1"}}

	_, _, err := r.svc.Create(context.Background(), r.id, pkKey(), r.tender.ID, procurement.NewPackage{Name: "Steel", OwningDepartmentID: r.dept})

	require.NoError(t, err)
	assert.Equal(t, 1, r.stageStarts, "§7.5.1 step 12 a Package created after the approval starts its package workflow Stage")
}

func TestPackagesCreateRetriesAnOrdinalAConcurrentCreationTookAndGivesUpAfterThreeTries(t *testing.T) {
	in := procurement.NewPackage{Name: "Steel", OwningDepartmentID: uuid.Nil}
	t.Run("a second try succeeds", func(t *testing.T) {
		r := newPkRig(t)
		r.insertErrs = []error{procurement.ErrOrdinalTaken}
		in.OwningDepartmentID = r.dept

		_, _, err := r.svc.Create(context.Background(), r.id, pkKey(), r.tender.ID, in)

		require.NoError(t, err)
		assert.Equal(t, 2, r.inserts, "§7.5.1 step 4 the creation retries the next ordinal")
	})
	t.Run("the third try fails too", func(t *testing.T) {
		r := newPkRig(t)
		r.insertErrs = []error{procurement.ErrOrdinalTaken, procurement.ErrOrdinalTaken, procurement.ErrOrdinalTaken}
		in.OwningDepartmentID = r.dept

		_, _, err := r.svc.Create(context.Background(), r.id, pkKey(), r.tender.ID, in)

		require.ErrorIs(t, err, procurement.ErrOrdinalTaken, "§7.5.1 step 4 the retries are bounded")
		assert.Equal(t, 3, r.inserts)
	})
}

func TestPackagesCreateGivesUpWhenThePackageListKeepsMoving(t *testing.T) {
	r := newPkRig(t)
	r.listMoves = true

	_, _, err := r.svc.Create(context.Background(), r.id, pkKey(), r.tender.ID, procurement.NewPackage{Name: "Steel", OwningDepartmentID: r.dept})

	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "the plans made again are bounded (§7.5.1 step 12)")
	assert.Zero(t, r.inserts)
}

func TestPackagesWritesRefuseATenderThatClosedUnderTheRowLock(t *testing.T) {
	closed := lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateLost}
	t.Run("a creation", func(t *testing.T) {
		r := newPkRig(t)
		r.lockTender = &closed

		_, _, err := r.svc.Create(context.Background(), r.id, pkKey(), r.tender.ID, procurement.NewPackage{Name: "Steel", OwningDepartmentID: r.dept})

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.TenderClosed, e.Code, "§7.5.1 step 4 the lock reads the Tender closed")
	})
	t.Run("an update", func(t *testing.T) {
		r := newPkRig(t)
		r.lockTender = &closed
		name := "Steel B"

		_, err := r.svc.Update(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, procurement.Patch{Name: &name})

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.TenderClosed, e.Code, "§7.5.1 step 10 the lock reads the Tender closed")
	})
}

func TestPackagesUpdateRechecksThePackageUnderTheRowLock(t *testing.T) {
	name := "Steel B"
	t.Run("a Package that went missing", func(t *testing.T) {
		r := newPkRig(t)
		r.lockErr = procurement.ErrNotFound

		_, err := r.svc.Update(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, procurement.Patch{Name: &name})

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.PackageNotFound, e.Code, "§7.5.1 step 10")
	})
	t.Run("a write that matches no row", func(t *testing.T) {
		r := newPkRig(t)
		r.updateErr = procurement.ErrNotFound

		_, err := r.svc.Update(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, procurement.Patch{Name: &name})

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "§7.5.1 step 10 a write that matches no row reports the current version")
	})
	t.Run("a Package another request changed", func(t *testing.T) {
		r := newPkRig(t)
		changed := r.pkg
		changed.RecordVersion++
		r.locked = []procurement.Package{changed}

		_, err := r.svc.Update(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, procurement.Patch{Name: &name})

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "§7.5.1 step 9 a stale version is refused under the lock")
		assert.EqualValues(t, changed.RecordVersion, e.Extensions["current_record_version"])
	})
}

func TestPackagesUpdatePassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, newPkRig, func(r *pkRig) error {
		sec, name := uuid.New(), "Steel B"
		_, err := r.svc.Update(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion,
			procurement.Patch{Name: &name, OwningDepartmentID: &r.dept, SectionID: &sec})
		return err
	})
}
