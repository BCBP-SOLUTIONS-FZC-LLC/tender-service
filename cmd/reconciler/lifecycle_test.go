package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestRestoreReconciliationNeedsItsRestorePoint(t *testing.T) {
	t.Setenv(restorePointVar, "")
	_, err := restoreReconciliation(context.Background(), &config.Config{}, nil, nil)
	assert.ErrorContains(t, err, "RESTORE_POINT is required")

	t.Setenv(restorePointVar, "yesterday")
	_, err = restoreReconciliation(context.Background(), &config.Config{}, nil, nil)
	assert.ErrorContains(t, err, "RESTORE_POINT")
	assert.NotContains(t, err.Error(), "required")
}

func TestRestoreReconciliationNeedsTheAuditLogAddress(t *testing.T) {
	t.Setenv(restorePointVar, "2026-12-03T08:00:00Z")
	_, err := restoreReconciliation(context.Background(), &config.Config{}, nil, nil)
	assert.ErrorContains(t, err, "AUDIT_LOG_BASE_URL is required")
}
