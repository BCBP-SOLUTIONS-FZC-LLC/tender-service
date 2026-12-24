package commercial

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// errIvFault is the failure an ivRig injects into one dependency call.
var errIvFault = errors.New("injected dependency failure")

// ivRig is the Invitations service over fakes that count every dependency call. The call numbered at fails with
// errIvFault, so a sweep walks each error return of a flow and checks the failure reaches the caller.
type ivRig struct {
	at, steps int

	svc    *Invitations
	id     identity.Identity
	tenant uuid.UUID
	tender lifecycle.Tender
	dept   uuid.UUID
	now    time.Time

	pkg        procurement.Package
	inv        commercial.Invitation
	doc        documents.Version
	vendor     commercial.Vendor
	listed     []commercial.Invitation
	history    []commercial.HistoryItem
	closed     []commercial.Invitation
	withdrawn  []commercial.Invitation
	arrivedTo  commercial.InvitationStatus
	roundCount int
	appended   []string
	storeErr   map[string]error
}

func newIvRig(t *testing.T) *ivRig {
	t.Helper()
	tenant, dept, tenderID := uuid.New(), uuid.New(), uuid.New()
	due := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	r := &ivRig{
		tenant: tenant, dept: dept, now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), storeErr: map[string]error{},
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), RequestID: "req-1",
			Departments: map[uuid.UUID]identity.Level{dept: identity.LevelApprover}},
		tender:    lifecycle.Tender{ID: tenderID, TenantID: tenant, State: lifecycle.StateSubmitted},
		arrivedTo: commercial.InvitationOfferReceived,
	}
	packageID := uuid.New()
	r.pkg = procurement.Package{ID: packageID, TenantID: tenant, TenderID: tenderID, State: procurement.PackageIssued, Round: 1, OfferDueAt: &due}
	issued := uuid.New()
	r.inv = commercial.Invitation{
		ID: uuid.New(), TenantID: tenant, PackageID: packageID, VendorID: uuid.New(), Round: 1, Status: commercial.InvitationInvited,
		IssuedSubmissionID: &issued, RecordVersion: 4,
	}
	r.doc = documents.Version{PackageID: &packageID, VendorID: &r.inv.VendorID, ReceivedAt: due.Add(-time.Hour), ScanState: documents.ScanClean}
	r.vendor = commercial.Vendor{ID: r.inv.VendorID, Name: "Vendor"}
	tx := &ivTx{r: r}
	r.svc = NewInvitations(InvitationDeps{
		Tx: tx, Store: &ivStore{r: r}, Packages: &ivPackages{r: r}, Documents: &ivDocs{r: r}, Tenders: &ivTenders{r: r}, SysDepts: &ivSys{r: r},
		Evidence: &ivEvidence{r: r}, Writes: write.NewRunner(tx, &ivKeys{r: r}),
	})
	r.svc.now = func() time.Time { return r.now }
	r.svc.newID = uuid.New
	return r
}

func (r *ivRig) step() error {
	r.steps++
	if r.steps == r.at {
		return errIvFault
	}
	return nil
}

// stored answers the error a test set for the named store call, before the call counts.
func (r *ivRig) stored(call string) error { return r.storeErr[call] }

// ivSweep runs the flow once with every dependency answering, then once more per dependency call with that call failing.
func ivSweep(t *testing.T, build func(t *testing.T) *ivRig, run func(r *ivRig) error) {
	t.Helper()
	clean := build(t)
	require.NoError(t, run(clean), "the flow runs through with every dependency answering")
	total := clean.steps
	require.Positive(t, total)
	for n := 1; n <= total; n++ {
		r := build(t)
		r.at = n
		require.ErrorIs(t, run(r), errIvFault, "dependency call %d of %d fails and the failure reaches the caller", n, total)
	}
}

func ivKey() *write.Key { return &write.Key{Value: "k-1", Fingerprint: "f-1"} }

type ivTx struct{ r *ivRig }

func (x *ivTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	if err := x.r.step(); err != nil {
		return err
	}
	return fn(ctx)
}
func (x *ivTx) RunSerializable(ctx context.Context, fn func(context.Context) error) error {
	return x.RunInTx(ctx, fn)
}
func (x *ivTx) RunInTenantTx(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return x.RunInTx(ctx, fn)
}

type ivKeys struct {
	port.IdempotencyStore
	r *ivRig
}

func (k *ivKeys) Lookup(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
	return nil, k.r.step()
}
func (k *ivKeys) Claim(context.Context, uuid.UUID, string, string, *time.Time) (*idempotency.Record, error) {
	return nil, k.r.step()
}
func (k *ivKeys) Complete(context.Context, uuid.UUID, string, idempotency.Result) error {
	return k.r.step()
}

type ivEvidence struct {
	port.EvidenceLog
	r *ivRig
}

func (e *ivEvidence) Append(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
	if err := e.r.step(); err != nil {
		return evidence.Entry{}, err
	}
	e.r.appended = append(e.r.appended, d.EntryType)
	return evidence.Entry{}, nil
}

type ivSys struct{ r *ivRig }

func (s *ivSys) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{Procurement: s.r.dept}, s.r.step()
}

type ivDocs struct{ r *ivRig }

func (d *ivDocs) Get(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
	if err := d.r.stored("doc"); err != nil {
		return documents.Version{}, err
	}
	return d.r.doc, d.r.step()
}

func (d *ivDocs) LockCitable(context.Context, uuid.UUID, []uuid.UUID) error {
	if err := d.r.stored("lock doc"); err != nil {
		return err
	}
	return d.r.step()
}

type ivTenders struct {
	portlc.TenderAccess
	r *ivRig
}

func (x *ivTenders) Load(context.Context, identity.Identity, uuid.UUID, access.Level, bool) (lifecycle.Tender, error) {
	return x.r.tender, x.r.step()
}
func (x *ivTenders) Lock(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
	return x.r.tender, x.r.step()
}
func (x *ivTenders) RequireTenderBDOrAdmin(context.Context, identity.Identity) error {
	return x.r.step()
}
func (x *ivTenders) VisibleRestricted(_ context.Context, _ identity.Identity, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		out[id] = false
	}
	return out, x.r.step()
}

type ivPackages struct {
	portproc.PackageStore
	r *ivRig
}

func (p *ivPackages) Get(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (procurement.Package, error) {
	if err := p.r.stored("package"); err != nil {
		return procurement.Package{}, err
	}
	return p.r.pkg, p.r.step()
}
func (p *ivPackages) GetForUpdate(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (procurement.Package, error) {
	if err := p.r.stored("package"); err != nil {
		return procurement.Package{}, err
	}
	return p.r.pkg, p.r.step()
}

type ivStore struct {
	portcomm.InvitationStore
	r *ivRig
}

func (s *ivStore) ListInvitations(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, portcomm.InvitationFilter) ([]commercial.Invitation, error) {
	return s.r.listed, s.r.step()
}
func (s *ivStore) GetInvitation(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (commercial.Invitation, error) {
	if err := s.r.stored("get"); err != nil {
		return commercial.Invitation{}, err
	}
	return s.r.inv, s.r.step()
}
func (s *ivStore) LockInvitation(context.Context, uuid.UUID, uuid.UUID) (commercial.Invitation, error) {
	if err := s.r.stored("lock"); err != nil {
		return commercial.Invitation{}, err
	}
	return s.r.inv, s.r.step()
}
func (s *ivStore) InsertInvitation(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, int) error {
	if err := s.r.stored("insert"); err != nil {
		return err
	}
	return s.r.step()
}
func (s *ivStore) DeleteInvitation(context.Context, uuid.UUID, uuid.UUID) error {
	if err := s.r.stored("delete"); err != nil {
		return err
	}
	return s.r.step()
}
func (s *ivStore) SetInvitationStatus(context.Context, uuid.UUID, uuid.UUID, int64, commercial.InvitationStatus, *string) error {
	return s.r.step()
}
func (s *ivStore) SetInvitationOffer(context.Context, uuid.UUID, uuid.UUID, int64, string, string) error {
	return s.r.step()
}
func (s *ivStore) WithdrawOpenInvitations(context.Context, uuid.UUID, []uuid.UUID) ([]commercial.Invitation, error) {
	return s.r.withdrawn, s.r.step()
}
func (s *ivStore) SetInvitationsIssued(context.Context, uuid.UUID, uuid.UUID, int, []uuid.UUID, uuid.UUID) error {
	return s.r.step()
}
func (s *ivStore) WithdrawSelectedInvitation(context.Context, uuid.UUID, uuid.UUID, int, string) (commercial.Invitation, error) {
	if err := s.r.stored("withdrawSelected"); err != nil {
		return commercial.Invitation{}, err
	}
	return s.r.inv, s.r.step()
}
func (s *ivStore) SelectInvitation(context.Context, uuid.UUID, uuid.UUID, int, uuid.UUID, time.Time) error {
	if err := s.r.stored("select"); err != nil {
		return err
	}
	return s.r.step()
}
func (s *ivStore) SetRoundNoResponse(context.Context, uuid.UUID, uuid.UUID, int) ([]commercial.Invitation, error) {
	return s.r.closed, s.r.step()
}
func (s *ivStore) CountRoundOffers(context.Context, uuid.UUID, uuid.UUID, int) (int, error) {
	return s.r.roundCount, s.r.step()
}
func (s *ivStore) MarkOfferArrived(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time) (commercial.Invitation, commercial.InvitationStatus, error) {
	if err := s.r.stored("arrived"); err != nil {
		return commercial.Invitation{}, "", err
	}
	return s.r.inv, s.r.arrivedTo, s.r.step()
}
func (s *ivStore) Vendor(context.Context, uuid.UUID, uuid.UUID) (commercial.Vendor, error) {
	if err := s.r.stored("vendor"); err != nil {
		return commercial.Vendor{}, err
	}
	return s.r.vendor, s.r.step()
}
func (s *ivStore) VendorHistory(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID, int) ([]commercial.HistoryItem, error) {
	return s.r.history, s.r.step()
}

func ivCode(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "want a coded error, got %v", err)
	return e.Code
}

func TestInvitationsListPassesOnADependencyFailure(t *testing.T) {
	ivSweep(t, newIvRig, func(r *ivRig) error {
		r.listed = []commercial.Invitation{r.inv, r.inv, r.inv}
		got, more, err := r.svc.List(context.Background(), r.id, r.tender.ID, r.pkg.ID, portcomm.InvitationFilter{Limit: 2})
		if err == nil {
			assert.Len(t, got, 2, "§7.6.2 a page holds its limit")
			assert.True(t, more, "§7.6.2 a further invitation follows")
		}
		return err
	})
}

func TestInvitationsCreatePassesOnADependencyFailure(t *testing.T) {
	ivSweep(t, newIvRig, func(r *ivRig) error {
		_, _, err := r.svc.Create(context.Background(), r.id, ivKey(), r.tender.ID, r.pkg.ID, r.vendor.ID)
		return err
	})
}

func TestInvitationsCreateRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(r *ivRig)
		code  errcode.Code
	}{
		{name: "a vendor the tenant does not hold", setup: func(r *ivRig) { r.storeErr["vendor"] = commercial.ErrNotFound }, code: errcode.VendorNotFound},
		{name: "an archived vendor", setup: func(r *ivRig) { r.vendor.Archived = true }, code: errcode.VendorArchived},
		{name: "a Package that is not open to invitations", setup: func(r *ivRig) { r.pkg.State = procurement.PackageSelected },
			code: errcode.PackageStateInvalid},
		{name: "a Package that does not exist", setup: func(r *ivRig) { r.storeErr["package"] = procurement.ErrNotFound }, code: errcode.PackageNotFound},
		{name: "a vendor already on the round's list", setup: func(r *ivRig) { r.storeErr["insert"] = commercial.ErrDuplicateInvitation },
			code: errcode.DuplicateInvitation},
		{name: "a caller outside Procurement", setup: func(r *ivRig) { r.id.Departments = nil }, code: errcode.RoleInsufficient},
		{name: "a closed Tender", setup: func(r *ivRig) { r.tender.State = lifecycle.StateLost }, code: errcode.TenderClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newIvRig(t)
			tt.setup(r)

			_, _, err := r.svc.Create(context.Background(), r.id, ivKey(), r.tender.ID, r.pkg.ID, r.vendor.ID)

			assert.Equal(t, tt.code, ivCode(t, err), "§7.6.2 steps 1 to 5")
		})
	}
}

func TestInvitationsRemovePassesOnADependencyFailure(t *testing.T) {
	ivSweep(t, newIvRig, func(r *ivRig) error {
		return r.svc.Remove(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID)
	})
}

func TestInvitationsRemoveRefusals(t *testing.T) {
	t.Run("an invitation that is no longer removable", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["delete"] = commercial.ErrNotFound

		err := r.svc.Remove(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID)

		assert.Equal(t, errcode.InvitationNotRemovable, ivCode(t, err), "§7.6.2 step 6")
	})
	t.Run("an invitation of another Package", func(t *testing.T) {
		r := newIvRig(t)
		r.inv.PackageID = uuid.New()

		err := r.svc.Remove(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID)

		assert.Equal(t, errcode.InvitationNotFound, ivCode(t, err), "§10.2 an invitation of another Package is not found")
	})
	t.Run("an invitation that does not exist", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["lock"] = commercial.ErrNotFound

		err := r.svc.Remove(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID)

		assert.Equal(t, errcode.InvitationNotFound, ivCode(t, err), "§10.2")
	})
	t.Run("a Package that does not exist", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["package"] = procurement.ErrNotFound

		err := r.svc.Remove(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID)

		assert.Equal(t, errcode.InvitationNotFound, ivCode(t, err), "§10.2 a Package of another Tender answers INVITATION_NOT_FOUND")
	})
}

func TestInvitationsSetOfferPassesOnADependencyFailure(t *testing.T) {
	ivSweep(t, newIvRig, func(r *ivRig) error {
		_, err := r.svc.SetOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID, r.inv.RecordVersion, "1200.50", "USD")
		return err
	})
}

func TestInvitationsSetOfferRefusals(t *testing.T) {
	selected := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		setup    func(r *ivRig)
		amount   string
		currency string
		bump     int64
		code     errcode.Code
	}{
		{name: "an amount of zero", setup: func(r *ivRig) {}, amount: "0", currency: "USD", code: errcode.OfferAmountInvalid},
		{name: "a currency that is not one", setup: func(r *ivRig) {}, amount: "10", currency: "dollars", code: errcode.OfferAmountInvalid},
		{name: "a selected invitation", setup: func(r *ivRig) { r.inv.SelectedAt = &selected }, amount: "10", currency: "USD", code: errcode.InvitationSelected},
		{name: "an invitation of an earlier round", setup: func(r *ivRig) { r.inv.Round = 0 }, amount: "10", currency: "USD", code: errcode.InvitationStateInvalid},
		{name: "a withdrawn invitation", setup: func(r *ivRig) { r.inv.Status = commercial.InvitationWithdrawn }, amount: "10", currency: "USD",
			code: errcode.InvitationStateInvalid},
		{name: "a stale version", setup: func(r *ivRig) {}, amount: "10", currency: "USD", bump: 1, code: errcode.OptimisticLockConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newIvRig(t)
			tt.setup(r)

			_, err := r.svc.SetOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID, r.inv.RecordVersion+tt.bump, tt.amount, tt.currency)

			assert.Equal(t, tt.code, ivCode(t, err), "§7.6.2 step 8")
		})
	}
}

func TestInvitationsSetStatusPassesOnADependencyFailure(t *testing.T) {
	t.Run("an offer received after the due date", func(t *testing.T) {
		ivSweep(t, func(t *testing.T) *ivRig {
			r := newIvRig(t)
			r.doc.ReceivedAt = r.pkg.OfferDueAt.Add(time.Hour)
			return r
		}, func(r *ivRig) error {
			doc := uuid.New()
			_, err := r.svc.SetStatus(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID, r.inv.RecordVersion,
				StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc})
			return err
		})
	})
	t.Run("a withdrawal", func(t *testing.T) {
		ivSweep(t, newIvRig, func(r *ivRig) error {
			reason := "vendor_withdrew"
			_, err := r.svc.SetStatus(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID, r.inv.RecordVersion,
				StatusChange{To: commercial.InvitationWithdrawn, WithdrawnReason: &reason})
			return err
		})
	})
}

func TestInvitationsSetStatusRefusals(t *testing.T) {
	selected := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	doc := uuid.New()
	other := uuid.New()
	tests := []struct {
		name  string
		setup func(r *ivRig)
		in    StatusChange
		bump  int64
		code  errcode.Code
	}{
		{name: "a selected invitation", setup: func(r *ivRig) { r.inv.SelectedAt = &selected },
			in: StatusChange{To: commercial.InvitationAcknowledged}, code: errcode.InvitationSelected},
		{name: "a move the route does not make", setup: func(r *ivRig) { r.inv.Status = commercial.InvitationDeclined },
			in: StatusChange{To: commercial.InvitationAcknowledged}, code: errcode.InvitationStateInvalid},
		{name: "a move before the Package is issued", setup: func(r *ivRig) { r.inv.IssuedSubmissionID = nil },
			in: StatusChange{To: commercial.InvitationAcknowledged}, code: errcode.InvitationStateInvalid},
		{name: "a stale version", setup: func(r *ivRig) {}, in: StatusChange{To: commercial.InvitationAcknowledged}, bump: 1, code: errcode.OptimisticLockConflict},
		{name: "an offer without a document", setup: func(r *ivRig) {}, in: StatusChange{To: commercial.InvitationOfferReceived},
			code: errcode.DocumentReferenceInvalid},
		{name: "an offer document that does not exist", setup: func(r *ivRig) { r.storeErr["doc"] = documents.ErrNotFound },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.DocumentReferenceInvalid},
		{name: "an invitation of an earlier round", setup: func(r *ivRig) { r.pkg.Round = 2 },
			in: StatusChange{To: commercial.InvitationAcknowledged}, code: errcode.InvitationStateInvalid},
		{name: "a withdrawal in an earlier round", setup: func(r *ivRig) { r.pkg.Round = 2 },
			in: StatusChange{To: commercial.InvitationWithdrawn, WithdrawnReason: new("r")}, code: errcode.InvitationStateInvalid},
		{name: "an offer in an earlier round", setup: func(r *ivRig) { r.pkg.Round = 2 },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.InvitationStateInvalid},
		{name: "a selected invitation of an earlier round", setup: func(r *ivRig) { r.pkg.Round, r.inv.SelectedAt = 2, &selected },
			in: StatusChange{To: commercial.InvitationAcknowledged}, code: errcode.InvitationStateInvalid},
		{name: "a deleted offer document", setup: func(r *ivRig) { r.doc.DeletedAt = &selected },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.DocumentReferenceInvalid},
		{name: "a purged offer document", setup: func(r *ivRig) { r.doc.PurgedAt = &selected },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.DocumentReferenceInvalid},
		{name: "an offer document of another vendor", setup: func(r *ivRig) { r.doc.VendorID = &other },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.DocumentReferenceInvalid},
		{name: "an offer document the scan has not cleared", setup: func(r *ivRig) { r.doc.ScanState = documents.ScanPending },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.DocumentScanPending},
		{name: "an offer document blocked before the write", setup: func(r *ivRig) { r.storeErr["lock doc"] = errcode.New(errcode.DocumentBlocked, "") },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.DocumentBlocked},
		{name: "an offer for an invitation that does not exist", setup: func(r *ivRig) { r.storeErr["get"] = commercial.ErrNotFound },
			in: StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}, code: errcode.InvitationNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newIvRig(t)
			tt.setup(r)

			_, err := r.svc.SetStatus(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID, r.inv.RecordVersion+tt.bump, tt.in)

			assert.Equal(t, tt.code, ivCode(t, err), "§7.6.2 steps 9 to 14")
		})
	}
}

func TestInvitationsSetStatusOfALateOfferRecordsLate(t *testing.T) {
	r := newIvRig(t)
	r.doc.ReceivedAt = r.pkg.OfferDueAt.Add(time.Minute)
	doc := uuid.New()

	_, err := r.svc.SetStatus(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.inv.ID, r.inv.RecordVersion,
		StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc})

	require.NoError(t, err)
	assert.Equal(t, []string{commercial.EntryInvitationMoved}, r.appended, "§7.6.2 step 11 the move is recorded once")
}

func TestInvitationsHistoryPassesOnADependencyFailure(t *testing.T) {
	restricted := func(t *testing.T) *ivRig {
		r := newIvRig(t)
		r.id.Departments = nil // a Tender/BD user or Tender Admin, not Procurement
		hidden := commercial.HistoryItem{InvitationID: uuid.New(), TenderID: uuid.New(), TenderRestricted: true}
		open := commercial.HistoryItem{InvitationID: uuid.New(), TenderID: uuid.New()}
		r.history = []commercial.HistoryItem{open, hidden, hidden}
		return r
	}
	ivSweep(t, restricted, func(r *ivRig) error {
		got, next, err := r.svc.History(context.Background(), r.id, r.vendor.ID, nil, 2)
		if err == nil {
			assert.Len(t, got, 1, "§5.2.6.1.6 the restricted Tender without a grant is left out")
			assert.NotNil(t, next, "§5.2.6.1.6 a further page follows")
		}
		return err
	})
}

func TestInvitationsHistoryRefuses(t *testing.T) {
	r := newIvRig(t)
	r.storeErr["vendor"] = commercial.ErrNotFound

	_, _, err := r.svc.History(context.Background(), r.id, r.vendor.ID, nil, 5)

	assert.Equal(t, errcode.VendorNotFound, ivCode(t, err), "§5.2.6.1.6")
}

// finishedKeys answers the key "k" as completed with the resource.
func finishedKeys(t *testing.T, tenant, resource uuid.UUID) *write.Runner {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "f",
		Result: &idempotency.Result{Status: 201, Type: "stored", ID: resource}}, nil)
	return write.NewRunner(tx, keys)
}

func TestReplayOfACompletedKeyChecksAccess(t *testing.T) {
	ctx := context.Background()
	tenant, tender, pkg, stored := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	key := &write.Key{Value: "k", Fingerprint: "f"}
	routes := map[string]func(tenders portlc.TenderAccess, writes *write.Runner) error{
		"invite a vendor": func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := NewInvitations(InvitationDeps{Tenders: tenders, Writes: writes}).Create(ctx, id, key, tender, pkg, uuid.New())
			return err
		},
		"request a security": func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := NewSecurities(SecurityDeps{Tenders: tenders, Writes: writes}).Create(ctx, id, key, tender, NewSecurity{})
			return err
		},
		"hand off to pricing": func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := NewPricing(PricingDeps{Tenders: tenders, Writes: writes}).Create(ctx, id, key, tender, NewHandoff{})
			return err
		},
	}
	for name, call := range routes {
		t.Run(name, func(t *testing.T) {
			tenders := lifecyclemocks.NewMockTenderAccess(gomock.NewController(t))
			tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

			// No store is wired: reading the stored result would fail the test.
			err := call(tenders, finishedKeys(t, tenant, stored))

			assert.Equal(t, errcode.TenderNotFound, ivCode(t, err))
		})
	}
	t.Run("view access is enough for the stored answer", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
		tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
		store := commercialmocks.NewMockSecurityStore(ctrl)
		want := commercial.Security{ID: stored, TenantID: tenant, TenderID: tender}
		store.EXPECT().GetSecurity(gomock.Any(), tenant, stored).Return(want, nil)

		got, replayed, err := NewSecurities(SecurityDeps{Tenders: tenders, Store: store, Writes: finishedKeys(t, tenant, stored)}).
			Create(ctx, id, key, tender, NewSecurity{})

		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, want, got)
	})
}

func TestInvitationCreateReplayOfADeletedInvitationIsNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenant, tender, pkg, stored := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
	store := commercialmocks.NewMockInvitationStore(ctrl)
	store.EXPECT().GetInvitation(gomock.Any(), tenant, tender, pkg, stored).Return(commercial.Invitation{}, commercial.ErrNotFound)

	_, _, err := NewInvitations(InvitationDeps{Tenders: tenders, Store: store, Writes: finishedKeys(t, tenant, stored)}).
		Create(context.Background(), id, &write.Key{Value: "k", Fingerprint: "f"}, tender, pkg, uuid.New())

	assert.Equal(t, errcode.InvitationNotFound, ivCode(t, err))
}
