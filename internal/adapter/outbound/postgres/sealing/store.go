// Package sealing is the PostgreSQL store of the Sealing and Decisions module.
package sealing

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

type Store struct {
	pool *pgcommon.Pool
}

func NewStore(pool *pgcommon.Pool) *Store { return &Store{pool: pool} }

func (s *Store) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
	if errors.Is(err, pgcommon.ErrNoRows) {
		return sealing.ErrNotFound
	}
	return err
}

func (s *Store) Rendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error) {
	var row sqlcgen.Artifact
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetRenderedArtifactForDeliverable(ctx, sqlcgen.GetRenderedArtifactForDeliverableParams{TenantID: tenantID, DeliverableID: deliverableID})
		return e
	})
	return artifact(row), err
}

func (s *Store) RenderedOf(ctx context.Context, tenantID uuid.UUID, deliverableIDs []uuid.UUID) ([]sealing.Artifact, error) {
	var rows []sqlcgen.Artifact
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListRenderedArtifactsForDeliverables(ctx, sqlcgen.ListRenderedArtifactsForDeliverablesParams{TenantID: tenantID, DeliverableIds: pg.UUIDs(deliverableIDs)})
		return e
	})
	out := make([]sealing.Artifact, len(rows))
	for i, r := range rows {
		out[i] = artifact(r)
	}
	return out, err
}

func (s *Store) InsertRendered(ctx context.Context, a sealing.Artifact) (sealing.Artifact, error) {
	sources, err := json.Marshal(a.SourceVersions)
	if err != nil {
		return a, err
	}
	var row sqlcgen.Artifact
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertRenderedArtifact(ctx, sqlcgen.InsertRenderedArtifactParams{
			ID: a.ID, TenantID: a.TenantID, DeliverableID: a.DeliverableID, RenderingTemplate: a.RenderingTemplate, SourceVersions: sources,
			RenderedObjectKey: a.RenderedObjectKey, RenderedHash: a.RenderedHash,
		})
		return e
	})
	return artifact(row), err
}

func (s *Store) VoidRendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error) {
	var row sqlcgen.Artifact
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.VoidRenderedArtifact(ctx, sqlcgen.VoidRenderedArtifactParams{TenantID: tenantID, DeliverableID: deliverableID})
		return e
	})
	return artifact(row), err
}

func (s *Store) Artifact(ctx context.Context, tenantID, id uuid.UUID) (sealing.Artifact, error) {
	var row sqlcgen.Artifact
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetArtifact(ctx, sqlcgen.GetArtifactParams{TenantID: tenantID, ID: id})
		return e
	})
	return artifact(row), err
}

func (s *Store) ArtifactForUpdate(ctx context.Context, tenantID, id uuid.UUID) (sealing.Artifact, error) {
	var row sqlcgen.Artifact
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetArtifactForUpdate(ctx, sqlcgen.GetArtifactForUpdateParams{TenantID: tenantID, ID: id})
		return e
	})
	return artifact(row), err
}

func (s *Store) Artifacts(ctx context.Context, tenantID, deliverableID uuid.UUID, state *sealing.ArtifactState, after *uuid.UUID, limit int) ([]sealing.Artifact, error) {
	arg := sqlcgen.ListArtifactsByDeliverableParams{TenantID: tenantID, DeliverableID: deliverableID, CursorID: pg.UUID(after), PageSize: int32(limit)} //nolint:gosec // bounded page size
	if state != nil {
		arg.State = sqlcgen.NullArtifactState{ArtifactState: sqlcgen.ArtifactState(*state), Valid: true}
	}
	var out []sealing.Artifact
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, e := q.ListArtifactsByDeliverable(ctx, arg)
		for _, r := range rows {
			out = append(out, artifact(sqlcgen.Artifact{
				ID: r.ID, DeliverableID: r.DeliverableID, RenderingTemplate: r.RenderingTemplate, State: r.State, SourceVersions: r.SourceVersions,
				RenderedHash: r.RenderedHash, SealedHash: r.SealedHash, EmbeddedFileHash: r.EmbeddedFileHash, ApproverSubjectID: r.ApproverSubjectID,
				ApproverDepartmentID: r.ApproverDepartmentID, SignatureImageHash: r.SignatureImageHash, AuthTime: r.AuthTime,
				SealingKeyVersion: r.SealingKeyVersion, TsaProfile: r.TsaProfile, SealedAt: r.SealedAt, CreatedAt: r.CreatedAt, RecordVersion: r.RecordVersion,
			}))
		}
		return e
	})
	return out, err
}

func (s *Store) SealArtifact(ctx context.Context, tenantID, id uuid.UUID, seal sealing.ArtifactSeal) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.SealArtifact(ctx, sqlcgen.SealArtifactParams{
			SealedObjectKey: pg.Text(&seal.ObjectKey), SealedHash: pg.Text(&seal.Hash), EmbeddedFileHash: pg.Text(seal.EmbeddedFileHash),
			ApproverSubjectID: pg.UUID(&seal.ApproverID), ApproverDepartmentID: pg.UUID(&seal.DepartmentID),
			SignatureImageHash: pg.Text(&seal.SignatureImageHash), AuthTime: pg.Timestamp(&seal.AuthTime), SealingKeyVersion: int4(&seal.KeyVersion),
			TsaProfile: seal.TSAProfile, SealedAt: pg.Timestamp(&seal.SealedAt), Protected: pg.Text(&seal.Protected), TenantID: tenantID, ID: id,
		})
		return err
	})
}

func (s *Store) MarkUnattached(ctx context.Context, tenantID, id uuid.UUID, seal sealing.ArtifactSeal) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.MarkArtifactUnattached(ctx, sqlcgen.MarkArtifactUnattachedParams{
			SealedObjectKey: pg.Text(&seal.ObjectKey), SealedHash: pg.Text(&seal.Hash), EmbeddedFileHash: pg.Text(seal.EmbeddedFileHash),
			ApproverSubjectID: pg.UUID(&seal.ApproverID), ApproverDepartmentID: pg.UUID(&seal.DepartmentID),
			SignatureImageHash: pg.Text(&seal.SignatureImageHash), AuthTime: pg.Timestamp(&seal.AuthTime), SealingKeyVersion: int4(&seal.KeyVersion),
			TsaProfile: seal.TSAProfile, SealedAt: pg.Timestamp(&seal.SealedAt), Protected: pg.Text(&seal.Protected), TenantID: tenantID, ID: id,
		})
		return err
	})
}

func (s *Store) LatestSealedPriceDecision(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID, round int) (*sealing.PriceDecisionRef, error) {
	var out *sealing.PriceDecisionRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, e := q.GetLatestSealedPriceDecision(ctx, sqlcgen.GetLatestSealedPriceDecisionParams{
			TenantID: tenantID, TenderID: tenderID, DeliverableID: pg.UUID(&deliverableID), OfferRound: int4(&round),
		})
		if e == nil {
			out = &sealing.PriceDecisionRef{ID: row.ID, SealedAt: *pg.FromTimestamp(row.SealedAt)}
		}
		return e
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	return out, err
}

func (s *Store) SealedRevisedOfferMakes(ctx context.Context, tenantID, tenderID uuid.UUID) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountSealedRevisedOfferMakes(ctx, sqlcgen.CountSealedRevisedOfferMakesParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return int(n), err
}

func artifact(r sqlcgen.Artifact) sealing.Artifact {
	a := sealing.Artifact{
		ID: r.ID, TenantID: r.TenantID, DeliverableID: r.DeliverableID, RenderingTemplate: r.RenderingTemplate,
		State: sealing.ArtifactState(r.State), RenderedObjectKey: r.RenderedObjectKey, RenderedHash: r.RenderedHash,
		RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
		SealedObjectKey: pg.FromText(r.SealedObjectKey), SealedHash: pg.FromText(r.SealedHash), EmbeddedFileHash: pg.FromText(r.EmbeddedFileHash),
		ApproverID: pg.FromUUID(r.ApproverSubjectID), ApproverDepartmentID: pg.FromUUID(r.ApproverDepartmentID),
		SignatureImageHash: pg.FromText(r.SignatureImageHash), AuthTime: pg.FromTimestamp(r.AuthTime), SealingKeyVersion: fromInt4(r.SealingKeyVersion),
		SealedAt: pg.FromTimestamp(r.SealedAt), Protected: pg.FromText(r.Protected), TwoPersonRuleWaiverID: pg.FromUUID(r.TwoPersonRuleWaiverID),
	}
	if r.SealingKeyVersion.Valid {
		profile := r.TsaProfile
		a.TSAProfile = &profile
	}
	_ = json.Unmarshal(r.SourceVersions, &a.SourceVersions)
	return a
}
