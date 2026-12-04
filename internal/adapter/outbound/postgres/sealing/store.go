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

func artifact(r sqlcgen.Artifact) sealing.Artifact {
	a := sealing.Artifact{
		ID: r.ID, TenantID: r.TenantID, DeliverableID: r.DeliverableID, RenderingTemplate: r.RenderingTemplate,
		State: sealing.ArtifactState(r.State), RenderedObjectKey: r.RenderedObjectKey, RenderedHash: r.RenderedHash,
		RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	}
	_ = json.Unmarshal(r.SourceVersions, &a.SourceVersions)
	return a
}
