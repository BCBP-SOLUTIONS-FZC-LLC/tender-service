package sealing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var _ portseal.RiskStore = (*Store)(nil)

func (s *Store) LatestRisk(ctx context.Context, tenantID, tenderID uuid.UUID) (sealing.RiskProfile, error) {
	var out sealing.RiskProfile
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		row, err := q.GetLatestRiskProfile(ctx, sqlcgen.GetLatestRiskProfileParams{TenantID: tenantID, TenderID: tenderID})
		if err != nil {
			return err
		}
		out, err = riskProfile(row)
		return err
	})
	return out, err
}

func (s *Store) RiskByVersion(ctx context.Context, tenantID, tenderID uuid.UUID, versionNo int) (sealing.RiskProfile, error) {
	var out sealing.RiskProfile
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		row, err := q.GetRiskProfileByVersion(ctx, sqlcgen.GetRiskProfileByVersionParams{TenantID: tenantID, TenderID: tenderID,
			VersionNo: int32(versionNo)}) //nolint:gosec // a version number read from a query parameter, bounded by the int column
		if err != nil {
			return err
		}
		out, err = riskProfile(row)
		return err
	})
	return out, err
}

func (s *Store) RiskVersions(ctx context.Context, tenantID, tenderID uuid.UUID, before *int, limit int) ([]sealing.RiskVersion, error) {
	p := sqlcgen.ListRiskProfileVersionsParams{TenantID: tenantID, TenderID: tenderID, PageSize: int32(limit)} //nolint:gosec // a page size
	p.CursorVersionNo = int4(before)
	var out []sealing.RiskVersion
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, err := q.ListRiskProfileVersions(ctx, p)
		for _, r := range rows {
			out = append(out, sealing.RiskVersion{ID: r.ID, VersionNo: int(r.VersionNo), KTIVersionID: r.KtiVersionID, RuleVersion: r.RuleVersion,
				Score: numeric(r.Score), RecommendBid: r.RecommendBid, CreatedAt: r.CreatedAt})
		}
		return err
	})
	return out, err
}

func (s *Store) InsertRisk(ctx context.Context, p sealing.RiskProfile) (sealing.RiskProfile, error) {
	score, err := pg.Numeric(&p.Score)
	if err != nil {
		return p, err
	}
	factors, err := json.Marshal(p.Factors)
	if err != nil {
		return p, err
	}
	inputs, err := json.Marshal(p.Inputs)
	if err != nil {
		return p, err
	}
	err = s.qt(ctx, p.TenantID, func(q *sqlcgen.Queries) error {
		row, err := q.InsertRiskProfile(ctx, sqlcgen.InsertRiskProfileParams{ID: p.ID, TenantID: p.TenantID, TenderID: p.TenderID,
			KtiVersionID: p.KTIVersionID, RuleVersion: p.RuleVersion, Score: score, Factors: factors, RecommendBid: p.RecommendBid, Inputs: inputs})
		p.VersionNo, p.CreatedAt = int(row.VersionNo), row.CreatedAt
		return err
	})
	return p, err
}

func (s *Store) RiskTender(ctx context.Context, tenantID, tenderID uuid.UUID) (portseal.RiskTender, error) {
	var out portseal.RiskTender
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		row, err := q.GetTenderForRisk(ctx, sqlcgen.GetTenderForRiskParams{TenantID: tenantID, ID: tenderID})
		out = portseal.RiskTender{State: string(row.State), ClientID: pg.FromUUID(row.ClientID)}
		return err
	})
	return out, err
}

func (s *Store) LatestKeyVersion(ctx context.Context, tenantID, tenderID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		row, err := q.GetLatestKtiVersionId(ctx, sqlcgen.GetLatestKtiVersionIdParams{TenantID: tenantID, TenderID: tenderID})
		id = row.ID
		return err
	})
	return id, err
}

func (s *Store) ContractPositions(ctx context.Context, tenantID uuid.UUID) ([]sealing.ContractPosition, error) {
	var raw json.RawMessage
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var err error
		raw, err = q.GetContractPositions(ctx, tenantID)
		return err
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []sealing.ContractPosition
	return out, json.Unmarshal(raw, &out)
}

func (s *Store) ActiveDeviations(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.Deviation, error) {
	var out []sealing.Deviation
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, err := q.ListActiveDeviationsForRisk(ctx, sqlcgen.ListActiveDeviationsForRiskParams{TenantID: tenantID, TenderID: tenderID})
		for _, r := range rows {
			d := sealing.Deviation{ID: r.ID}
			if v := pg.FromText(r.FieldKey); v != nil {
				d.FieldKey = *v
			}
			if v := pg.FromText(r.PositionResult); v != nil {
				d.PositionResult = *v
			}
			if v := pg.FromText(r.Handling); v != nil {
				d.Handling = *v
			}
			out = append(out, d)
		}
		return err
	})
	return out, err
}

func (s *Store) OutcomeTenders(ctx context.Context, tenantID, clientID uuid.UUID, limit int) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, err := q.ListOutcomesForClient(ctx, sqlcgen.ListOutcomesForClientParams{TenantID: tenantID, ClientID: pg.UUID(&clientID),
			PageSize: int32(limit)}) //nolint:gosec // a fixed bound of 200
		for _, r := range rows {
			out = append(out, r.TenderID)
		}
		return err
	})
	return out, err
}

func (s *Store) ClaimRiskChecks(ctx context.Context, lease time.Duration, batch int) ([]portseal.Ref, error) {
	var rows []sqlcgen.ClaimRiskChecksRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimRiskChecks(ctx, sqlcgen.ClaimRiskChecksParams{Batch: int32(batch), LeaseSeconds: int32(lease / time.Second)}) //nolint:gosec // a batch size and a lease of minutes
		return e
	})
	out := make([]portseal.Ref, len(rows))
	for i, r := range rows {
		out[i] = portseal.Ref{TenantID: r.TenantID, ID: r.TenderID}
	}
	return out, err
}

// qt binds the tenant to the call, because a loop or consumer step reads these inputs with no request identity.
func (s *Store) qt(ctx context.Context, tenantID uuid.UUID, fn func(*sqlcgen.Queries) error) error {
	return s.q(pg.WithTenant(ctx, tenantID), fn)
}

func riskProfile(r sqlcgen.RiskProfile) (sealing.RiskProfile, error) {
	out := sealing.RiskProfile{ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, VersionNo: int(r.VersionNo), KTIVersionID: r.KtiVersionID,
		RuleVersion: r.RuleVersion, Score: numeric(r.Score), RecommendBid: r.RecommendBid, CreatedAt: r.CreatedAt}
	if err := json.Unmarshal(r.Factors, &out.Factors); err != nil {
		return out, err
	}
	return out, json.Unmarshal(r.Inputs, &out.Inputs)
}
