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
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestEvidenceIntegrityReadsNothingForAnUnknownChain(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	integrity := pgevidence.NewIntegrity(pool)
	tenant := uuid.New()
	require.NoError(t, tx.RunInTx(asTenant(tenant), func(ctx context.Context) error {
		head, found, err := integrity.ChainHead(ctx, tenant, uuid.New())
		require.NoError(t, err)
		assert.False(t, found, "a chain with no entries has no head")
		assert.Equal(t, evidence.Head{}, head)
		return nil
	}))
}

func TestEvidenceIntegrityAnswersADeadConnection(t *testing.T) {
	integrity := pgevidence.NewIntegrity(tenantPool(t, postgres.RoleLoop))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	after, tenant := port.ChainRef{TenantID: uuid.New(), ChainKey: uuid.New()}, uuid.New()
	checks := map[string]func() error{
		"claim changed chains":         func() error { _, err := integrity.ClaimChangedChains(ctx, time.Now(), &after, 10); return err },
		"claim all chains":             func() error { _, err := integrity.ClaimAllChains(ctx, &after, 10); return err },
		"claim checkpoint tenants":     func() error { _, err := integrity.ClaimCheckpointTenants(ctx, &tenant, 10); return err },
		"create evidence partitions":   func() error { _, err := integrity.Create(ctx, 3); return err },
		"count default partition rows": func() error { _, err := integrity.DefaultRows(ctx); return err },
	}
	for label, run := range checks {
		err := run()
		assert.ErrorIs(t, err, context.Canceled, label)
		assert.ErrorContains(t, err, label, "the failed claim is named")
	}
}
