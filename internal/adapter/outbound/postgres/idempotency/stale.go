package idempotency

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Claims takes the stale rows of the approval reconciler through the job claim function (§4.4.6).
type Claims struct {
	pool *pgcommon.Pool
}

var _ port.StaleClaimer = (*Claims)(nil)

func NewClaims(pool *pgcommon.Pool) *Claims { return &Claims{pool: pool} }

func (c *Claims) ClaimStale(ctx context.Context, lease time.Duration, limit int) ([]port.StaleRow, error) {
	var rows []sqlcgen.ClaimStaleApprovalAttemptsRow
	err := postgres.Exec(ctx, c.pool, func(db postgres.DBTX) error {
		var e error
		rows, e = sqlcgen.New(db).ClaimStaleApprovalAttempts(ctx, sqlcgen.ClaimStaleApprovalAttemptsParams{
			Batch: int32(limit), LeaseSeconds: int32(lease / time.Second), //nolint:gosec // a batch size and a lease of minutes
		})
		return e
	})
	out := make([]port.StaleRow, len(rows))
	for i, r := range rows {
		out[i] = port.StaleRow{TenantID: r.TenantID, Key: r.IdempotencyKey, ResultType: r.ResultType, ResultID: r.ResultID}
	}
	return out, err
}

var _ port.ConnectorClaimer = (*Claims)(nil)

func (c *Claims) ClaimConnector(ctx context.Context, lease time.Duration, limit int) ([]port.ConnectorRow, error) {
	var rows []sqlcgen.ClaimConnectorSubmissionsRow
	err := postgres.Exec(ctx, c.pool, func(db postgres.DBTX) error {
		var e error
		rows, e = sqlcgen.New(db).ClaimConnectorSubmissions(ctx, sqlcgen.ClaimConnectorSubmissionsParams{
			Batch: int32(limit), LeaseSeconds: int32(lease / time.Second), //nolint:gosec // a batch size and a lease of minutes
		})
		return e
	})
	out := make([]port.ConnectorRow, len(rows))
	for i, r := range rows {
		out[i] = port.ConnectorRow{TenantID: r.TenantID, Key: r.IdempotencyKey, Attempts: int(r.Attempts)}
	}
	return out, err
}
