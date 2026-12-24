package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func internalRig(t *testing.T) (*Internal, *lifecyclemocks.MockStore, *mocks.MockOutbox, identity.Identity) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
	return NewInternal(tx, store, out, mocks.NewMockGrants(ctrl)), store, out, identity.Identity{TenantID: uuid.New(), System: true}
}

func TestRepublishAnnouncesEveryRestrictedTenderInIDOrder(t *testing.T) {
	svc, store, out, id := internalRig(t)
	low, high := uuid.MustParse("00000000-0000-0000-0000-000000000001"), uuid.MustParse("ffffffff-0000-0000-0000-000000000001")
	store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{high: 9, low: 4}, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, low).Return(lifecycle.Tender{}, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, high).Return(lifecycle.Tender{}, nil)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		require.Len(t, events, 2)
		assert.Equal(t, low, events[0].OrderingKey, "ordered by Tender id so two runs lock in one order")
		assert.Equal(t, int64(4), events[0].Payload.(map[string]any)["chain_seq"])
		assert.Equal(t, high, events[1].OrderingKey)
		return nil
	})
	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestRepublishWithNoRestrictedTenderEnqueuesNothing(t *testing.T) {
	svc, store, _, id := internalRig(t)
	store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{}, nil)
	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestRepublishLocksAndEnqueuesOneBatchPerTransaction(t *testing.T) {
	ctrl := gomock.NewController(t)
	transactions := 0
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { transactions++; return fn(ctx) }).AnyTimes()
	store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
	svc := NewInternal(tx, store, out, mocks.NewMockGrants(ctrl))
	id := identity.Identity{TenantID: uuid.New(), System: true}

	page := func(from, to int) map[uuid.UUID]int64 {
		m := make(map[uuid.UUID]int64, to-from)
		for i := from; i < to; i++ {
			m[uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i))] = int64(i)
		}
		return m
	}
	last := func(i int) uuid.UUID { return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i)) }
	gomock.InOrder(
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(page(1, republishBatch+1), nil),
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, last(republishBatch), republishBatch).Return(page(republishBatch+1, 2*republishBatch+1), nil),
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, last(2*republishBatch), republishBatch).Return(page(2*republishBatch+1, 2*republishBatch+51), nil),
	)
	store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, gomock.Any()).Return(lifecycle.Tender{}, nil).Times(2*republishBatch + 50)
	var sizes []int
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		sizes = append(sizes, len(events))
		return nil
	}).AnyTimes()

	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, 2*republishBatch+50, n)
	assert.Equal(t, []int{republishBatch, republishBatch, 50}, sizes, "each batch is enqueued on its own")
	assert.Equal(t, 3, transactions, "each batch holds its Tender locks in its own transaction")
}

func TestRepublishStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")
	t.Run("the list cannot be read", func(t *testing.T) {
		svc, store, _, id := internalRig(t)
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(nil, down)
		_, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a Tender cannot be locked", func(t *testing.T) {
		svc, store, _, id := internalRig(t)
		tender := uuid.New()
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{tender: 1}, nil)
		store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{}, down)
		_, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down, "no event is enqueued")
	})
	t.Run("a later batch fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		var outcomes []error
		tx := mocks.NewMockTransactor(ctrl)
		tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, fn func(context.Context) error) error {
				outcomes = append(outcomes, fn(ctx))
				return outcomes[len(outcomes)-1]
			}).Times(2)
		store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
		svc := NewInternal(tx, store, out, mocks.NewMockGrants(ctrl))
		id := identity.Identity{TenantID: uuid.New(), System: true}
		first := make(map[uuid.UUID]int64, republishBatch)
		for range republishBatch {
			first[uuid.New()] = 1
		}
		gomock.InOrder(
			store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(first, nil),
			store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, gomock.Any(), republishBatch).Return(map[uuid.UUID]int64{uuid.New(): 1}, nil),
		)
		store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, gomock.Any()).Return(lifecycle.Tender{}, nil).Times(republishBatch + 1)
		gomock.InOrder(
			out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil),
			out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down),
		)

		_, err := svc.Republish(context.Background(), id)

		assert.ErrorIs(t, err, down)
		require.Len(t, outcomes, 2)
		assert.NoError(t, outcomes[0], "the first batch committed and stays announced")
		assert.ErrorIs(t, outcomes[1], down)
	})
	t.Run("the outbox refuses the batch", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		var rolledBack error
		tx := mocks.NewMockTransactor(ctrl)
		tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, fn func(context.Context) error) error {
				rolledBack = fn(ctx)
				return rolledBack
			})
		store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
		svc := NewInternal(tx, store, out, mocks.NewMockGrants(ctrl))
		id := identity.Identity{TenantID: uuid.New(), System: true}
		tender := uuid.New()
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{tender: 1}, nil)
		store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{}, nil)
		out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)

		n, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down)
		assert.ErrorIs(t, rolledBack, down, "the transaction function fails, so the batch rolls back")
		assert.Zero(t, n, "no Tender is counted as announced")
	})
}

func TestExistsAnswersFromTheStore(t *testing.T) {
	svc, store, _, id := internalRig(t)
	tender := uuid.New()
	store.EXPECT().Exists(gomock.Any(), id.TenantID, tender).Return(true, false, nil)
	exists, live, err := svc.Exists(context.Background(), id, tender)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.False(t, live)
}

type contextRig struct {
	svc    *Internal
	store  *lifecyclemocks.MockStore
	grants *mocks.MockGrants
	id     identity.Identity
	now    time.Time
}

func newContextRig(t *testing.T) contextRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, grants := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockGrants(ctrl)
	svc := NewInternal(mocks.NewMockTransactor(ctrl), store, mocks.NewMockOutbox(ctrl), grants)
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	return contextRig{svc: svc, store: store, grants: grants, id: identity.Identity{TenantID: uuid.New(), System: true}, now: now}
}

func (r contextRig) tender(restricted bool) lifecycle.Tender {
	deadline := r.now.Add(48 * time.Hour)
	name := "Gulf Roads Authority"
	return lifecycle.Tender{
		ID: uuid.New(), TenantID: r.id.TenantID, State: lifecycle.StateActive, Title: "Bridge works", ClientName: &name,
		Restricted: restricted, SubmissionDeadline: &deadline,
	}
}

func TestNotificationContextOfAnUnrestrictedTenderShowsTheDetails(t *testing.T) {
	r := newContextRig(t)
	tender := r.tender(false)
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)

	got, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, nil)

	require.NoError(t, err)
	assert.Equal(t, tender.ID, got.TenderID)
	assert.Equal(t, lifecycle.StateActive, got.State)
	assert.False(t, got.Restricted)
	assert.Equal(t, tender.SubmissionDeadline, got.SubmissionDeadline)
	assert.Equal(t, "/tenders/"+tender.ID.String(), got.DeepLinkPath)
	assert.False(t, got.DetailsWithheld)
	require.NotNil(t, got.Title)
	assert.Equal(t, "Bridge works", *got.Title)
	require.NotNil(t, got.ClientName)
	assert.Equal(t, "Gulf Roads Authority", *got.ClientName)
}

func TestNotificationContextReadsTheClientNameFromTheClientRecord(t *testing.T) {
	r := newContextRig(t)
	tender := r.tender(false)
	client := uuid.New()
	tender.ClientID, tender.ClientName = &client, nil
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)
	r.store.EXPECT().Client(gomock.Any(), r.id.TenantID, client).Return(portlc.Client{ID: client, Name: "Metro Rail"}, nil)

	got, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, nil)

	require.NoError(t, err)
	require.NotNil(t, got.ClientName)
	assert.Equal(t, "Metro Rail", *got.ClientName)
}

func TestNotificationContextWithAnUnreadableClientShowsNoClientName(t *testing.T) {
	r := newContextRig(t)
	tender := r.tender(false)
	client := uuid.New()
	tender.ClientID, tender.ClientName = &client, nil
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)
	r.store.EXPECT().Client(gomock.Any(), r.id.TenantID, client).Return(portlc.Client{}, lifecycle.ErrNotFound)

	got, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, nil)

	require.NoError(t, err)
	assert.Nil(t, got.ClientName)
	assert.NotNil(t, got.Title)
}

func TestNotificationContextOfAnUnknownTenderIsNotFound(t *testing.T) {
	r := newContextRig(t)
	tender := uuid.New()
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)

	_, err := r.svc.NotificationContext(context.Background(), r.id, tender, nil)

	assert.Equal(t, errcode.TenderNotFound, codeOf(t, err))
}

func TestNotificationContextOfARestrictedTender(t *testing.T) {
	user := uuid.New()
	expired := func(r contextRig) *time.Time { at := r.now.Add(-time.Minute); return &at }
	tests := []struct {
		name     string
		user     *uuid.UUID
		grant    func(contextRig) (access.Grant, bool)
		withheld bool
	}{
		{name: "a view grant shows the details", user: &user, withheld: false,
			grant: func(contextRig) (access.Grant, bool) { return access.Grant{Level: access.LevelView}, true }},
		{name: "an approve grant shows the details", user: &user, withheld: false,
			grant: func(contextRig) (access.Grant, bool) { return access.Grant{Level: access.LevelApprove}, true }},
		{name: "no grant withholds the details", user: &user, withheld: true,
			grant: func(contextRig) (access.Grant, bool) { return access.Grant{}, true }},
		{name: "an expired grant withholds the details", user: &user, withheld: true,
			grant: func(r contextRig) (access.Grant, bool) {
				return access.Grant{Level: access.LevelEdit, ExpiresAt: expired(r)}, true
			}},
		{name: "no person withholds the details without a grant check", user: nil, withheld: true,
			grant: func(contextRig) (access.Grant, bool) { return access.Grant{}, false }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newContextRig(t)
			tender := r.tender(true)
			r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)
			if grant, checked := tt.grant(r); checked {
				r.grants.EXPECT().Check(gomock.Any(), r.id.TenantID, tender.ID, user, false).Return(grant, nil)
			}

			got, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, tt.user)

			require.NoError(t, err)
			assert.True(t, got.Restricted)
			assert.Equal(t, lifecycle.StateActive, got.State)
			assert.Equal(t, "/tenders/"+tender.ID.String(), got.DeepLinkPath, "the link carries no detail")
			assert.Equal(t, tender.SubmissionDeadline, got.SubmissionDeadline)
			assert.Equal(t, tt.withheld, got.DetailsWithheld)
			if tt.withheld {
				assert.Nil(t, got.Title)
				assert.Nil(t, got.ClientName)
				return
			}
			require.NotNil(t, got.Title)
			assert.Equal(t, "Bridge works", *got.Title)
			require.NotNil(t, got.ClientName)
			assert.Equal(t, "Gulf Roads Authority", *got.ClientName)
		})
	}
}

func TestNotificationContextOfAWithheldTenderReadsNoClientRecord(t *testing.T) {
	r := newContextRig(t)
	tender := r.tender(true)
	client := uuid.New()
	tender.ClientID, tender.ClientName = &client, nil
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)

	got, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, nil)

	require.NoError(t, err)
	assert.True(t, got.DetailsWithheld)
}

func TestNotificationContextFailsWhenTheGrantCheckOrTheStoreFails(t *testing.T) {
	user := uuid.New()
	t.Run("the grant service is down", func(t *testing.T) {
		r := newContextRig(t)
		tender := r.tender(true)
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)
		r.grants.EXPECT().Check(gomock.Any(), r.id.TenantID, tender.ID, user, false).Return(access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""))

		_, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, &user)

		assert.Equal(t, errcode.TenderACLUnavailable, codeOf(t, err))
	})
	t.Run("the Tender cannot be read", func(t *testing.T) {
		r := newContextRig(t)
		down := errors.New("database down")
		tender := uuid.New()
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender).Return(lifecycle.Tender{}, down)

		_, err := r.svc.NotificationContext(context.Background(), r.id, tender, &user)

		assert.ErrorIs(t, err, down)
	})
	t.Run("the client cannot be read", func(t *testing.T) {
		r := newContextRig(t)
		down := errors.New("database down")
		tender := r.tender(false)
		client := uuid.New()
		tender.ClientID, tender.ClientName = &client, nil
		r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, tender.ID).Return(tender, nil)
		r.store.EXPECT().Client(gomock.Any(), r.id.TenantID, client).Return(portlc.Client{}, down)

		_, err := r.svc.NotificationContext(context.Background(), r.id, tender.ID, nil)

		assert.ErrorIs(t, err, down)
	})
}
