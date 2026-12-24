package encryption

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/erasure"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// destroyer is the part of erasure.Destroyer the departure job and the destruction reconciler use.
type destroyer interface {
	KeyNames(tenant uuid.UUID) map[keys.Purpose]string
	Destroy(ctx context.Context, tenant uuid.UUID, records []erasure.RegisterRecord) ([]erasure.Destroyed, error)
	Reapply(ctx context.Context, records []erasure.RegisterRecord) ([]erasure.Destroyed, error)
}

// Destroyer destroys a departing tenant's erasure and document keys through the library, which checks the register rows
// and confirms each key absent before the next (LLD §19.6 step 4, §20.4 rule 6). Only the departure job and the
// reconciler hold it.
type Destroyer struct {
	d destroyer
}

// NewDestroyer builds the destroyer from the key store settings; the library refuses a template set it would not use.
func NewDestroyer(cfg Config) (*Destroyer, error) {
	d, err := erasure.New(erasure.Config{
		Addr: cfg.Addr, CAFile: cfg.CAFile, Mount: cfg.Mount, AuthRole: cfg.AuthRole, TokenFile: cfg.TokenFile,
		KeyTemplates: map[keys.Purpose]string{keys.PurposeRecords: cfg.ErasureKeyTemplate, keys.PurposeDocuments: cfg.DocumentKeyTemplate},
		Timeout:      cfg.Timeout, Retries: cfg.Retries, Environment: cfg.Environment, ProbeTenant: cfg.ProbeTenant,
	})
	if err != nil {
		return nil, err
	}
	return &Destroyer{d: d}, nil
}

func (x *Destroyer) KeyNames(tenantID uuid.UUID) map[string]string {
	out := map[string]string{}
	for p, name := range x.d.KeyNames(tenantID) {
		out[string(p)] = name
	}
	return out
}

func (x *Destroyer) Destroy(ctx context.Context, tenantID uuid.UUID, rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
	got, err := x.d.Destroy(ctx, tenantID, records(rows))
	return outcomes(got), err
}

func (x *Destroyer) Reapply(ctx context.Context, rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
	got, err := x.d.Reapply(ctx, records(rows))
	return outcomes(got), err
}

func records(rows []lifecycle.KeyDestruction) []erasure.RegisterRecord {
	out := make([]erasure.RegisterRecord, len(rows))
	for i, r := range rows {
		out[i] = erasure.RegisterRecord{
			ID: r.ID, Tenant: r.TenantID, Purpose: keys.Purpose(r.Purpose), KeyName: r.KeyName, Operation: "destroy",
			Reason: r.Reason, AuthorizedBy: r.AuthorizedBy, ApprovedAt: r.ApprovedAt,
		}
		if r.DestroyedAt != nil {
			out[i].ConfirmedAt = *r.DestroyedAt
		}
	}
	return out
}

func outcomes(got []erasure.Destroyed) []lifecycle.KeyOutcome {
	out := make([]lifecycle.KeyOutcome, len(got))
	for i, d := range got {
		out[i] = lifecycle.KeyOutcome{
			RowID: d.RecordID, FoundPresent: d.FoundPresent, AlreadyAbsent: d.AlreadyAbsent, ConfirmedAt: d.ConfirmedAt, Err: d.Err,
		}
		if d.Err != nil {
			out[i].ErrClass = string(encerr.ReasonOf(d.Err))
		}
	}
	return out
}
