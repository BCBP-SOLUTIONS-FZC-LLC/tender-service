//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// issRecord inserts a vendor_package record of the Package that names the document, as an earlier issue left it.
func issRecord(t *testing.T, e *mvsEnv, pkg uuid.UUID, about *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, package_id, about_document_version_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, 'vendor_package', 'email', now(), $4, $5, $6, 'k', 'h', 1, now())`, id, e.tenant, e.tender, uuid.New(), pkg, about)
	require.NoError(t, err)
	return id
}

func TestPackagesCheckIssueAnswersTheVendorsOfTheNamedInvitations(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "drafting", mvsDue)
	a, b := e.invitation(t, pkg, "invited"), e.invitation(t, pkg, "invited")

	vendors, err := e.svc.CheckIssue(e.ctx, e.proc, e.tender, pkg, e.version(t, pkg), []uuid.UUID{b, a}, nil)

	require.NoError(t, err)
	assert.Equal(t, []string{
		mvsText(t, `SELECT vendor_id::text FROM invitation WHERE id = $1`, b),
		mvsText(t, `SELECT vendor_id::text FROM invitation WHERE id = $1`, a),
	}, []string{vendors[0].String(), vendors[1].String()})
}

func TestPackagesCheckIssueRefusals(t *testing.T) {
	cases := []struct {
		name  string
		state string
		setup func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID)
		code  string
		field string
	}{
		{name: "a caller outside Procurement, Tender/BD and Tender Admin", state: "drafting", code: "ROLE_INSUFFICIENT",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				other := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}
				return other, e.version(t, pkg), []uuid.UUID{e.invitation(t, pkg, "invited")}, nil
			}},
		{name: "a stale version", state: "drafting", code: "OPTIMISTIC_LOCK_CONFLICT",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				return e.proc, e.version(t, pkg) + 1, []uuid.UUID{e.invitation(t, pkg, "invited")}, nil
			}},
		{name: "a selected Package", state: "selected", code: "PACKAGE_STATE_INVALID",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				return e.proc, e.version(t, pkg), []uuid.UUID{uuid.New()}, nil
			}},
		{name: "an addendum to a drafting Package", state: "drafting", code: "PACKAGE_STATE_INVALID",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				doc := insertDocumentVersion(t, e.tenant, e.tender)
				return e.proc, e.version(t, pkg), []uuid.UUID{e.invitation(t, pkg, "invited")}, &doc
			}},
		{name: "a Package without an offer due date", state: "drafting", code: "OFFER_DUE_DATE_REQUIRED",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				_, err := admin(t).Exec(context.Background(), `UPDATE package SET offer_due_at = NULL WHERE id = $1`, pkg)
				require.NoError(t, err)
				return e.proc, e.version(t, pkg), []uuid.UUID{e.invitation(t, pkg, "invited")}, nil
			}},
		{name: "no invitation named", state: "drafting", code: "PACKAGE_HAS_NO_BIDDERS",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				return e.proc, e.version(t, pkg), nil, nil
			}},
		{name: "a declined invitation", state: "issued", code: "SUBMISSION_REFERENCE_INVALID", field: "invitation_ids",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				return e.proc, e.version(t, pkg), []uuid.UUID{e.invitation(t, pkg, "declined")}, nil
			}},
		{name: "an invitation of another Package", state: "drafting", code: "SUBMISSION_REFERENCE_INVALID", field: "invitation_ids",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				return e.proc, e.version(t, pkg), []uuid.UUID{e.invitation(t, e.pkg(t, e.tender, "drafting", mvsDue), "invited")}, nil
			}},
		{name: "a document already issued to the Package", state: "issued", code: "ISSUE_NOT_PROPOSED",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				doc := insertDocumentVersion(t, e.tenant, e.tender)
				issRecord(t, e, pkg, &doc)
				return e.proc, e.version(t, pkg), []uuid.UUID{e.invitation(t, pkg, "acknowledged")}, &doc
			}},
		{name: "a Package of another Tender", state: "drafting", code: "PACKAGE_NOT_FOUND",
			setup: func(t *testing.T, e *mvsEnv, _ uuid.UUID) (identity.Identity, int64, []uuid.UUID, *uuid.UUID) {
				return e.proc, 1, []uuid.UUID{uuid.New()}, nil
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg := e.pkg(t, e.tender, c.state, mvsDue)
			id, version, invitations, about := c.setup(t, e, pkg)
			target := pkg
			if c.code == "PACKAGE_NOT_FOUND" {
				target = uuid.New()
			}

			_, err := e.svc.CheckIssue(e.ctx, id, e.tender, target, version, invitations, about)

			assert.Equal(t, c.code, codeName(t, err))
			if c.field != "" {
				assert.Equal(t, c.field, mvsField(t, err))
			}
		})
	}
}

func TestPackagesApplyIssueMovesAFirstIssueAndMarksTheInvitations(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "drafting", mvsDue)
	named, other := e.invitation(t, pkg, "invited"), e.invitation(t, pkg, "invited")
	record := issRecord(t, e, pkg, nil)

	err := e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.ApplyIssue(ctx, e.proc, e.tender, pkg, e.version(t, pkg), []uuid.UUID{named}, nil, record)
	})

	require.NoError(t, err)
	assert.Equal(t, "issued", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, pkg))
	assert.Equal(t, record.String(), mvsText(t, `SELECT issued_submission_id::text FROM invitation WHERE id = $1`, named))
	assert.Equal(t, 0, mvsCount(t, `SELECT count(*) FROM invitation WHERE id = $1 AND issued_submission_id IS NOT NULL`, other),
		"a vendor left out of the request is not reached (§7.5.2 step 7)")
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageMoved'
		AND payload->>'package_id' = $2 AND payload->>'from_state' = 'drafting' AND payload->>'to_state' = 'issued'`, e.tender, pkg.String()))
}

func TestPackagesApplyIssueOfAnAddendumLeavesTheStateAndTheFirstIssuingRecord(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "issued", mvsDue)
	inv := e.invitation(t, pkg, "acknowledged")
	first := issRecord(t, e, pkg, nil)
	_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET issued_submission_id = $2 WHERE id = $1`, inv, first)
	require.NoError(t, err)
	doc := insertDocumentVersion(t, e.tenant, e.tender)
	addendum := issRecord(t, e, pkg, &doc)

	err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.ApplyIssue(ctx, e.proc, e.tender, pkg, e.version(t, pkg), []uuid.UUID{inv}, &doc, addendum)
	})

	require.NoError(t, err)
	assert.Equal(t, "issued", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, pkg))
	assert.Equal(t, first.String(), mvsText(t, `SELECT issued_submission_id::text FROM invitation WHERE id = $1`, inv))
	assert.Equal(t, 0, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageMoved'`, e.tender))
}

func TestPackagesApplyIssueRefusesAPackageThatMovedSinceTheCheck(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "drafting", mvsDue)
	inv := e.invitation(t, pkg, "invited")
	version := e.version(t, pkg)
	_, err := admin(t).Exec(context.Background(), `UPDATE package SET name = 'Renamed' WHERE id = $1`, pkg)
	require.NoError(t, err)
	record := issRecord(t, e, pkg, nil)

	err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.ApplyIssue(ctx, e.proc, e.tender, pkg, version, []uuid.UUID{inv}, nil, record)
	})

	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
}

func TestPackagesApplyIssueRefusesAnInvitationThatChangedSinceTheCheck(t *testing.T) {
	for name, change := range map[string]string{
		"withdrawn": `UPDATE invitation SET status = 'withdrawn', withdrawn_reason = 'vendor_withdrew' WHERE id = $1`,
		"removed":   `DELETE FROM invitation WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg := e.pkg(t, e.tender, "drafting", mvsDue)
			kept, changed := e.invitation(t, pkg, "invited"), e.invitation(t, pkg, "invited")
			version := e.version(t, pkg)
			_, err := admin(t).Exec(context.Background(), change, changed)
			require.NoError(t, err)
			record := issRecord(t, e, pkg, nil)

			err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
				return e.svc.ApplyIssue(ctx, e.proc, e.tender, pkg, version, []uuid.UUID{kept, changed}, nil, record)
			})

			assert.Equal(t, "SUBMISSION_REFERENCE_INVALID", codeName(t, err),
				"the invitations are checked again under the Package lock, so the sealed record names only open invitations (§7.4.15 step 10)")
			assert.Equal(t, "drafting", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, pkg))
		})
	}
}

func TestPackagesApplyIssueRefusesAnAddendumThatWentSinceTheCheck(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "issued", mvsDue)
	invitation := e.invitation(t, pkg, "invited")
	doc := insertDocumentVersion(t, e.tenant, e.tender)
	version := e.version(t, pkg)
	_, err := e.svc.CheckIssue(e.ctx, e.proc, e.tender, pkg, version, []uuid.UUID{invitation}, &doc)
	require.NoError(t, err)
	issRecord(t, e, pkg, &doc)
	record := issRecord(t, e, pkg, &doc)

	err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.ApplyIssue(ctx, e.proc, e.tender, pkg, version, []uuid.UUID{invitation}, &doc, record)
	})

	assert.Equal(t, "ISSUE_NOT_PROPOSED", codeName(t, err),
		"an addendum issue keeps the Package's record version, so the check is repeated under the Package lock (§7.5.2)")
}

func TestPackagesApplyIssueDoesNotCountTheRecordBeingWritten(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "issued", mvsDue)
	invitation := e.invitation(t, pkg, "invited")
	doc := insertDocumentVersion(t, e.tenant, e.tender)
	version := e.version(t, pkg)
	record := issRecord(t, e, pkg, &doc)

	err := e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.ApplyIssue(ctx, e.proc, e.tender, pkg, version, []uuid.UUID{invitation}, &doc, record)
	})

	require.NoError(t, err)
}
