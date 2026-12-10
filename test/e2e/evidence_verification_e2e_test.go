//go:build e2e

package e2e_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestEvidenceChainVerificationAndCheckpointThroughTheReconciler lets the running server write two Tenders' evidence
// chains, breaks one chain's head, and runs the reconciler's full verification, which records the intact chain as
// intact and the altered one as broken; the tenant checkpoint then anchors the tenant's chain heads with a token of
// the timestamp authority.
func TestEvidenceChainVerificationAndCheckpointThroughTheReconciler(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	intact := tn.accepted("Coastal defence works")
	altered := tn.accepted("Bus depot")
	assert.GreaterOrEqual(t, e2eSuite.db.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2`, tn.id, intact), 2,
		"creation and acceptance each append an entry")
	e2eSuite.db.exec(t, `UPDATE chain_head SET last_hash = repeat('0', 64) WHERE tenant_id = $1 AND chain_key = $2`, tn.id, altered)

	e2eRunJob(t, "chain_verification_full", nil)
	verdict := func(chain string) string {
		return e2eSuite.db.text(t, `SELECT coalesce(string_agg(result::text, ','), '') FROM integrity_check
			WHERE tenant_id = $1 AND kind = 'chain_verification' AND chain_key = $2`, tn.id, chain)
	}
	assert.Equal(t, "intact", verdict(intact))
	assert.Equal(t, "broken", verdict(altered), "a head that no longer matches the entries is a broken chain")

	e2eRunJob(t, "tenant_checkpoint", nil)
	assert.Equal(t, 1, e2eSuite.db.count(t, `SELECT count(*) FROM integrity_check WHERE tenant_id = $1 AND kind = 'tenant_checkpoint'
		AND heads_hash IS NOT NULL AND chain_count = 2 AND length(anchor_token) > 0`, tn.id), "one checkpoint anchors both chain heads")
	assert.Empty(t, tn.fake.unhandledCalls())
}
