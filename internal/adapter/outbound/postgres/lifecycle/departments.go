package lifecycle

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// ShareDepartment adds the share. A share that exists, or a restricted Tender,
// matches no row and reports no change.
func (s *Store) ShareDepartment(ctx context.Context, tenantID, tenderID, departmentID uuid.UUID) (lifecycle.Tender, bool, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.AddSharedDepartment(ctx, sqlcgen.AddSharedDepartmentParams{TenantID: tenantID, ID: tenderID, DepartmentID: departmentID})
		return e
	})
	if pgcommon.IsCheckViolation(err) {
		return lifecycle.Tender{}, false, lifecycle.ErrShareLimit
	}
	return changed(row, err)
}

func (s *Store) UnshareDepartment(ctx context.Context, tenantID, tenderID, departmentID uuid.UUID) (lifecycle.Tender, bool, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RemoveSharedDepartment(ctx, sqlcgen.RemoveSharedDepartmentParams{TenantID: tenantID, ID: tenderID, DepartmentID: departmentID})
		return e
	})
	return changed(row, err)
}

// Restrict marks the Tender restricted and clears its shares in one statement.
// A Tender already restricted matches no row (§7.1.27 step 4).
func (s *Store) Restrict(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, bool, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RestrictTender(ctx, sqlcgen.RestrictTenderParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	return changed(row, err)
}

func (s *Store) RaiseDepartmentsVersion(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RaiseDepartmentsVersion(ctx, sqlcgen.RaiseDepartmentsVersionParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	if err != nil {
		return lifecycle.Tender{}, err
	}
	return tender(row), nil
}

func changed(row sqlcgen.Tender, err error) (lifecycle.Tender, bool, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.Tender{}, false, nil
	}
	if err != nil {
		return lifecycle.Tender{}, false, err
	}
	return tender(row), true, nil
}
