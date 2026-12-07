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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// complianceRig is the compliance service over mocks whose transactions run their function in place. A call a test
// does not expect fails the test, so each case also checks that nothing after its failure ran.
type complianceRig struct {
	svc     *Compliance
	store   *commercialmocks.MockComplianceStore
	tenders *lifecyclemocks.MockTenderAccess
	crypto  *mocks.MockEncrypter
	keys    *mocks.MockIdempotencyStore
	id      identity.Identity
	tender  uuid.UUID
	item    uuid.UUID
}

func newComplianceRig(t *testing.T) *complianceRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &complianceRig{
		store: commercialmocks.NewMockComplianceStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		id:     identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		tender: uuid.New(), item: uuid.New(),
	}
	r.svc = NewCompliance(ComplianceDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Crypto: r.crypto, Writes: write.NewRunner(tx, r.keys)})
	r.svc.newID = func() uuid.UUID { return r.item }
	return r
}

func assertCode(t *testing.T, err error, code errcode.Code) {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "want %v, got %v", code, err)
	assert.Equal(t, code, e.Code)
}

var textJSON = []byte(`{"requirement":"The bidder holds ISO 9001"}`)

// loads expects the Tender read of a caller who may edit, in the given state.
func (r *complianceRig) loads(state lifecycle.State) {
	r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{ID: r.tender, State: state}, nil).AnyTimes()
}

// holds expects the store to hold the item, with a text the crypto opens.
func (r *complianceRig) holds(it commercial.Item) {
	it.ID, it.TenantID, it.TenderID, it.Protected = r.item, r.id.TenantID, r.tender, "ciphertext"
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(it, nil).AnyTimes()
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return([][]byte{textJSON}, nil).AnyTimes()
}

func TestComplianceListFailures(t *testing.T) {
	down := errors.New("database down")
	filter := portcomm.ComplianceFilter{Limit: 10}

	t.Run("the store fails", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil, down)
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, filter)
		assert.ErrorIs(t, err, down)
	})
	t.Run("an empty page decrypts nothing", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil, nil)
		items, more, err := r.svc.List(context.Background(), r.id, r.tender, filter)
		require.NoError(t, err)
		assert.Empty(t, items)
		assert.False(t, more)
	})
	t.Run("the texts cannot be decrypted", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return([]commercial.Item{{ID: r.item}}, nil)
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return(nil, down)
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, filter)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a decrypted text is not the stored shape", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return([]commercial.Item{{ID: r.item}}, nil)
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return([][]byte{[]byte("not json")}, nil)
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, filter)
		require.Error(t, err)
	})
}

func TestComplianceList_ClosedTender_ListsItsItems(t *testing.T) {
	states := []lifecycle.State{lifecycle.StateRejected, lifecycle.StateDeclined, lifecycle.StateContracted, lifecycle.StateLost,
		lifecycle.StateLapsed, lifecycle.StateWithdrawn}
	for _, state := range states {
		t.Run(string(state), func(t *testing.T) {
			require.True(t, state.Closed())
			r := newComplianceRig(t)
			r.loads(state)
			r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return([]commercial.Item{{ID: r.item, Protected: "ct"}}, nil)
			r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return([][]byte{textJSON}, nil)
			items, more, err := r.svc.List(context.Background(), r.id, r.tender, portcomm.ComplianceFilter{Limit: 10})
			require.NoError(t, err)
			assert.False(t, more)
			require.Len(t, items, 1)
			assert.Equal(t, "The bidder holds ISO 9001", items[0].Text.Requirement)
		})
	}
}

func TestComplianceGetOfAnItemWhoseTextCannotBeOpened(t *testing.T) {
	r := newComplianceRig(t)
	r.loads(lifecycle.StateActive)
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{ID: r.item, Protected: "ct"}, nil)
	down := errors.New("key service down")
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return(nil, down)

	_, err := r.svc.Get(context.Background(), r.id, r.tender, r.item)
	assert.ErrorIs(t, err, down, "an item is never answered without its text")
}

func TestComplianceCreateStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("peer down")
	in := NewItem{Statement: commercial.StatementComplies, Text: commercial.Text{Requirement: "ISO 9001"}}
	allReferences := portcomm.References{Package: true, Section: true, Clarification: true}
	cases := []struct {
		name  string
		setup func(r *complianceRig)
		check func(t *testing.T, err error)
	}{
		{"the references cannot be read", func(r *complianceRig) {
			r.store.EXPECT().References(gomock.Any(), r.id.TenantID, r.tender, gomock.Any(), gomock.Any(), gomock.Any()).Return(portcomm.References{}, down)
		}, func(t *testing.T, err error) { assert.ErrorIs(t, err, down) }},
		{"the text cannot be encrypted", func(r *complianceRig) {
			r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(allReferences, nil)
			r.crypto.EXPECT().Encrypt(gomock.Any(), r.id.TenantID, commercial.TableComplianceItem, gomock.Any(), gomock.Any()).Return("", down)
		}, func(t *testing.T, err error) { assert.ErrorIs(t, err, down) }},
		{"the Tender cannot be locked", func(r *complianceRig) {
			r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(allReferences, nil)
			r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ct", nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		}, func(t *testing.T, err error) { assert.ErrorIs(t, err, down) }},
		{"the Tender closed between the read and the lock", func(r *complianceRig) {
			r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(allReferences, nil)
			r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ct", nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateLost}, nil)
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.TenderClosed) }},
		{"the insert fails", func(r *complianceRig) {
			r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(allReferences, nil)
			r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ct", nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
			r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(down)
		}, func(t *testing.T, err error) { assert.ErrorIs(t, err, down) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newComplianceRig(t)
			r.loads(lifecycle.StateActive)
			c.setup(r)
			got, replayed, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)
			c.check(t, err)
			assert.False(t, replayed)
			assert.Equal(t, commercial.Item{}, got, "no item is answered for a failed create")
		})
	}
}

func TestComplianceCreateReplayFailures(t *testing.T) {
	key := &write.Key{Value: "k-1", Fingerprint: "fp-1"}
	in := NewItem{Statement: commercial.StatementComplies, Text: commercial.Text{Requirement: "ISO 9001"}}

	t.Run("the key lookup fails", func(t *testing.T) {
		r := newComplianceRig(t)
		down := errors.New("database down")
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, down)
		_, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		assert.ErrorIs(t, err, down, "no check runs before the key is read")
		assert.False(t, replayed)
	})
	t.Run("another request with the key completed during this one", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 1})
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, nil)
		r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
		r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ct", nil)
		r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "fp-1", gomock.Nil()).Return(&idempotency.Record{
			Fingerprint: "fp-1", Result: &idempotency.Result{Status: 201, Type: resultComplianceItem, ID: r.item},
		}, nil)

		got, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		require.NoError(t, err)
		assert.True(t, replayed, "the first request's item is answered and nothing is inserted")
		assert.Equal(t, r.item, got.ID)
		assert.Equal(t, "The bidder holds ISO 9001", got.Text.Requirement)
	})
}

func TestComplianceDeviationOfAnAssessedTenderNeedsNoRiskRecompute(t *testing.T) {
	r := newComplianceRig(t)
	r.loads(lifecycle.StateAssessing)
	r.holds(commercial.Item{Statement: commercial.StatementDeviates, RecordVersion: 1})
	r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
	r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ct", nil)
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateAssessing}, nil)
	r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(nil)

	got, replayed, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
		NewItem{Statement: commercial.StatementDeviates, Text: commercial.Text{Requirement: "x"}})
	require.NoError(t, err, "a service wired without the risk computation still records the deviation")
	assert.False(t, replayed)
	assert.Equal(t, r.item, got.ID)
}

func TestComplianceUpdateAndToggleStopAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")
	deviates := commercial.StatementDeviates
	patch := commercial.ItemPatch{Statement: &deviates}

	t.Run("the new text cannot be encrypted", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 1})
		r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
		r.crypto.EXPECT().Encrypt(gomock.Any(), r.id.TenantID, commercial.TableComplianceItem, r.item, gomock.Any()).Return("", down)
		newText := "A new requirement"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 1, commercial.ItemPatch{Requirement: &newText})
		assert.ErrorIs(t, err, down, "the row is not written with a text that was not sealed")
	})
	t.Run("the contracts level of a deviation's writer cannot be read", func(t *testing.T) {
		r := newComplianceRig(t)
		r.id.Roles = nil
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{FromContractReview: true, RecordVersion: 1})
		r.tenders.EXPECT().ContractsLevel(gomock.Any(), r.id).Return(identity.LevelNone, down)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 1, patch)
		assert.ErrorIs(t, err, down)
	})
	t.Run("the Tender cannot be locked", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 1})
		r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 1, patch)
		assert.ErrorIs(t, err, down, "no row is changed without the lock")
	})
	t.Run("the Tender closed between the read and the lock", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 1})
		r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateLapsed}, nil)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 1, patch)
		assertCode(t, err, errcode.TenderClosed)
	})
	t.Run("a withdrawal cannot lock the Tender", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 1})
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		_, err := r.svc.Withdraw(context.Background(), r.id, r.tender, r.item, 1)
		assert.ErrorIs(t, err, down, "nothing is withdrawn and no evidence entry is appended")
	})
	t.Run("a withdrawal finds the Tender closed", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 1})
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateWithdrawn}, nil)
		_, err := r.svc.Withdraw(context.Background(), r.id, r.tender, r.item, 1)
		assertCode(t, err, errcode.TenderClosed)
	})
}

func TestComplianceWithdrawRefusals(t *testing.T) {
	down := errors.New("database down")
	withdrawnAt := time.Unix(1700000000, 0).UTC()
	lock := func(r *complianceRig) {
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
	}
	locked := func(r *complianceRig, it commercial.Item) {
		lock(r)
		it.ID = r.item
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(it, nil)
	}
	cases := []struct {
		name    string
		version int64
		setup   func(r *complianceRig)
		check   func(t *testing.T, err error)
	}{
		{"a record version of zero", 0, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.OptimisticLockConflict) }},
		{"a negative record version", -1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.OptimisticLockConflict) }},
		{"a record version that differs from the stored one", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 4})
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.OptimisticLockConflict) }},
		{"an item already withdrawn", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1, WithdrawnAt: &withdrawnAt})
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.ComplianceItemStateInvalid) }},
		{"a grant below edit level", 1, func(r *complianceRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.GrantLevelInsufficient) }},
		{"a restricted Tender the caller has no grant on", 1, func(r *complianceRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.TenderNotFound) }},
		{"a Tender that does not exist or is another tenant's", 1, func(r *complianceRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.TenderNotFound) }},
		{"the Tender access load fails with a peer outage", 1, func(r *complianceRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, errcode.New(errcode.TenderUnavailable, ""))
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.TenderUnavailable) }},
		{"a matrix item of a caller who is neither Tender Admin nor Tender/BD", 1, func(r *complianceRig) {
			r.id.Roles = nil
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.RoleInsufficient) }},
		{"a contract-review item of a caller with Contracts level none", 1, func(r *complianceRig) {
			r.id.Roles = nil
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{FromContractReview: true, RecordVersion: 1})
			r.tenders.EXPECT().ContractsLevel(gomock.Any(), r.id).Return(identity.LevelNone, nil)
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.RoleInsufficient) }},
		{"the role lookup fails with a peer outage", 1, func(r *complianceRig) {
			r.id.Roles = nil
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{FromContractReview: true, RecordVersion: 1})
			r.tenders.EXPECT().ContractsLevel(gomock.Any(), r.id).Return(identity.LevelNone, errcode.New(errcode.DepartmentsUnavailable, ""))
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.DepartmentsUnavailable) }},
		{"an item id that does not exist on a visible Tender", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{}, commercial.ErrNotFound)
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.ComplianceItemNotFound) }},
		{"an item of another Tender or tenant", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{ID: r.item, TenderID: uuid.New()}, commercial.ErrNotFound)
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.ComplianceItemNotFound) }},
		{"the version changed after the pre-read", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			locked(r, commercial.Item{RecordVersion: 2})
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.OptimisticLockConflict) }},
		{"the item was withdrawn after the pre-read", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			locked(r, commercial.Item{RecordVersion: 1, WithdrawnAt: &withdrawnAt})
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.ComplianceItemStateInvalid) }},
		{"the update matches no row after the lock", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			locked(r, commercial.Item{RecordVersion: 1})
			r.store.EXPECT().Withdraw(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1), r.id.UserID, gomock.Any()).Return(commercial.ErrNotFound)
		}, func(t *testing.T, err error) { assertCode(t, err, errcode.OptimisticLockConflict) }},
		{"the update fails with a database error", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			locked(r, commercial.Item{RecordVersion: 1})
			r.store.EXPECT().Withdraw(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1), r.id.UserID, gomock.Any()).Return(down)
		}, func(t *testing.T, err error) { assert.ErrorIs(t, err, down) }},
		{"the evidence append fails", 1, func(r *complianceRig) {
			log := mocks.NewMockEvidenceLog(gomock.NewController(t))
			r.svc.d.Evidence = log
			r.loads(lifecycle.StateAssessing)
			r.holds(commercial.Item{FromContractReview: true, RecordVersion: 1})
			locked(r, commercial.Item{RecordVersion: 1})
			r.store.EXPECT().Withdraw(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1), r.id.UserID, gomock.Any()).Return(nil)
			log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		}, func(t *testing.T, err error) {
			_, isProblem := errcode.As(err)
			assert.ErrorIs(t, err, down)
			assert.False(t, isProblem, "a store failure is not a catalogued refusal, so it answers INTERNAL_ERROR")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newComplianceRig(t)
			c.setup(r)
			got, err := r.svc.Withdraw(context.Background(), r.id, r.tender, r.item, c.version)
			c.check(t, err)
			assert.Equal(t, commercial.Item{}, got, "no item is answered for a refused withdrawal")
		})
	}
}

func TestComplianceWithdrawSucceeds(t *testing.T) {
	down := errors.New("risk computation down")
	cases := []struct {
		name         string
		state        lifecycle.State
		item         commercial.Item
		contracts    bool
		recompute    bool
		recomputeErr error
	}{
		{name: "a contract-review item of a non-admin caller above Contracts level none", state: lifecycle.StateActive,
			item: commercial.Item{FromContractReview: true, RecordVersion: 1}, contracts: true},
		{name: "a deviation of an assessed Tender requests a recompute", state: lifecycle.StateAssessing,
			item: commercial.Item{Statement: commercial.StatementDeviates, RecordVersion: 1}, recompute: true},
		{name: "a non-deviation of an assessed Tender requests no recompute", state: lifecycle.StateAssessing,
			item: commercial.Item{Statement: commercial.StatementComplies, RecordVersion: 1}},
		{name: "a deviation of a Tender not assessed requests no recompute", state: lifecycle.StateActive,
			item: commercial.Item{Statement: commercial.StatementDeviates, RecordVersion: 1}},
		{name: "a failed recompute leaves the withdrawal answered", state: lifecycle.StateAssessing,
			item: commercial.Item{Statement: commercial.StatementDeviates, RecordVersion: 1}, recompute: true, recomputeErr: down},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			r := newComplianceRig(t)
			evlog := mocks.NewMockEvidenceLog(ctrl)
			risk := mocks.NewMockRiskRecompute(ctrl)
			logger := mocks.NewMockLogger(ctrl)
			r.svc.d.Evidence, r.svc.d.Risk, r.svc.d.Log = evlog, risk, logger
			if c.contracts {
				r.id.Roles = nil
				r.tenders.EXPECT().ContractsLevel(gomock.Any(), r.id).Return(identity.LevelReviewer, nil)
			}
			r.loads(c.state)
			r.holds(c.item)
			locked := c.item
			locked.ID = r.item
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: c.state}, nil)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(locked, nil)
			r.store.EXPECT().Withdraw(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1), r.id.UserID, gomock.Any()).Return(nil)
			var order []string
			evlog.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				order = append(order, "append")
				return evidence.Entry{}, nil
			})
			if c.recompute {
				risk.EXPECT().Recompute(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) error {
					order = append(order, "recompute")
					return c.recomputeErr
				})
			}
			if c.recomputeErr != nil {
				logger.EXPECT().Warn(gomock.Any(), gomock.Any())
			}

			got, err := r.svc.Withdraw(context.Background(), r.id, r.tender, r.item, 1)
			require.NoError(t, err)
			assert.Equal(t, r.item, got.ID)
			if c.recompute {
				assert.Equal(t, []string{"append", "recompute"}, order, "the recompute follows the committed transaction")
			} else {
				assert.Equal(t, []string{"append"}, order)
			}
		})
	}
}

func TestComplianceToggleEntryTakesItsIDFromTheMinter(t *testing.T) {
	r := newComplianceRig(t)
	log := mocks.NewMockEvidenceLog(gomock.NewController(t))
	r.svc.d.Evidence = log
	r.loads(lifecycle.StateActive)
	r.holds(commercial.Item{RecordVersion: 1})
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
	r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{ID: r.item, RecordVersion: 1}, nil)
	r.store.EXPECT().Withdraw(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1), r.id.UserID, gomock.Any()).Return(nil)
	var got uuid.UUID
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		got = d.ID
		return evidence.Entry{}, nil
	})
	_, err := r.svc.Withdraw(context.Background(), r.id, r.tender, r.item, 1)
	require.NoError(t, err)
	assert.Equal(t, r.item, got, "the entry id comes from the injected minter, as every other id of the service does")
}

func TestComplianceRestoreRefusals(t *testing.T) {
	down := errors.New("database down")
	withdrawnAt := time.Unix(1700000000, 0).UTC()
	lock := func(r *complianceRig, state lifecycle.State) {
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: state}, nil)
	}
	locked := func(r *complianceRig, it commercial.Item) {
		lock(r, lifecycle.StateActive)
		it.ID = r.item
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(it, nil)
	}
	loadFails := func(code errcode.Code) func(r *complianceRig) {
		return func(r *complianceRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, errcode.New(code, ""))
		}
	}
	notCatalogued := func(t *testing.T, err error) {
		_, isProblem := errcode.As(err)
		assert.ErrorIs(t, err, down)
		assert.False(t, isProblem, "a store failure is not a catalogued refusal, so it answers INTERNAL_ERROR")
	}
	refused := func(code errcode.Code) func(t *testing.T, err error) {
		return func(t *testing.T, err error) { assertCode(t, err, code) }
	}
	withdrawn := commercial.Item{RecordVersion: 1, WithdrawnAt: &withdrawnAt}
	cases := []struct {
		name    string
		version int64
		setup   func(r *complianceRig)
		check   func(t *testing.T, err error)
	}{
		{"a record version of zero", 0, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
		}, refused(errcode.OptimisticLockConflict)},
		{"a negative record version", -1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
		}, refused(errcode.OptimisticLockConflict)},
		{"a Tender that does not exist or is another tenant's", 1, loadFails(errcode.TenderNotFound), refused(errcode.TenderNotFound)},
		{"a grant below edit level", 1, loadFails(errcode.GrantLevelInsufficient), refused(errcode.GrantLevelInsufficient)},
		{"a restricted Tender the caller has no grant on", 1, loadFails(errcode.TenderNotFound), refused(errcode.TenderNotFound)},
		{"the Tender access load fails with a peer outage", 1, loadFails(errcode.TenderUnavailable), refused(errcode.TenderUnavailable)},
		{"a matrix item of a caller who is neither Tender Admin nor Tender/BD", 1, func(r *complianceRig) {
			r.id.Roles = nil
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		}, refused(errcode.RoleInsufficient)},
		{"the matrix role lookup fails with a peer outage", 1, func(r *complianceRig) {
			r.id.Roles = nil
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.DepartmentsUnavailable, ""))
		}, refused(errcode.DepartmentsUnavailable)},
		{"the contracts level lookup fails with a peer outage", 1, func(r *complianceRig) {
			r.id.Roles = nil
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{FromContractReview: true, RecordVersion: 1, WithdrawnAt: &withdrawnAt})
			r.tenders.EXPECT().ContractsLevel(gomock.Any(), r.id).Return(identity.LevelNone, errcode.New(errcode.DepartmentsUnavailable, ""))
		}, refused(errcode.DepartmentsUnavailable)},
		{"an item that is not withdrawn", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
		}, refused(errcode.ComplianceItemStateInvalid)},
		{"an item that is not withdrawn and a stale record version", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 4})
		}, refused(errcode.ComplianceItemStateInvalid)},
		{"the Tender closed between the read and the lock", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			lock(r, lifecycle.StateLost)
		}, refused(errcode.TenderClosed)},
		{"the version moved after the pre-read", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			locked(r, commercial.Item{RecordVersion: 2, WithdrawnAt: &withdrawnAt})
		}, refused(errcode.OptimisticLockConflict)},
		{"the item was restored after the pre-read", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			locked(r, commercial.Item{RecordVersion: 1})
		}, refused(errcode.ComplianceItemStateInvalid)},
		{"the update matches no row after the lock", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			locked(r, withdrawn)
			r.store.EXPECT().Restore(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1)).Return(commercial.ErrNotFound)
		}, refused(errcode.OptimisticLockConflict)},
		{"the item read fails with a database error", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{}, down)
		}, notCatalogued},
		{"the Tender lock fails with a database error", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		}, notCatalogued},
		{"the row lock fails with a database error", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			lock(r, lifecycle.StateActive)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{}, down)
		}, notCatalogued},
		{"the update fails with a database error", 1, func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(withdrawn)
			locked(r, withdrawn)
			r.store.EXPECT().Restore(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1)).Return(down)
		}, notCatalogued},
		{"the evidence append fails", 1, func(r *complianceRig) {
			log := mocks.NewMockEvidenceLog(gomock.NewController(t))
			r.svc.d.Evidence = log
			r.loads(lifecycle.StateAssessing)
			r.holds(withdrawn)
			locked(r, withdrawn)
			r.store.EXPECT().Restore(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1)).Return(nil)
			log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		}, notCatalogued},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newComplianceRig(t)
			c.setup(r)
			got, err := r.svc.Restore(context.Background(), r.id, r.tender, r.item, c.version)
			c.check(t, err)
			assert.Equal(t, commercial.Item{}, got, "no item is answered for a refused restore")
		})
	}
}

func TestComplianceRestoreSucceeds(t *testing.T) {
	down := errors.New("risk computation down")
	withdrawnAt := time.Unix(1700000000, 0).UTC()
	cases := []struct {
		name         string
		state        lifecycle.State
		statement    commercial.Statement
		recompute    bool
		recomputeErr error
	}{
		{name: "a non-deviation of an assessed Tender requests no recompute", state: lifecycle.StateAssessing, statement: commercial.StatementComplies},
		{name: "a deviation of a Tender not assessed requests no recompute", state: lifecycle.StateActive, statement: commercial.StatementDeviates},
		{name: "a failed recompute leaves the restore answered", state: lifecycle.StateAssessing, statement: commercial.StatementDeviates,
			recompute: true, recomputeErr: down},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			r := newComplianceRig(t)
			evlog := mocks.NewMockEvidenceLog(ctrl)
			risk := mocks.NewMockRiskRecompute(ctrl)
			logger := mocks.NewMockLogger(ctrl)
			r.svc.d.Evidence, r.svc.d.Risk, r.svc.d.Log = evlog, risk, logger
			item := commercial.Item{Statement: c.statement, RecordVersion: 1, WithdrawnAt: &withdrawnAt}
			r.loads(c.state)
			r.holds(item)
			item.ID = r.item
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: c.state}, nil)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(item, nil)
			r.store.EXPECT().Restore(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1)).Return(nil)
			var order []string
			evlog.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				order = append(order, "append")
				return evidence.Entry{}, nil
			})
			if c.recompute {
				risk.EXPECT().Recompute(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) error {
					order = append(order, "recompute")
					return c.recomputeErr
				})
				logger.EXPECT().Warn(gomock.Any(), gomock.Any())
			}

			got, err := r.svc.Restore(context.Background(), r.id, r.tender, r.item, 1)
			require.NoError(t, err)
			assert.Equal(t, r.item, got.ID)
			if c.recompute {
				assert.Equal(t, []string{"append", "recompute"}, order, "the recompute follows the committed transaction")
			} else {
				assert.Equal(t, []string{"append"}, order)
			}
		})
	}
}

func TestComplianceRestoreTwiceAtOnce_OneWinsAndOneConflicts(t *testing.T) {
	r := newComplianceRig(t)
	ctrl := gomock.NewController(t)
	withdrawnAt := time.Unix(1700000000, 0).UTC()
	tenderLock := make(chan struct{}, 1)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error {
		tenderLock <- struct{}{}
		defer func() { <-tenderLock }()
		return fn(ctx)
	}).AnyTimes()
	evlog := mocks.NewMockEvidenceLog(ctrl)
	r.svc.d.Tx, r.svc.d.Evidence = tx, evlog

	state := make(chan commercial.Item, 1)
	state <- commercial.Item{ID: r.item, TenantID: r.id.TenantID, TenderID: r.tender, Protected: "ct", RecordVersion: 1, WithdrawnAt: &withdrawnAt}
	peek := func() commercial.Item {
		it := <-state
		state <- it
		return it
	}
	// Both requests read the item as withdrawn before either takes the Tender lock.
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	r.loads(lifecycle.StateActive)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return([][]byte{textJSON}, nil).AnyTimes()
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (commercial.Item, error) {
		it := peek()
		arrived <- struct{}{}
		<-release
		return it, nil
	}).AnyTimes()
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil).AnyTimes()
	r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (commercial.Item, error) {
		return peek(), nil
	}).AnyTimes()
	r.store.EXPECT().Restore(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1)).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int64) error {
		it := <-state
		it.WithdrawnAt = nil
		state <- it
		return nil
	}).Times(1)
	evlog.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil).Times(1)

	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := r.svc.Restore(context.Background(), r.id, r.tender, r.item, 1)
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("a request did not reach its first read")
		}
	}
	close(release)

	var failures []error
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				failures = append(failures, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request did not finish")
		}
	}
	require.Len(t, failures, 1, "one restore wins, the other is refused")
	assertCode(t, failures[0], errcode.ComplianceItemStateInvalid)
}

func TestComplianceConflictsCarryTheCurrentVersion(t *testing.T) {
	locks := func(r *complianceRig, version int64) {
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{ID: r.item, RecordVersion: version}, nil)
	}
	cases := []struct {
		name  string
		setup func(r *complianceRig)
		want  int64
	}{
		{"a stale version at the pre-read", func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 4})
		}, 4},
		{"the version moved after the pre-read", func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			locks(r, 6)
		}, 6},
		{"the update matches no row after the lock", func(r *complianceRig) {
			r.loads(lifecycle.StateActive)
			r.holds(commercial.Item{RecordVersion: 1})
			locks(r, 1)
			r.store.EXPECT().Withdraw(gomock.Any(), r.id.TenantID, r.tender, r.item, int64(1), r.id.UserID, gomock.Any()).Return(commercial.ErrNotFound)
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newComplianceRig(t)
			tc.setup(r)

			_, err := r.svc.Withdraw(context.Background(), r.id, r.tender, r.item, 1)

			assertCode(t, err, errcode.OptimisticLockConflict)
			e, _ := errcode.As(err)
			assert.Equal(t, tc.want, e.Extensions["current_record_version"])
		})
	}

	t.Run("an update with a stale version", func(t *testing.T) {
		r := newComplianceRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(commercial.Item{RecordVersion: 9})
		text := "new"

		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 1, commercial.ItemPatch{Requirement: &text})

		assertCode(t, err, errcode.OptimisticLockConflict)
		e, _ := errcode.As(err)
		assert.Equal(t, int64(9), e.Extensions["current_record_version"])
	})
}

func TestComplianceCreateAnswersWithTheTextItStoredAndDecryptsNothing(t *testing.T) {
	r := newComplianceRig(t)
	r.loads(lifecycle.StateActive)
	r.store.EXPECT().References(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
	r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ct", nil)
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
	r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(nil)
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(commercial.Item{ID: r.item, Protected: "ct", RecordVersion: 1}, nil)

	got, replayed, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
		NewItem{Statement: commercial.StatementComplies, Text: commercial.Text{Requirement: "ISO 9001"}})

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, "ISO 9001", got.Text.Requirement, "the answer carries the text the request sent")
}
