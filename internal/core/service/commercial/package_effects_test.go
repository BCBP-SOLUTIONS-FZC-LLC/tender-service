package commercial

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestInvitationEffectsPassOnADependencyFailure(t *testing.T) {
	actor := evidence.JobActor("job")
	flows := map[string]func(r *ivRig) error{
		"WithdrawOpen": func(r *ivRig) error {
			r.withdrawn = []commercial.Invitation{r.inv, r.inv}
			return r.svc.WithdrawOpen(context.Background(), actor, "trace", r.tenant, r.tender.ID, []uuid.UUID{r.pkg.ID})
		},
		"WithdrawSelected": func(r *ivRig) error {
			return r.svc.WithdrawSelected(context.Background(), actor, "trace", r.tenant, r.tender.ID, r.pkg.ID, 1, "vendor_withdrew")
		},
		"IssueVendors": func(r *ivRig) error {
			_, err := r.svc.IssueVendors(context.Background(), r.tenant, r.tender.ID, r.pkg.ID, 1, []uuid.UUID{r.inv.ID, r.inv.ID})
			return err
		},
		"RecordVendors": func(r *ivRig) error {
			r.inv.Status, r.inv.Round = commercial.InvitationWithdrawn, 1
			vendors, err := r.svc.RecordVendors(context.Background(), r.tenant, r.tender.ID, r.pkg.ID, []uuid.UUID{r.inv.ID})
			if err == nil {
				assert.Equal(t, []uuid.UUID{r.inv.VendorID}, vendors, "§7.4.16 step 4 any status")
			}
			return err
		},
		"MarkIssued": func(r *ivRig) error {
			return r.svc.MarkIssued(context.Background(), r.tenant, r.pkg.ID, 1, []uuid.UUID{r.inv.ID}, uuid.New())
		},
		"CloseRound": func(r *ivRig) error {
			r.closed = []commercial.Invitation{r.inv, r.inv}
			return r.svc.CloseRound(context.Background(), actor, r.tenant, r.tender.ID, r.pkg.ID, 1)
		},
		"RoundOffers": func(r *ivRig) error {
			_, err := r.svc.RoundOffers(context.Background(), r.tenant, r.pkg.ID, 1)
			return err
		},
		"CheckVendor": func(r *ivRig) error { return r.svc.CheckVendor(context.Background(), r.tenant, r.vendor.ID) },
		"OfferArrived": func(r *ivRig) error {
			moved, err := r.svc.OfferArrived(context.Background(), actor, "trace", r.tenant, r.tender.ID, r.pkg.ID, r.vendor.ID, r.now)
			if err == nil {
				assert.True(t, moved, "§7.5.7 step 2 an invitation that moves is reported")
			}
			return err
		},
		"CheckSelectable": func(r *ivRig) error {
			r.inv.Status = commercial.InvitationOfferReceived
			amount := "10"
			r.inv.OfferAmount = &amount
			return r.svc.CheckSelectable(context.Background(), r.tenant, r.tender.ID, r.pkg.ID, 1, r.inv.ID)
		},
		"Select": func(r *ivRig) error {
			return r.svc.Select(context.Background(), r.tenant, r.pkg.ID, 1, r.inv.ID, r.now)
		},
	}
	for name, run := range flows {
		t.Run(name, func(t *testing.T) {
			ivSweep(t, newIvRig, run)
		})
	}
}

func TestInvitationEffectsRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("an issue naming an invitation that is not open in the round", func(t *testing.T) {
		r := newIvRig(t)
		r.inv.Status = commercial.InvitationWithdrawn

		_, err := r.svc.IssueVendors(ctx, r.tenant, r.tender.ID, r.pkg.ID, 1, []uuid.UUID{r.inv.ID})

		assert.Equal(t, errcode.SubmissionReferenceInvalid, ivCode(t, err), "§7.4.15 step 10")
	})
	t.Run("an issue naming an invitation of another round", func(t *testing.T) {
		r := newIvRig(t)

		_, err := r.svc.IssueVendors(ctx, r.tenant, r.tender.ID, r.pkg.ID, 2, []uuid.UUID{r.inv.ID})

		assert.Equal(t, errcode.SubmissionReferenceInvalid, ivCode(t, err), "§7.4.15 step 10")
	})
	t.Run("an issue naming an invitation that does not exist", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["get"] = commercial.ErrNotFound

		_, err := r.svc.IssueVendors(ctx, r.tenant, r.tender.ID, r.pkg.ID, 1, []uuid.UUID{r.inv.ID})

		assert.Equal(t, errcode.SubmissionReferenceInvalid, ivCode(t, err), "§7.4.15 step 10")
	})
	t.Run("a vendor the tenant does not hold", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["vendor"] = commercial.ErrNotFound

		assert.Equal(t, errcode.VendorNotFound, ivCode(t, r.svc.CheckVendor(ctx, r.tenant, r.vendor.ID)), "§7.5.7 step 1")
	})
	t.Run("a selection of an invitation with no offer", func(t *testing.T) {
		r := newIvRig(t)
		r.inv.Status = commercial.InvitationOfferReceived

		err := r.svc.CheckSelectable(ctx, r.tenant, r.tender.ID, r.pkg.ID, 1, r.inv.ID)

		assert.Equal(t, errcode.SelectedOfferMissing, ivCode(t, err), "§7.4.2 step 11")
	})
	t.Run("a selection of an invitation that holds no offer", func(t *testing.T) {
		r := newIvRig(t)

		err := r.svc.CheckSelectable(ctx, r.tenant, r.tender.ID, r.pkg.ID, 1, r.inv.ID)

		assert.Equal(t, errcode.DecisionReferenceInvalid, ivCode(t, err), "§7.4.2 step 11")
	})
	t.Run("a selection of an invitation that does not exist", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["get"] = commercial.ErrNotFound

		err := r.svc.CheckSelectable(ctx, r.tenant, r.tender.ID, r.pkg.ID, 1, r.inv.ID)

		assert.Equal(t, errcode.DecisionReferenceInvalid, ivCode(t, err), "§7.4.2 step 11")
	})
	t.Run("a seal of an invitation that can no longer be selected", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["select"] = commercial.ErrNotFound

		err := r.svc.Select(ctx, r.tenant, r.pkg.ID, 1, r.inv.ID, r.now)

		assert.Equal(t, errcode.SelectedOfferMissing, ivCode(t, err), "§7.4.5")
	})
}

func TestInvitationEffectsLeaveWhatHasNothingToMove(t *testing.T) {
	ctx := context.Background()
	actor := evidence.JobActor("job")
	t.Run("a withdrawal of no Package", func(t *testing.T) {
		r := newIvRig(t)

		require.NoError(t, r.svc.WithdrawOpen(ctx, actor, "trace", r.tenant, r.tender.ID, nil))

		assert.Zero(t, r.steps, "§7.5.5 step 4 no Package, no read")
	})
	t.Run("a re-tender of a round with no live selection", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["withdrawSelected"] = commercial.ErrNotFound

		require.NoError(t, r.svc.WithdrawSelected(ctx, actor, "trace", r.tenant, r.tender.ID, r.pkg.ID, 1, "company_withdrew"))

		assert.Empty(t, r.appended, "§7.5.4 step 6 nothing withdrawn, nothing recorded")
	})
	t.Run("an offer from a vendor with no invitation that moves", func(t *testing.T) {
		r := newIvRig(t)
		r.storeErr["arrived"] = commercial.ErrNotFound

		moved, err := r.svc.OfferArrived(ctx, actor, "trace", r.tenant, r.tender.ID, r.pkg.ID, r.vendor.ID, r.now)

		require.NoError(t, err)
		assert.False(t, moved, "§7.5.7 step 2")
		assert.Empty(t, r.appended)
	})
}
