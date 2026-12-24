package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestRevokeAnswersAnOpenStepReadFailureByItsKind(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{name: "the service's rights at the engine are refused", err: &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, want: errcode.InternalError},
		{name: "a refusal the table does not name", err: &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "BAD_QUERY"}, want: errcode.InternalError},
		{name: "an outage", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, want: errcode.WorkflowEngineUnavailable},
		{name: "a failure that is no engine answer", err: errors.New("connection refused"), want: errcode.WorkflowEngineUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, engine := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
			id := admin()
			tender, user := uuid.New(), uuid.New()
			store.EXPECT().Get(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{ID: tender, TenantID: id.TenantID, Restricted: true}, nil)
			engine.EXPECT().OpenSteps(gomock.Any(), id, nil, &user).Return(nil, tc.err)
			keys := mocks.NewMockIdempotencyStore(ctrl)
			keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, nil)
			svc := NewGrants(GrantDeps{Store: store, Engine: engine, Writes: grantsRunner(ctrl, keys)})

			_, err := svc.Revoke(context.Background(), id, &write.Key{Value: "k", Fingerprint: "f"}, tender, user)
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.want, e.Code, "a failed read changes nothing")
		})
	}
}

// A revoke whose first read of the grant list fails has sent nothing. A key left behind would be read by the stale
// sweep as a revoke that took effect, so it is released (§7.1.29 step 8, §8.6).
func TestRevokeReleasesItsKeyWhenTheFirstGrantReadFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, engine := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
	acl, crypto := lifecyclemocks.NewMockGrantAdmin(ctrl), mocks.NewMockEncrypter(ctrl)
	id := admin()
	tender, user := uuid.New(), uuid.New()
	down := errcode.New(errcode.TenderACLUnavailable, "")
	store.EXPECT().Get(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{ID: tender, TenantID: id.TenantID, Restricted: true}, nil)
	engine.EXPECT().OpenSteps(gomock.Any(), id, nil, &user).Return(nil, nil)
	crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, gomock.Any(), user, gomock.Any()).Return("sealed", nil)
	acl.EXPECT().Grants(gomock.Any(), id, tender, grantPage, 0).Return(nil, false, down)
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, nil)
	keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "f", gomock.Any()).Return(nil, nil)
	keys.EXPECT().SetPending(gomock.Any(), id.TenantID, "k", resultRevoke, user).Return(nil)
	keys.EXPECT().SetPendingRequest(gomock.Any(), id.TenantID, "k", "sealed").Return(nil)
	keys.EXPECT().Release(gomock.Any(), id.TenantID, "k").Return(nil)
	svc := NewGrants(GrantDeps{Store: store, Engine: engine, ACL: acl, Crypto: crypto, Writes: grantsRunner(ctrl, keys)})

	_, err := svc.Revoke(context.Background(), id, &write.Key{Value: "k", Fingerprint: "f"}, tender, user)

	assert.Equal(t, errcode.TenderACLUnavailable, codeOf(t, err))
}

func TestGrantLookupFollowsTheGrantListAcrossPages(t *testing.T) {
	ctrl := gomock.NewController(t)
	id := admin()
	tender, user := uuid.New(), uuid.New()
	others := []lifecycle.AccessGrant{{UserID: uuid.New()}}
	acl := lifecyclemocks.NewMockGrantAdmin(ctrl)
	svc := NewGrants(GrantDeps{ACL: acl})

	acl.EXPECT().Grants(gomock.Any(), id, tender, grantPage, 0).Return(others, true, nil)
	acl.EXPECT().Grants(gomock.Any(), id, tender, grantPage, grantPage).Return(append(others, lifecycle.AccessGrant{UserID: user, RecordVersion: 3}), true, nil)
	held, err := svc.find(context.Background(), id, tender, user)
	require.NoError(t, err)
	assert.Equal(t, int64(3), held.RecordVersion, "the last entry of a page that has more after it")

	acl.EXPECT().Grants(gomock.Any(), id, tender, grantPage, 0).Return(others, true, nil)
	acl.EXPECT().Grants(gomock.Any(), id, tender, grantPage, grantPage).Return(others, false, nil)
	_, err = svc.find(context.Background(), id, tender, user)
	assert.Equal(t, errcode.GrantNotFound, codeOf(t, err))
}

func grantsRunner(ctrl *gomock.Controller, keys *mocks.MockIdempotencyStore) *write.Runner {
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	return write.NewRunner(tx, keys)
}

func TestGrantsAnswerACompletedKeyBeforeAnyPeerOrTenderRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	id := admin()
	tender, user := uuid.New(), uuid.New()
	key := &write.Key{Value: "k", Fingerprint: "f"}

	t.Run("a revoke replays 204 without reading the Tender, the engine or the encrypter", func(t *testing.T) {
		keys := mocks.NewMockIdempotencyStore(ctrl)
		keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(&idempotency.Record{
			Fingerprint: "f", Result: &idempotency.Result{Status: 204, Type: resultRevoke, ID: user},
		}, nil)
		svc := NewGrants(GrantDeps{
			Store: lifecyclemocks.NewMockStore(ctrl), Engine: lifecyclemocks.NewMockWorkflowEngine(ctrl),
			Crypto: mocks.NewMockEncrypter(ctrl), Writes: grantsRunner(ctrl, keys),
		})

		replayed, err := svc.Revoke(context.Background(), id, key, tender, user)
		require.NoError(t, err)
		assert.True(t, replayed)
	})

	t.Run("a grant replays the minted grant without reading the Tender or the encrypter", func(t *testing.T) {
		keys := mocks.NewMockIdempotencyStore(ctrl)
		keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(&idempotency.Record{
			Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: resultGrant, ID: user},
		}, nil)
		acl := lifecyclemocks.NewMockGrantAdmin(ctrl)
		acl.EXPECT().Grants(gomock.Any(), id, tender, grantPage, 0).Return([]lifecycle.AccessGrant{{UserID: user, Level: access.LevelView}}, false, nil)
		cache := mocks.NewMockCache(ctrl)
		cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
		svc := NewGrants(GrantDeps{
			Store: lifecyclemocks.NewMockStore(ctrl), ACL: acl, Crypto: mocks.NewMockEncrypter(ctrl),
			Writes: grantsRunner(ctrl, keys), Cache: cache,
		})

		got, replayed, err := svc.Grant(context.Background(), id, key, tender, lifecycle.AccessGrant{UserID: user, Level: access.LevelView})
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, user, got.UserID)
	})

	t.Run("a caller who is not a Tender admin is refused before the key is read", func(t *testing.T) {
		keys := mocks.NewMockIdempotencyStore(ctrl)
		svc := NewGrants(GrantDeps{Writes: grantsRunner(ctrl, keys)})
		member := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}

		_, err := svc.Revoke(context.Background(), member, key, tender, user)
		assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err))
	})
}
