package evidence

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Integrity reads chains and writes integrity rows for the jobs of LLD §15.2. The claims run on the pool, outside
// any transaction. Every other method runs in the caller's tenant transaction.
type Integrity struct {
	pool *pgcommon.Pool
}

var (
	_ port.IntegrityClaims    = (*Integrity)(nil)
	_ port.IntegrityStore     = (*Integrity)(nil)
	_ port.EvidencePartitions = (*Integrity)(nil)
)

func NewIntegrity(pool *pgcommon.Pool) *Integrity { return &Integrity{pool: pool} }

func (i *Integrity) queries(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	return postgres.Exec(ctx, i.pool, func(db postgres.DBTX) error { return fn(sqlcgen.New(db)) })
}

func (i *Integrity) ClaimChangedChains(ctx context.Context, since time.Time, after *port.ChainRef, limit int) ([]port.ChainRef, error) {
	p := sqlcgen.ClaimChangedChainsParams{Since: since, Batch: int32(limit)} //nolint:gosec // a configured batch size
	if after != nil {
		p.AfterTenant, p.AfterChain = pgUUID(after.TenantID), pgUUID(after.ChainKey)
	}
	var rows []sqlcgen.ClaimChangedChainsRow
	err := i.queries(ctx, func(q *sqlcgen.Queries) (err error) {
		rows, err = q.ClaimChangedChains(ctx, p)
		return err
	})
	out := make([]port.ChainRef, len(rows))
	for n, r := range rows {
		out[n] = port.ChainRef{TenantID: r.TenantID, ChainKey: r.ChainKey}
	}
	return out, wrapErr("claim changed chains", err)
}

func (i *Integrity) ClaimAllChains(ctx context.Context, after *port.ChainRef, limit int) ([]port.ChainRef, error) {
	p := sqlcgen.ClaimAllChainsParams{Batch: int32(limit)} //nolint:gosec // a configured batch size
	if after != nil {
		p.AfterTenant, p.AfterChain = pgUUID(after.TenantID), pgUUID(after.ChainKey)
	}
	var rows []sqlcgen.ClaimAllChainsRow
	err := i.queries(ctx, func(q *sqlcgen.Queries) (err error) {
		rows, err = q.ClaimAllChains(ctx, p)
		return err
	})
	out := make([]port.ChainRef, len(rows))
	for n, r := range rows {
		out[n] = port.ChainRef{TenantID: r.TenantID, ChainKey: r.ChainKey}
	}
	return out, wrapErr("claim all chains", err)
}

func (i *Integrity) ClaimCheckpointTenants(ctx context.Context, after *uuid.UUID, limit int) ([]uuid.UUID, error) {
	p := sqlcgen.ClaimCheckpointTenantsParams{Batch: int32(limit)} //nolint:gosec // a configured batch size
	if after != nil {
		p.AfterTenant = pgUUID(*after)
	}
	var tenants []uuid.UUID
	err := i.queries(ctx, func(q *sqlcgen.Queries) (err error) {
		tenants, err = q.ClaimCheckpointTenants(ctx, p)
		return err
	})
	return tenants, wrapErr("claim checkpoint tenants", err)
}

func (i *Integrity) ChainHead(ctx context.Context, tenantID, chainKey uuid.UUID) (evidence.Head, bool, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return evidence.Head{}, false, postgres.ErrNoTx
	}
	row, err := sqlcgen.New(tx).GetChainHead(ctx, sqlcgen.GetChainHeadParams{TenantID: tenantID, ChainKey: chainKey})
	switch {
	case errors.Is(err, pgcommon.ErrNoRows):
		return evidence.Head{}, false, nil
	case err != nil:
		return evidence.Head{}, false, fmt.Errorf("read chain head: %w", err)
	}
	return evidence.Head{LastSeq: row.LastSeq, LastHash: row.LastHash}, true, nil
}

func (i *Integrity) ChainEntries(ctx context.Context, tenantID, chainKey uuid.UUID, afterSeq int64, limit int) ([]evidence.Stored, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return nil, postgres.ErrNoTx
	}
	rows, err := sqlcgen.New(tx).ListChainEntries(ctx, sqlcgen.ListChainEntriesParams{
		TenantID: tenantID, ChainKey: chainKey, AfterSeq: afterSeq, PageSize: int32(limit), //nolint:gosec // a configured page size
	})
	if err != nil {
		return nil, fmt.Errorf("read chain entries: %w", err)
	}
	out := make([]evidence.Stored, len(rows))
	for n, r := range rows {
		out[n] = evidence.Stored{
			OccurredAt: r.OccurredAt, Seq: r.Seq, EntryType: r.EntryType,
			Actor:   evidence.Actor{Kind: evidence.ActorKind(r.ActorKind), SubjectID: r.ActorSubjectID},
			Payload: r.Payload, CausedBy: postgres.FromUUID(r.CausedByEntryID), PrevHash: r.PrevHash, Hash: r.Hash,
		}
	}
	return out, nil
}

func (i *Integrity) ChainHeads(ctx context.Context, tenantID uuid.UUID) ([]port.ChainHead, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return nil, postgres.ErrNoTx
	}
	rows, err := sqlcgen.New(tx).ListChainHeads(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read chain heads: %w", err)
	}
	out := make([]port.ChainHead, len(rows))
	for n, r := range rows {
		out[n] = port.ChainHead{ChainKey: r.ChainKey, LastSeq: r.LastSeq, LastHash: r.LastHash}
	}
	return out, nil
}

func (i *Integrity) RecordVerification(ctx context.Context, v port.Verification) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	p := sqlcgen.InsertChainVerificationParams{
		ID: uuid.Must(uuid.NewV7()), TenantID: v.TenantID, ChainKey: pgUUID(v.ChainKey), StartedAt: v.StartedAt, FinishedAt: v.FinishedAt,
		Result: sqlcgen.NullVerificationResult{VerificationResult: sqlcgen.VerificationResult(v.Verdict.Result), Valid: true},
	}
	if v.Verdict.FirstBadSeq != 0 {
		p.FirstBadSeq = pgtype.Int8{Int64: v.Verdict.FirstBadSeq, Valid: true}
	}
	return wrapErr("record chain verification", sqlcgen.New(tx).InsertChainVerification(ctx, p))
}

func (i *Integrity) RecordCheckpoint(ctx context.Context, c port.Checkpoint) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	return wrapErr("record tenant checkpoint", sqlcgen.New(tx).InsertTenantCheckpoint(ctx, sqlcgen.InsertTenantCheckpointParams{
		ID: uuid.Must(uuid.NewV7()), TenantID: c.TenantID, StartedAt: c.StartedAt, FinishedAt: c.FinishedAt,
		HeadsHash:  pgtype.Text{String: c.HeadsHash, Valid: true},
		ChainCount: pgtype.Int4{Int32: int32(c.ChainCount), Valid: true}, //nolint:gosec // a tenant's chain count
		AnchorRef:  pgtype.Text{String: c.AnchorRef, Valid: true}, AnchorToken: c.AnchorToken,
	}))
}

func (i *Integrity) Create(ctx context.Context, monthsAhead int) (int, error) {
	var made int32
	err := i.queries(ctx, func(q *sqlcgen.Queries) (err error) {
		made, err = q.CreateEvidencePartitions(ctx, int32(monthsAhead)) //nolint:gosec // the configured months ahead
		return err
	})
	return int(made), wrapErr("create evidence partitions", err)
}

func (i *Integrity) DefaultRows(ctx context.Context) (int64, error) {
	var n int64
	err := i.queries(ctx, func(q *sqlcgen.Queries) (err error) {
		n, err = q.CountDefaultPartitionRows(ctx)
		return err
	})
	return n, wrapErr("count default partition rows", err)
}

func pgUUID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

func wrapErr(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}
