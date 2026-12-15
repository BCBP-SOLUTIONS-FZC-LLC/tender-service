//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestPromotedItemReadsTheEntryOfTheContentVersion(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	store := pgauth.NewStore(pool)
	tenant, tender, user := uuid.New(), uuid.New(), uuid.New()
	version, other := uuid.New(), uuid.New()
	item, itemVersion := uuid.New(), uuid.New()
	ctx := asTenant(tenant)

	_, err := store.PromotedItem(ctx, tenant, tender, version)
	require.ErrorIs(t, err, authoring.ErrNotFound, "a content version with no entry is not promoted")

	_, err = admin(t).Exec(context.Background(), `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash) VALUES ($1, $2, 0, repeat('0', 64))`, tenant, tender)
	require.NoError(t, err)
	require.NoError(t, postgres.NewTransactor(pool).RunInTx(ctx, func(ctx context.Context) error {
		_, err := pgevidence.NewLog().Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: tenant, ChainKey: tender, OccurredAt: time.Now(), EntryType: authoring.EntryLibraryPromotion,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: user},
			Payload: map[string]any{
				"content_version_id": version, "section_id": uuid.New(), "library_item_id": item, "library_item_version_id": itemVersion,
				"library_item_version_no": 3, "text_replaced": false,
			},
		})
		return err
	}))

	got, err := store.PromotedItem(ctx, tenant, tender, version)
	require.NoError(t, err)
	assert.Equal(t, item, got.ItemID)
	assert.Equal(t, itemVersion, got.VersionID)
	assert.Equal(t, 3, got.VersionNo)
	assert.False(t, got.PromotedAt.IsZero())

	_, err = store.PromotedItem(ctx, tenant, tender, other)
	require.ErrorIs(t, err, authoring.ErrNotFound, "another content version of the Tender is not promoted")
	_, err = store.PromotedItem(asTenant(uuid.New()), uuid.New(), tender, version)
	require.ErrorIs(t, err, authoring.ErrNotFound, "another tenant sees nothing")
}
