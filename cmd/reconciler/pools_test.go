package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestReconcilerPoolsCarryTheReconcilerStatementTimeout(t *testing.T) {
	cfg, err := config.Load(config.Reconciler, env())
	require.NoError(t, err)
	require.Equal(t, 300*time.Second, cfg.Database.ReconcilerTimeout)

	assert.Equal(t, cfg.Database.ReconcilerTimeout, loopSpec(cfg).StatementTimeout)
	assert.Equal(t, cfg.Database.ReconcilerTimeout, purgeSpec(cfg).StatementTimeout)
}
