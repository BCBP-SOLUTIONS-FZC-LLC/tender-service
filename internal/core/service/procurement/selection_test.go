package procurement

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

func TestPackagesSelectionPassesOnADependencyFailure(t *testing.T) {
	underEvaluation := func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageUnderEvaluation
		return r
	}
	pkSweep(t, underEvaluation, func(r *pkRig) error {
		return r.svc.CheckSelection(context.Background(), r.tenant, r.tender.ID, r.pkg.ID, uuid.New())
	})
	pkSweep(t, underEvaluation, func(r *pkRig) error {
		return r.svc.ApplySelection(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New(), r.now)
	})
}

func TestPackagesApplySelectionOfAPackageThatLeftEvaluationRefusesTheSeal(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived

	err := r.svc.ApplySelection(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New(), r.now)

	e, ok := errcode.As(err)
	require.True(t, ok, "§7.4.5 the seal is refused with a coded error, got %v", err)
	assert.Equal(t, errcode.PackageStateInvalid, e.Code, "§7.4.5 a Package that left under_evaluation refuses the seal")
	assert.Equal(t, "offers_received", e.Extensions["state"])
}
