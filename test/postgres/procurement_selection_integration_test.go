//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
)

// selOffer gives the invitation an offer amount.
func selOffer(t *testing.T, inv uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET offer_amount = 1250.50, offer_currency = 'AED' WHERE id = $1`, inv)
	require.NoError(t, err)
}

func TestPackagesCheckSelectionAcceptsAnOfferOfAPackageUnderEvaluation(t *testing.T) {
	for _, status := range []string{"offer_received", "late"} {
		t.Run(status, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg := e.pkg(t, e.tender, "under_evaluation", mvsDue)
			inv := e.invitation(t, pkg, status)
			selOffer(t, inv)

			require.NoError(t, e.svc.CheckSelection(e.ctx, e.tenant, e.tender, pkg, inv))
		})
	}
}

func TestPackagesCheckSelectionRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *mvsEnv) (pkg, inv uuid.UUID)
		code  string
	}{
		{name: "a Package not under evaluation", code: "DECISION_REFERENCE_INVALID",
			setup: func(t *testing.T, e *mvsEnv) (uuid.UUID, uuid.UUID) {
				pkg := e.pkg(t, e.tender, "offers_received", mvsDue)
				inv := e.invitation(t, pkg, "offer_received")
				selOffer(t, inv)
				return pkg, inv
			}},
		{name: "a Package of another Tender", code: "DECISION_REFERENCE_INVALID",
			setup: func(t *testing.T, e *mvsEnv) (uuid.UUID, uuid.UUID) {
				other := uuid.New()
				require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.tenant))
				pkg := e.pkg(t, other, "under_evaluation", mvsDue)
				inv := e.invitation(t, pkg, "offer_received")
				selOffer(t, inv)
				return pkg, inv
			}},
		{name: "an invitation of another Package", code: "DECISION_REFERENCE_INVALID",
			setup: func(t *testing.T, e *mvsEnv) (uuid.UUID, uuid.UUID) {
				pkg := e.pkg(t, e.tender, "under_evaluation", mvsDue)
				inv := e.invitation(t, e.pkg(t, e.tender, "under_evaluation", mvsDue), "offer_received")
				selOffer(t, inv)
				return pkg, inv
			}},
		{name: "an invitation that declined", code: "DECISION_REFERENCE_INVALID",
			setup: func(t *testing.T, e *mvsEnv) (uuid.UUID, uuid.UUID) {
				pkg := e.pkg(t, e.tender, "under_evaluation", mvsDue)
				return pkg, e.invitation(t, pkg, "declined")
			}},
		{name: "an offer with no amount", code: "SELECTED_OFFER_MISSING",
			setup: func(t *testing.T, e *mvsEnv) (uuid.UUID, uuid.UUID) {
				pkg := e.pkg(t, e.tender, "under_evaluation", mvsDue)
				return pkg, e.invitation(t, pkg, "offer_received")
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg, inv := c.setup(t, e)

			err := e.svc.CheckSelection(e.ctx, e.tenant, e.tender, pkg, inv)

			assert.Equal(t, c.code, codeName(t, err))
		})
	}
}

func TestPackagesApplySelectionSelectsTheOfferAndMovesThePackage(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "under_evaluation", mvsDue)
	inv := e.invitation(t, pkg, "offer_received")
	selOffer(t, inv)
	at := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)

	err := e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.ApplySelection(ctx, e.admin, e.tender, pkg, inv, at)
	})

	require.NoError(t, err)
	assert.Equal(t, "selected", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, pkg))
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM invitation WHERE id = $1 AND selected_at = $2`, inv, at),
		"the selection time is the seal time (§7.4.5)")
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageMoved'
		AND payload->>'package_id' = $2 AND payload->>'from_state' = 'under_evaluation' AND payload->>'to_state' = 'selected'`,
		e.tender, pkg.String()))
}

func TestPackagesApplySelectionRefusesWhatMovedWhileTheDecisionWaited(t *testing.T) {
	cases := []struct {
		name  string
		move  func(t *testing.T, pkg, inv uuid.UUID)
		code  string
		state string
	}{
		{name: "the Package was abandoned", code: "PACKAGE_STATE_INVALID", state: "abandoned",
			move: func(t *testing.T, pkg, _ uuid.UUID) {
				_, err := admin(t).Exec(context.Background(), `UPDATE package SET state = 'abandoned', abandon_reason = 'by_user' WHERE id = $1`, pkg)
				require.NoError(t, err)
			}},
		{name: "the invitation was withdrawn", code: "SELECTED_OFFER_MISSING", state: "under_evaluation",
			move: func(t *testing.T, _, inv uuid.UUID) {
				_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET status = 'withdrawn', withdrawn_reason = 'vendor_withdrew'
					WHERE id = $1`, inv)
				require.NoError(t, err)
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg := e.pkg(t, e.tender, "under_evaluation", mvsDue)
			inv := e.invitation(t, pkg, "offer_received")
			selOffer(t, inv)
			c.move(t, pkg, inv)

			err := e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
				return e.svc.ApplySelection(ctx, e.admin, e.tender, pkg, inv, time.Now())
			})

			assert.Equal(t, c.code, codeName(t, err))
			assert.Equal(t, c.state, mvsText(t, `SELECT state::text FROM package WHERE id = $1`, pkg))
			assert.Equal(t, 0, mvsCount(t, `SELECT count(*) FROM invitation WHERE id = $1 AND selected_at IS NOT NULL`, inv))
		})
	}
}
