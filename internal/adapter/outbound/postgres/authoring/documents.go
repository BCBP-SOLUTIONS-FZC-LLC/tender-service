package authoring

import (
	"context"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

func (s *Store) SectionsWrittenAgainst(ctx context.Context, tenantID, tenderID, ktiVersionID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.SectionsWrittenAgainstKTI(ctx, sqlcgen.SectionsWrittenAgainstKTIParams{
			TenantID: tenantID, TenderID: tenderID, KtiVersionID: pg.UUID(&ktiVersionID),
		})
		return e
	})
	return ok, err
}

func (s *Store) LiveDocumentRoles(ctx context.Context, tenantID, tenderID uuid.UUID) ([]string, error) {
	var roles []string
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		roles, e = q.LiveDocumentRoles(ctx, sqlcgen.LiveDocumentRolesParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)})
		return e
	})
	return roles, err
}

func (s *Store) ChainSeq(ctx context.Context, tenantID, chain uuid.UUID) (int64, error) {
	var seq int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		seq, e = q.ChainHeadSeq(ctx, sqlcgen.ChainHeadSeqParams{TenantID: tenantID, ChainKey: chain})
		return e
	})
	return seq, err
}

func (s *Store) CitingVersions(ctx context.Context, tenantID, documentVersionID uuid.UUID) ([]portauth.Citing, error) {
	var rows []sqlcgen.ListSectionVersionsCitingDocumentRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListSectionVersionsCitingDocument(ctx, sqlcgen.ListSectionVersionsCitingDocumentParams{
			TenantID: tenantID, DocumentVersionID: documentVersionID,
		})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListSectionVersionsCitingDocumentRow) portauth.Citing {
		return portauth.Citing{ContentVersionID: r.ID, SectionID: r.SectionID, DeliverableID: r.DeliverableID}
	}), err
}
