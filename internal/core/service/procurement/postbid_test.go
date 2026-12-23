package procurement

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	procmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var pbNow = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// pbRig is the register service over mocks whose transactions run their function in place. A call a test does not
// expect fails the test, so each case also checks that nothing after its failure ran.
type pbRig struct {
	svc      *PostBids
	store    *procmocks.MockPostBidStore
	tenders  *lifecyclemocks.MockTenderAccess
	crypto   *mocks.MockEncrypter
	evidence *mocks.MockEvidenceLog
	keys     *mocks.MockIdempotencyStore
	id       identity.Identity
	tender   uuid.UUID
	item     uuid.UUID
	inTx     bool
	txRuns   int
}

func newPbRig(t *testing.T) *pbRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &pbRig{
		store: procmocks.NewMockPostBidStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl), crypto: mocks.NewMockEncrypter(ctrl),
		evidence: mocks.NewMockEvidenceLog(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		id:     identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		tender: uuid.New(), item: uuid.New(),
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error {
		r.inTx, r.txRuns = true, r.txRuns+1
		defer func() { r.inTx = false }()
		return fn(ctx)
	}).AnyTimes()
	r.svc = NewPostBids(PostBidDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Crypto: r.crypto, Evidence: r.evidence, Writes: write.NewRunner(tx, r.keys)})
	r.svc.now = func() time.Time { return pbNow }
	r.svc.newID = func() uuid.UUID { return r.item }
	return r
}

func code(t *testing.T, err error, want errcode.Code) {
	t.Helper()
	_ = codeOf(t, err, want)
}

func codeOf(t *testing.T, err error, want errcode.Code) *errcode.Error {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "want %s, got %v", want.Name(), err)
	require.Equal(t, want, e.Code)
	return e
}

// loads expects the Tender read of the caller in the state.
func (r *pbRig) loads(state lifecycle.State) {
	r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{ID: r.tender, State: state}, nil).AnyTimes()
}

// locks expects the Tender row lock in the state.
func (r *pbRig) locks(state lifecycle.State) {
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
		if !r.inTx {
			return lifecycle.Tender{}, errors.New("the Tender is locked outside a transaction")
		}
		return lifecycle.Tender{ID: r.tender, State: state}, nil
	})
}

func (r *pbRig) stored(kind procurement.PostBidKind) procurement.PostBidItem {
	return procurement.PostBidItem{
		ID: r.item, TenantID: r.id.TenantID, TenderID: r.tender, Kind: kind, RecordedBy: r.id.UserID, RecordedAt: pbNow, Protected: "ct",
		RecordVersion: 3, UpdatedAt: pbNow,
	}
}

// holds expects the item to be in the store, with a text the crypto opens.
func (r *pbRig) holds(it procurement.PostBidItem, text string) {
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(it, nil).AnyTimes()
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, []port.Protected{{Table: "post_bid_item", RowID: r.item, Ciphertext: it.Protected}}).
		Return([][]byte{[]byte(text)}, nil).AnyTimes()
}

// sealsAs expects the text to be encrypted outside any transaction under the item id and the table name.
func (r *pbRig) sealsAs(t *testing.T, text, ciphertext string) {
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.id.TenantID, "post_bid_item", r.item, []byte(text)).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, error) {
			assert.False(t, r.inTx, "the text is encrypted before the transaction (§7.5.9 step 5)")
			return ciphertext, nil
		})
}

// appends expects the evidence entry of the item with the hash of the text, inside the transaction.
func (r *pbRig) appends(t *testing.T, kind procurement.PostBidKind, text string) {
	r.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.True(t, r.inTx, "the entry is appended in the transaction")
		assert.Equal(t, "PostBidItemRecorded", d.EntryType)
		assert.Equal(t, r.tender, d.ChainKey)
		assert.Equal(t, r.id.TenantID, d.TenantID)
		assert.Equal(t, map[string]any{"item_id": r.item, "kind": string(kind), "text_hash": evidence.HashText(text)}, d.Payload)
		return evidence.Entry{}, nil
	})
}

func TestPostBidGet(t *testing.T) {
	t.Run("the item is read with its text", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.holds(r.stored(procurement.PostBidQuery), "when is the site visit")
		got, err := r.svc.Get(context.Background(), r.id, r.tender, r.item)
		require.NoError(t, err)
		assert.Equal(t, "when is the site visit", got.Text)
		assert.Equal(t, int64(3), got.RecordVersion)
	})
	t.Run("a missing item answers POST_BID_ITEM_NOT_FOUND", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(procurement.PostBidItem{}, procurement.ErrNotFound)
		_, err := r.svc.Get(context.Background(), r.id, r.tender, r.item)
		code(t, err, errcode.PostBidItemNotFound)
	})
	t.Run("a text that cannot be opened is an error, not an empty text", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(r.stored(procurement.PostBidQuery), nil)
		down := errors.New("key service down")
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return(nil, down)
		_, err := r.svc.Get(context.Background(), r.id, r.tender, r.item)
		assert.ErrorIs(t, err, down)
	})
	t.Run("the Tender is not readable by the caller", func(t *testing.T) {
		r := newPbRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), false).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		_, err := r.svc.Get(context.Background(), r.id, r.tender, r.item)
		code(t, err, errcode.GrantLevelInsufficient)
	})
}

func TestPostBidList(t *testing.T) {
	two := []procurement.PostBidItem{r2(1, "a"), r2(2, "b"), r2(3, "c")}
	t.Run("a page opens its texts in one call and reports more", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _ uuid.UUID, f portproc.PostBidFilter) ([]procurement.PostBidItem, error) {
				assert.Equal(t, 3, f.Limit, "one more than the page, to learn whether more follow")
				return two, nil
			})
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Len(2)).Return([][]byte{[]byte("t1"), []byte("t2")}, nil)
		items, more, err := r.svc.List(context.Background(), r.id, r.tender, portproc.PostBidFilter{Limit: 2})
		require.NoError(t, err)
		assert.True(t, more)
		require.Len(t, items, 2)
		assert.Equal(t, "t1", items[0].Text)
		assert.Equal(t, "t2", items[1].Text)
	})
	t.Run("a text an erasure replaced reads as empty", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(two[:2], nil)
		erased := lifecycle.Tombstone(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), uuid.New())
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Len(2)).Return([][]byte{erased, []byte("t2")}, nil)
		items, _, err := r.svc.List(context.Background(), r.id, r.tender, portproc.PostBidFilter{Limit: 2})
		require.NoError(t, err)
		require.Len(t, items, 2)
		assert.Empty(t, items[0].Text)
		assert.Equal(t, "t2", items[1].Text)
	})
	t.Run("an empty page decrypts nothing", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil, nil)
		items, more, err := r.svc.List(context.Background(), r.id, r.tender, portproc.PostBidFilter{Limit: 2})
		require.NoError(t, err)
		assert.Empty(t, items)
		assert.False(t, more)
	})
	t.Run("a decryption failure fails the page", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(two[:1], nil)
		down := errors.New("key service down")
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return(nil, down)
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, portproc.PostBidFilter{Limit: 2})
		assert.ErrorIs(t, err, down)
	})
}

func r2(n int, ct string) procurement.PostBidItem {
	return procurement.PostBidItem{ID: uuid.New(), Kind: procurement.PostBidGrading, Protected: ct, RecordVersion: int64(n)}
}

func TestPostBidCreateStateGate(t *testing.T) {
	text := "the client graded us B"
	in := procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: text}
	open := []lifecycle.State{lifecycle.StateSubmitted, lifecycle.StateWon, lifecycle.StateContracted, lifecycle.StateLost}
	for _, state := range open {
		t.Run(string(state)+" takes an item", func(t *testing.T) {
			r := newPbRig(t)
			r.loads(state)
			r.locks(state)
			r.sealsAs(t, text, "ct")
			r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(nil)
			r.appends(t, procurement.PostBidGrading, text)
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(r.stored(procurement.PostBidGrading), nil)
			_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)
			require.NoError(t, err, "the register stays open after Contracted and Lost (§5.2.5.2.2)")
		})
	}
	t.Run("an Active Tender with a current main offer takes an item", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.locks(lifecycle.StateActive)
		r.store.EXPECT().HasCurrentMainOffer(gomock.Any(), r.id.TenantID, r.tender).Return(true, nil).AnyTimes()
		r.sealsAs(t, text, "ct")
		r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(nil)
		r.appends(t, procurement.PostBidGrading, text)
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(r.stored(procurement.PostBidGrading), nil)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)
		require.NoError(t, err)
	})
	t.Run("an Active Tender with no current main offer answers POST_BID_NOT_ALLOWED_IN_STATE", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateActive)
		r.store.EXPECT().HasCurrentMainOffer(gomock.Any(), r.id.TenantID, r.tender).Return(false, nil)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)
		e := codeOf(t, err, errcode.PostBidNotAllowedInState)
		assert.Equal(t, "active", e.Extensions["state"])
		assert.Zero(t, r.txRuns, "the text is not encrypted for a request the state refuses")
	})
	for _, state := range []lifecycle.State{lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.StateOnHold, lifecycle.StateRejected,
		lifecycle.StateDeclined, lifecycle.StateLapsed, lifecycle.StateWithdrawn} {
		t.Run(string(state)+" answers POST_BID_NOT_ALLOWED_IN_STATE", func(t *testing.T) {
			r := newPbRig(t)
			r.loads(state)
			_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)
			code(t, err, errcode.PostBidNotAllowedInState)
		})
	}
	t.Run("the state is checked again under the Tender lock", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateWithdrawn)
		r.sealsAs(t, text, "ct")
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)
		code(t, err, errcode.PostBidNotAllowedInState)
	})
}

func TestPostBidCreateRefusals(t *testing.T) {
	t.Run("a caller who is neither Tender/BD nor Tender Admin answers ROLE_INSUFFICIENT", func(t *testing.T) {
		r := newPbRig(t)
		r.id.Roles = nil
		r.loads(lifecycle.StateSubmitted)
		r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "x"})
		code(t, err, errcode.RoleInsufficient)
	})
	t.Run("a Tender/BD user is admitted", func(t *testing.T) {
		r := newPbRig(t)
		r.id.Roles = nil
		r.loads(lifecycle.StateSubmitted)
		r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(nil)
		r.locks(lifecycle.StateSubmitted)
		r.sealsAs(t, "x", "ct")
		r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(nil)
		r.appends(t, procurement.PostBidGrading, "x")
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(r.stored(procurement.PostBidGrading), nil)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "x"})
		require.NoError(t, err)
	})
	t.Run("an edit grant is asked of the Tender", func(t *testing.T) {
		r := newPbRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "x"})
		code(t, err, errcode.GrantLevelInsufficient)
	})
	t.Run("an answer with no parent answers POST_BID_REFERENCE_INVALID before the text is encrypted", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "x"})
		e := codeOf(t, err, errcode.PostBidReferenceInvalid)
		assert.Equal(t, "parent_item_id", e.Fields[0].Field)
		assert.Zero(t, r.txRuns)
	})
	t.Run("a parent that is not a query of the Tender answers POST_BID_REFERENCE_INVALID", func(t *testing.T) {
		parent := uuid.New()
		for name, got := range map[string]struct {
			item procurement.PostBidItem
			err  error
		}{
			"another kind":              {item: procurement.PostBidItem{ID: parent, Kind: procurement.PostBidGrading}},
			"an item of another Tender": {err: procurement.ErrNotFound},
		} {
			t.Run(name, func(t *testing.T) {
				r := newPbRig(t)
				r.loads(lifecycle.StateSubmitted)
				r.locks(lifecycle.StateSubmitted)
				r.sealsAs(t, "x", "ct")
				r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, parent).Return(got.item, got.err)
				_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
					procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "x", ParentItemID: &parent})
				e := codeOf(t, err, errcode.PostBidReferenceInvalid)
				assert.Equal(t, "parent_item_id", e.Fields[0].Field)
			})
		}
	})
	t.Run("a condition is recorded only by a conditional award", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
			procurement.NewPostBidItem{Kind: procurement.PostBidCondition, Text: "x"})
		e := codeOf(t, err, errcode.ValidationFailed)
		assert.Equal(t, "kind", e.Fields[0].Field)
		assert.Zero(t, r.txRuns)
	})
	t.Run("a follow-up's parent is any item of the Tender", func(t *testing.T) {
		parent := uuid.New()
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.sealsAs(t, "x", "ct")
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, parent).Return(procurement.PostBidItem{}, procurement.ErrNotFound)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
			procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "x", ParentItemID: &parent})
		e := codeOf(t, err, errcode.PostBidReferenceInvalid)
		assert.Equal(t, "parent_item_id", e.Fields[0].Field)
		assert.Equal(t, "is not an item of the Tender", e.Fields[0].Message)
	})
	t.Run("a concession that names no current offer answers POST_BID_REFERENCE_INVALID", func(t *testing.T) {
		sub := uuid.New()
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.sealsAs(t, "x", "ct")
		r.store.EXPECT().CurrentOffer(gomock.Any(), r.id.TenantID, r.tender, sub).Return(false, nil)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
			procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "x", SubmissionID: &sub})
		e := codeOf(t, err, errcode.PostBidReferenceInvalid)
		assert.Equal(t, "submission_id", e.Fields[0].Field)
	})
	t.Run("another kind's submission must belong to the Tender", func(t *testing.T) {
		sub := uuid.New()
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.sealsAs(t, "x", "ct")
		r.store.EXPECT().SubmissionOfTender(gomock.Any(), r.id.TenantID, r.tender, sub).Return(false, nil)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
			procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "x", SubmissionID: &sub})
		code(t, err, errcode.PostBidReferenceInvalid)
	})
	t.Run("a reference check that fails is returned as it is", func(t *testing.T) {
		sub := uuid.New()
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.sealsAs(t, "x", "ct")
		down := errors.New("database down")
		r.store.EXPECT().CurrentOffer(gomock.Any(), r.id.TenantID, r.tender, sub).Return(false, down)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender,
			procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "x", SubmissionID: &sub})
		assert.ErrorIs(t, err, down)
	})
}

func TestPostBidCreateRecordsTheItem(t *testing.T) {
	sub, parent := uuid.New(), uuid.New()
	date := "2026-12-20"
	cases := []struct {
		name  string
		in    procurement.NewPostBidItem
		setup func(r *pbRig)
	}{
		{"an answer to a query", procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "t", ParentItemID: &parent, SubmissionID: &sub},
			func(r *pbRig) {
				r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, parent).Return(procurement.PostBidItem{ID: parent, Kind: procurement.PostBidQuery}, nil)
				r.store.EXPECT().SubmissionOfTender(gomock.Any(), r.id.TenantID, r.tender, sub).Return(true, nil)
			}},
		{"a concession on a current offer", procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "t", SubmissionID: &sub},
			func(r *pbRig) {
				r.store.EXPECT().CurrentOffer(gomock.Any(), r.id.TenantID, r.tender, sub).Return(true, nil)
			}},
		{"a meeting with its date", procurement.NewPostBidItem{Kind: procurement.PostBidMeeting, Text: "t", OccurredOn: &date}, func(*pbRig) {}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newPbRig(t)
			r.loads(lifecycle.StateSubmitted)
			r.locks(lifecycle.StateSubmitted)
			r.sealsAs(t, "t", "sealed-text")
			c.setup(r)
			r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, it procurement.PostBidItem) error {
				assert.True(t, r.inTx)
				assert.Equal(t, r.item, it.ID, "the id the text was encrypted under")
				assert.Equal(t, "sealed-text", it.Protected)
				assert.Equal(t, r.id.TenantID, it.TenantID)
				assert.Equal(t, r.tender, it.TenderID)
				assert.Equal(t, c.in.Kind, it.Kind)
				assert.Equal(t, c.in.ParentItemID, it.ParentItemID)
				assert.Equal(t, c.in.SubmissionID, it.SubmissionID)
				assert.Equal(t, c.in.OccurredOn, it.OccurredOn)
				assert.Equal(t, r.id.UserID, it.RecordedBy)
				assert.Equal(t, pbNow, it.RecordedAt)
				return nil
			})
			r.appends(t, c.in.Kind, "t")
			stored := r.stored(c.in.Kind)
			stored.RecordVersion = 1
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(stored, nil)
			got, replayed, err := r.svc.Create(context.Background(), r.id, nil, r.tender, c.in)
			require.NoError(t, err)
			assert.False(t, replayed)
			assert.Equal(t, "t", got.Text, "the text is the one written, not read back")
			assert.Equal(t, int64(1), got.RecordVersion)
		})
	}
	t.Run("an evidence failure fails the record", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.sealsAs(t, "t", "ct")
		r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(nil)
		down := errors.New("evidence down")
		r.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "t"})
		assert.ErrorIs(t, err, down)
	})
	t.Run("an encryption failure fails before the transaction", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		down := errors.New("key service down")
		r.crypto.EXPECT().Encrypt(gomock.Any(), r.id.TenantID, "post_bid_item", r.item, []byte("t")).Return("", down)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "t"})
		assert.ErrorIs(t, err, down)
		assert.Zero(t, r.txRuns)
	})
}

func TestPostBidCreateReplaysTheFirstAnswer(t *testing.T) {
	r := newPbRig(t)
	key := &write.Key{Value: "k", Fingerprint: "f"}
	rec := idempotency.Record{Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: "post_bid_item", ID: r.item}}
	r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k").Return(&rec, nil)
	r.loads(lifecycle.StateWon)
	r.holds(r.stored(procurement.PostBidGrading), "first text")
	got, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "again"})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, "first text", got.Text)
}

func TestPostBidUpdate(t *testing.T) {
	const old = "old text"
	t.Run("a new text is encrypted under the item id and its hash is appended", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		cur := r.stored(procurement.PostBidGrading)
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(cur, nil).Times(3)
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return([][]byte{[]byte(old)}, nil)
		r.sealsAs(t, "new text", "ct2")
		r.store.EXPECT().Update(gomock.Any(), r.id.TenantID, r.item, int64(3), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _ uuid.UUID, _ int64, ch portproc.PostBidChange) error {
				assert.True(t, r.inTx)
				require.NotNil(t, ch.Protected)
				assert.Equal(t, "ct2", *ch.Protected)
				return nil
			})
		r.appends(t, procurement.PostBidGrading, "new text")
		text := "new text"
		got, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{Text: &text})
		require.NoError(t, err)
		assert.Equal(t, "new text", got.Text)
		assert.Equal(t, procurement.PostBidGrading, got.Kind)
	})
	t.Run("a reference-only edit appends the hash of the text it keeps", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.holds(r.stored(procurement.PostBidGrading), old)
		sub := uuid.New()
		r.store.EXPECT().SubmissionOfTender(gomock.Any(), r.id.TenantID, r.tender, sub).Return(true, nil)
		r.store.EXPECT().Update(gomock.Any(), r.id.TenantID, r.item, int64(3), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _ uuid.UUID, _ int64, ch portproc.PostBidChange) error {
				assert.Nil(t, ch.Protected, "the ciphertext is left alone")
				assert.Equal(t, &sub, ch.SubmissionID)
				return nil
			})
		r.appends(t, procurement.PostBidGrading, old)
		got, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{SubmissionID: &sub})
		require.NoError(t, err)
		assert.Equal(t, old, got.Text)
	})
	t.Run("an edit that changes nothing writes nothing", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.holds(r.stored(procurement.PostBidGrading), old)
		same := old
		got, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{Text: &same})
		require.NoError(t, err)
		assert.Equal(t, int64(3), got.RecordVersion)
	})
	t.Run("a missing item is told apart from a wrong state and a stale version", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(procurement.PostBidItem{}, procurement.ErrNotFound)
		text := "x"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{Text: &text})
		code(t, err, errcode.PostBidItemNotFound)
	})
	t.Run("a Tender in a state that takes no item answers POST_BID_NOT_ALLOWED_IN_STATE before the version is judged", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateWithdrawn)
		r.holds(r.stored(procurement.PostBidGrading), old)
		text := "x"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 1, procurement.PostBidPatch{Text: &text})
		code(t, err, errcode.PostBidNotAllowedInState)
	})
	t.Run("a stale version answers OPTIMISTIC_LOCK_CONFLICT with the current one", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.holds(r.stored(procurement.PostBidGrading), old)
		text := "x"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 2, procurement.PostBidPatch{Text: &text})
		e := codeOf(t, err, errcode.OptimisticLockConflict)
		assert.Equal(t, int64(3), e.Extensions["current_record_version"])
	})
	t.Run("a version that moved during the transaction answers OPTIMISTIC_LOCK_CONFLICT with the version found", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		cur := r.stored(procurement.PostBidGrading)
		moved := cur
		moved.RecordVersion = 4
		gomock.InOrder(
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(cur, nil),
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, r.item).Return(moved, nil),
		)
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).Return([][]byte{[]byte(old)}, nil)
		r.sealsAs(t, "x", "ct2")
		text := "x"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{Text: &text})
		e := codeOf(t, err, errcode.OptimisticLockConflict)
		assert.Equal(t, int64(4), e.Extensions["current_record_version"])
	})
	t.Run("a write that matches no row answers OPTIMISTIC_LOCK_CONFLICT", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.locks(lifecycle.StateSubmitted)
		r.holds(r.stored(procurement.PostBidGrading), old)
		r.sealsAs(t, "x", "ct2")
		r.store.EXPECT().Update(gomock.Any(), r.id.TenantID, r.item, int64(3), gomock.Any()).Return(procurement.ErrNotFound)
		text := "x"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{Text: &text})
		code(t, err, errcode.OptimisticLockConflict)
	})
	for name, chain := range map[string]int{"the item itself": 0, "an item that follows it": 1, "a longer loop": 2} {
		t.Run("a parent that is "+name+" answers POST_BID_REFERENCE_INVALID", func(t *testing.T) {
			r := newPbRig(t)
			r.loads(lifecycle.StateSubmitted)
			r.locks(lifecycle.StateSubmitted)
			cur := r.stored(procurement.PostBidGrading)
			r.holds(cur, old)
			parent := r.item
			next := r.item
			for range chain {
				id, up := uuid.New(), next
				r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, id).
					Return(procurement.PostBidItem{ID: id, Kind: procurement.PostBidGrading, ParentItemID: &up}, nil).AnyTimes()
				parent, next = id, id
			}
			_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{ParentItemID: &parent})
			e := codeOf(t, err, errcode.PostBidReferenceInvalid)
			require.Len(t, e.Fields, 1)
			assert.Equal(t, "parent_item_id", e.Fields[0].Field)
		})
	}
	t.Run("a reference that no longer fits the kind answers POST_BID_REFERENCE_INVALID", func(t *testing.T) {
		r := newPbRig(t)
		r.loads(lifecycle.StateSubmitted)
		r.holds(r.stored(procurement.PostBidGrading), old)
		on := "2026-12-01"
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.item, 3, procurement.PostBidPatch{OccurredOn: &on})
		code(t, err, errcode.PostBidReferenceInvalid)
	})
}

func TestPostBidSealAndRecordInTx(t *testing.T) {
	t.Run("seal gives the id the text is encrypted under, the ciphertext and the hash", func(t *testing.T) {
		r := newPbRig(t)
		r.crypto.EXPECT().Encrypt(gomock.Any(), r.id.TenantID, "post_bid_item", r.item, []byte("condition")).Return("ct", nil)
		id, protected, hash, err := r.svc.Seal(context.Background(), r.id.TenantID, "condition")
		require.NoError(t, err)
		assert.Equal(t, r.item, id)
		assert.Equal(t, "ct", protected)
		assert.Equal(t, evidence.HashText("condition"), hash)
	})
	t.Run("record inserts and appends in the caller's transaction", func(t *testing.T) {
		r := newPbRig(t)
		sub := uuid.New()
		actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: r.id.UserID}
		r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, it procurement.PostBidItem) error {
			assert.Equal(t, r.item, it.ID)
			assert.Equal(t, procurement.PostBidConcession, it.Kind)
			assert.Equal(t, &sub, it.SubmissionID)
			assert.Equal(t, "ct", it.Protected)
			assert.Equal(t, r.id.UserID, it.RecordedBy)
			return nil
		})
		r.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
			assert.Equal(t, "PostBidItemRecorded", d.EntryType)
			assert.Equal(t, "trace-1", d.TraceID)
			assert.Equal(t, actor, d.Actor)
			assert.Equal(t, map[string]any{"item_id": r.item, "kind": "concession", "text_hash": "h"}, d.Payload)
			return evidence.Entry{}, nil
		})
		err := r.svc.RecordInTx(context.Background(), actor, "trace-1", r.id.TenantID, r.tender, r.item, "concession", nil, &sub, nil, "ct", "h")
		require.NoError(t, err)
		assert.Zero(t, r.txRuns, "it opens no transaction of its own")
	})
	t.Run("an item whose shape does not fit its kind is refused", func(t *testing.T) {
		r := newPbRig(t)
		err := r.svc.RecordInTx(context.Background(), evidence.Actor{}, "", r.id.TenantID, r.tender, r.item, "concession", nil, nil, nil, "ct", "h")
		code(t, err, errcode.PostBidReferenceInvalid)
	})
	t.Run("a kind that is not one of the five is refused", func(t *testing.T) {
		r := newPbRig(t)
		err := r.svc.RecordInTx(context.Background(), evidence.Actor{}, "", r.id.TenantID, r.tender, r.item, "note", nil, nil, nil, "ct", "h")
		code(t, err, errcode.PostBidReferenceInvalid)
	})
}

// pbfStore is the register store over the shared failure-injection rig: every call counts as a dependency call.
type pbfStore struct {
	portproc.PostBidStore
	r        *pkRig
	items    map[uuid.UUID]procurement.PostBidItem
	fallback procurement.PostBidItem
	listed   []procurement.PostBidItem
	hasOffer bool
	offerOK  bool
	subOK    bool
	getErr   error
}

func (s *pbfStore) List(context.Context, uuid.UUID, uuid.UUID, portproc.PostBidFilter) ([]procurement.PostBidItem, error) {
	return append([]procurement.PostBidItem(nil), s.listed...), s.r.step()
}
func (s *pbfStore) Get(_ context.Context, _, _, id uuid.UUID) (procurement.PostBidItem, error) {
	if s.getErr != nil {
		return procurement.PostBidItem{}, s.getErr
	}
	if err := s.r.step(); err != nil {
		return procurement.PostBidItem{}, err
	}
	if it, ok := s.items[id]; ok {
		return it, nil
	}
	return s.fallback, nil
}
func (s *pbfStore) Insert(context.Context, procurement.PostBidItem) error { return s.r.step() }
func (s *pbfStore) Update(context.Context, uuid.UUID, uuid.UUID, int64, portproc.PostBidChange) error {
	return s.r.step()
}
func (s *pbfStore) HasCurrentMainOffer(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return s.hasOffer, s.r.step()
}
func (s *pbfStore) CurrentOffer(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error) {
	return s.offerOK, s.r.step()
}
func (s *pbfStore) SubmissionOfTender(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error) {
	return s.subOK, s.r.step()
}

type pbfCrypto struct {
	r     *pkRig
	short bool
}

func (c *pbfCrypto) Encrypt(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, error) {
	return "ct", c.r.step()
}
func (c *pbfCrypto) Decrypt(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
	if err := c.r.step(); err != nil {
		return nil, err
	}
	n := len(items)
	if c.short {
		n--
	}
	out := make([][]byte, n)
	for i := range out {
		out[i] = []byte("text")
	}
	return out, nil
}

func (x *pkTenders) RequireTenderBDOrAdmin(context.Context, identity.Identity) error {
	return x.r.step()
}

type pbfRig struct {
	*pkRig
	svc    *PostBids
	store  *pbfStore
	crypto *pbfCrypto
	item   procurement.PostBidItem
	query  procurement.PostBidItem
}

func newPbfRig(t *testing.T) *pbfRig {
	t.Helper()
	r := newPkRig(t)
	tx := &pkTx{r: r}
	b := &pbfRig{pkRig: r}
	b.query = procurement.PostBidItem{ID: uuid.New(), TenantID: r.tenant, TenderID: r.tender.ID, Kind: procurement.PostBidQuery, RecordVersion: 1, Protected: "ct"}
	parent := b.query.ID
	b.item = procurement.PostBidItem{
		ID: uuid.New(), TenantID: r.tenant, TenderID: r.tender.ID, Kind: procurement.PostBidAnswer, ParentItemID: &parent, RecordVersion: 3, Protected: "ct",
	}
	b.store = &pbfStore{r: r, items: map[uuid.UUID]procurement.PostBidItem{b.query.ID: b.query}, fallback: b.item, offerOK: true, subOK: true, hasOffer: true}
	b.crypto = &pbfCrypto{r: r}
	b.svc = NewPostBids(PostBidDeps{
		Tx: tx, Store: b.store, Tenders: &pkTenders{r: r}, Crypto: b.crypto, Evidence: &pkEvidence{r: r}, Writes: write.NewRunner(tx, &pkKeys{r: r}),
	})
	b.svc.now = func() time.Time { return r.now }
	return b
}

// pbfSweep is pkSweep over the register rig.
func pbfSweep(t *testing.T, build func(t *testing.T) *pbfRig, run func(b *pbfRig) error) {
	t.Helper()
	var cur *pbfRig
	pkSweep(t, func(t *testing.T) *pkRig {
		cur = build(t)
		return cur.pkRig
	}, func(*pkRig) error { return run(cur) })
}

func TestPostBidsCreatePassesOnADependencyFailure(t *testing.T) {
	sub, on := uuid.New(), "2026-12-01"
	cases := []struct {
		name  string
		setup func(b *pbfRig)
		in    func(b *pbfRig) procurement.NewPostBidItem
	}{
		{name: "an answer to a query naming a Submission record", setup: func(b *pbfRig) {},
			in: func(b *pbfRig) procurement.NewPostBidItem {
				return procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: b.item.ParentItemID, SubmissionID: &sub}
			}},
		{name: "a concession of an Active Tender by a Tender/BD user", setup: func(b *pbfRig) {
			b.tender.State = lifecycle.StateActive
			b.id.Roles = nil
		}, in: func(b *pbfRig) procurement.NewPostBidItem {
			return procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &sub}
		}},
		{name: "a meeting", setup: func(b *pbfRig) {}, in: func(b *pbfRig) procurement.NewPostBidItem {
			return procurement.NewPostBidItem{Kind: procurement.PostBidMeeting, Text: "m", OccurredOn: &on}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pbfSweep(t, func(t *testing.T) *pbfRig {
				b := newPbfRig(t)
				tc.setup(b)
				return b
			}, func(b *pbfRig) error {
				_, _, err := b.svc.Create(context.Background(), b.id, pkKey(), b.tender.ID, tc.in(b))
				return err
			})
		})
	}
}

func TestPostBidsReadsPassOnADependencyFailure(t *testing.T) {
	pbfSweep(t, newPbfRig, func(b *pbfRig) error {
		b.store.listed = []procurement.PostBidItem{b.item, b.item, b.item}
		_, _, err := b.svc.List(context.Background(), b.id, b.tender.ID, portproc.PostBidFilter{Limit: 2})
		return err
	})
	pbfSweep(t, newPbfRig, func(b *pbfRig) error {
		_, err := b.svc.Get(context.Background(), b.id, b.tender.ID, b.item.ID)
		return err
	})
}

func TestPostBidsListRefusesADecryptionThatReturnsFewerTexts(t *testing.T) {
	b := newPbfRig(t)
	b.store.listed = []procurement.PostBidItem{b.item}
	b.crypto.short = true

	_, _, err := b.svc.List(context.Background(), b.id, b.tender.ID, portproc.PostBidFilter{Limit: 5})

	require.Error(t, err, "§4.5.4 a text that does not decrypt is never answered as empty")
}

func TestPostBidsUpdatePassesOnADependencyFailure(t *testing.T) {
	pbfSweep(t, newPbfRig, func(b *pbfRig) error {
		text, sub := "new text", uuid.New()
		_, err := b.svc.Update(context.Background(), b.id, b.tender.ID, b.item.ID, b.item.RecordVersion,
			procurement.PostBidPatch{Text: &text, ParentItemID: &b.query.ID, SubmissionID: &sub})
		return err
	})
}

func TestPostBidsRecordInTxPassesOnADependencyFailure(t *testing.T) {
	pbfSweep(t, newPbfRig, func(b *pbfRig) error {
		id, protected, hash, err := b.svc.Seal(context.Background(), b.tenant, "text")
		if err != nil {
			return err
		}
		return b.svc.RecordInTx(context.Background(), evidence.JobActor("job"), "trace", b.tenant, b.tender.ID, id, "grading", nil, nil, nil, protected, hash)
	})
}

func TestPostBidsReferencesRefuseWhatTheKindDoesNotAccept(t *testing.T) {
	sub := uuid.New()
	tests := []struct {
		name  string
		setup func(b *pbfRig)
		in    func(b *pbfRig) procurement.NewPostBidItem
		field string
	}{
		{name: "an answer to an item that is not a query", setup: func(b *pbfRig) { b.store.items[b.query.ID] = b.item },
			in: func(b *pbfRig) procurement.NewPostBidItem {
				return procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: &b.query.ID}
			}, field: "parent_item_id"},
		{name: "a concession of a Submission that is not a current offer", setup: func(b *pbfRig) { b.store.offerOK = false },
			in: func(b *pbfRig) procurement.NewPostBidItem {
				return procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &sub}
			}, field: "submission_id"},
		{name: "a query naming a Submission that is not of the Tender", setup: func(b *pbfRig) { b.store.subOK = false },
			in: func(b *pbfRig) procurement.NewPostBidItem {
				return procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "q", SubmissionID: &sub}
			}, field: "submission_id"},
		{name: "a follow-up of an item that is not of the Tender", setup: func(b *pbfRig) { b.store.getErr = procurement.ErrNotFound },
			in: func(b *pbfRig) procurement.NewPostBidItem {
				return procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "q", ParentItemID: &b.query.ID}
			}, field: "parent_item_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newPbfRig(t)
			tt.setup(b)

			_, _, err := b.svc.Create(context.Background(), b.id, pkKey(), b.tender.ID, tt.in(b))

			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.PostBidReferenceInvalid, e.Code, "§7.5.9 steps 3 and 4")
			require.Len(t, e.Fields, 1)
			assert.Equal(t, tt.field, e.Fields[0].Field)
		})
	}
}
