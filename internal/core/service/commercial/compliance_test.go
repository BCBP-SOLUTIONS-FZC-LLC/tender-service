package commercial

import (
	"context"
	"errors"
	"testing"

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
