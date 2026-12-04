//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

// anchorsFor answers each digest with a token whose serial is the digest's first bytes, and refuses the digests it
// is told to.
type anchorsFor struct {
	refuse map[string]bool
	seen   []string
}

func (a *anchorsFor) Anchor(_ context.Context, digest []byte) (port.Anchor, error) {
	h := hex.EncodeToString(digest)
	a.seen = append(a.seen, h)
	if a.refuse[h] {
		return port.Anchor{}, errors.New("timestamp service refused")
	}
	return port.Anchor{Token: []byte("token-" + h), Serial: "serial-" + h[:8]}, nil
}

// ownTenants lets the job claim only the test's tenants: the shared database holds the tenants of other tests, whose
// checkpoints this test neither wants nor may depend on. The claim function itself still runs.
type ownTenants struct {
	port.IntegrityClaims
	tenants map[uuid.UUID]bool
}

func (o ownTenants) ClaimCheckpointTenants(ctx context.Context, after *uuid.UUID, limit int) ([]uuid.UUID, error) {
	if after != nil {
		return nil, nil
	}
	var mine []uuid.UUID
	var cursor *uuid.UUID
	for {
		page, err := o.IntegrityClaims.ClaimCheckpointTenants(ctx, cursor, limit)
		if err != nil {
			return nil, err
		}
		for _, id := range page {
			if o.tenants[id] {
				mine = append(mine, id)
			}
		}
		if len(page) < limit {
			return mine, nil
		}
		cursor = &page[len(page)-1]
	}
}

// expectedHeadsHash recomputes a tenant's heads hash from its chain heads as the LLD describes it.
func expectedHeadsHash(t *testing.T, tenant uuid.UUID) (digest string, chains int) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(),
		`SELECT chain_key, last_seq, last_hash FROM chain_head WHERE tenant_id = $1 ORDER BY chain_key`, tenant)
	require.NoError(t, err)
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var key uuid.UUID
		var seq int64
		var hash string
		require.NoError(t, rows.Scan(&key, &seq, &hash))
		fmt.Fprintf(&b, "%s:%d:%s\n", key, seq, hash)
		chains++
	}
	require.NoError(t, rows.Err())
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:]), chains
}

type checkpointRow struct {
	headsHash, anchorRef string
	chains               int
	token                []byte
}

func checkpointsOf(t *testing.T, tenant uuid.UUID) []checkpointRow {
	t.Helper()
	rows, err := admin(t).Query(context.Background(),
		`SELECT heads_hash, chain_count, anchor_ref, anchor_token FROM integrity_check
		 WHERE tenant_id = $1 AND kind = 'tenant_checkpoint' AND chain_key IS NULL AND result IS NULL`, tenant)
	require.NoError(t, err)
	defer rows.Close()
	var out []checkpointRow
	for rows.Next() {
		var r checkpointRow
		require.NoError(t, rows.Scan(&r.headsHash, &r.chains, &r.anchorRef, &r.token))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestTenantCheckpointJob(t *testing.T) {
	tenant, refused := uuid.New(), uuid.New()
	newChain(t, tenant, 3)
	newChain(t, tenant, 1)
	newChain(t, refused, 2)
	digest, chains := expectedHeadsHash(t, tenant)
	refusedDigest, _ := expectedHeadsHash(t, refused)
	require.Equal(t, 2, chains)

	pool := tenantPool(t, postgres.RoleLoop)
	integrity := pgevidence.NewIntegrity(pool)
	anchors := &anchorsFor{refuse: map[string]bool{refusedDigest: true}}
	m := &evidenceMetrics{broken: map[string]int{}}
	claims := ownTenants{IntegrityClaims: integrity, tenants: map[uuid.UUID]bool{tenant: true, refused: true}}
	job := svcevidence.NewCheckpoints(postgres.NewTransactor(pool), claims, integrity, anchors, m, nopLog{}, 1000)

	n, err := job.Run(context.Background())
	require.Error(t, err, "a failed anchor fails the run, so its last-success time goes stale (§3.9)")
	assert.Equal(t, 1, n)

	got := checkpointsOf(t, tenant)
	require.Len(t, got, 1)
	assert.Equal(t, digest, got[0].headsHash, "the heads hash covers every chain head in chain_key order")
	assert.Equal(t, 2, got[0].chains)
	assert.Equal(t, "serial-"+digest[:8], got[0].anchorRef)
	assert.Equal(t, []byte("token-"+digest), got[0].token, "the row keeps the token the anchor returned")
	assert.ElementsMatch(t, []string{digest, refusedDigest}, anchors.seen, "the token is requested over the heads hash itself")
	assert.Empty(t, checkpointsOf(t, refused), "a failed anchor writes no row (§3.9)")
	assert.ElementsMatch(t, []string{"success", "error"}, m.anchors)

	anchors.refuse = nil
	n, err = job.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Len(t, checkpointsOf(t, tenant), 2, "each run writes its own checkpoint")
	assert.Len(t, checkpointsOf(t, refused), 1, "the next run anchors the tenant whose anchor failed")
}
