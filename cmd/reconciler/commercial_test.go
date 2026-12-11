package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompanyCopyResyncOpensTheLoopPool(t *testing.T) {
	job := jobs["company_copy_resync"]
	require.NotNil(t, job.Run, "the job is built")
	assert.Equal(t, 2, job.Phase, "it ships with the copies of company records")
	cfg := unreachableSecrets(t)

	n, err := job.Run(context.Background(), cfg, nil, nopLog{})

	require.Error(t, err, "a job whose database secret cannot be read fails and does not run")
	assert.Zero(t, n)
	assert.ErrorContains(t, err, "loop pool: read secret file "+string(cfg.Database.LoopURLFile), "the job runs under the loop role (§15.2)")
}
