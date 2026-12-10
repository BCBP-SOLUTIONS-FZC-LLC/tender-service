package sealing

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

const (
	stepsJob = "decision_step"
	// stepRetryWindow is how long after its seal a decision's step is retried (§7.4.9 step 9).
	stepRetryWindow = 24 * time.Hour
	// codeRetryWindowElapsed is the local error code of that terminal failure (§11.2 rule 4).
	codeRetryWindowElapsed = "RETRY_WINDOW_ELAPSED"
	codeStepFailed         = "STEP_FAILED"
)

// StepsPass is one run of the decision step job: it claims the sealed decisions whose step is not confirmed completed,
// attempts each with the decider's identity, and ends the retries of a decision still incomplete 24 hours after its
// seal (§7.4.9 steps 8 and 9). It answers the steps it confirmed.
func (s *Decisions) StepsPass(ctx context.Context, batch int, lease time.Duration) (int, error) {
	refs, err := s.d.Store.ClaimStepRetries(ctx, lease, batch)
	if err != nil {
		return 0, err
	}
	done := 0
	var failed error
	for _, ref := range refs {
		var d sealing.Decision
		err := s.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			var e error
			d, e = s.d.Store.Decision(ctx, ref.TenantID, ref.ID)
			return e
		})
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if d.StepCompletedAt != nil {
			continue
		}
		who := identity.Identity{TenantID: d.TenantID, UserID: d.AccountableID, RequestID: stepsJob}
		switch s.attemptStep(ctx, who, d) {
		case stepCompleted:
			done++
		case stepPending:
			if d.SealedAt != nil && s.now().Sub(*d.SealedAt) >= stepRetryWindow {
				s.stepFailed(ctx, d, codeRetryWindowElapsed)
			}
		case stepStopped:
		}
	}
	return done, failed
}

// ReplayStep makes the one attempt of a Tender Admin's replay of a decision step failure (§7.4.9 step 10). An attempt
// that leaves the step open writes a new terminal-failure record, because the claim never takes the decision again.
func (s *Decisions) ReplayStep(ctx context.Context, tenantID, decisionID uuid.UUID) error {
	var d sealing.Decision
	err := s.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var e error
		d, e = s.d.Store.Decision(ctx, tenantID, decisionID)
		return e
	})
	if err != nil || d.StepCompletedAt != nil {
		return err
	}
	who := identity.Identity{TenantID: tenantID, UserID: d.AccountableID, RequestID: stepsJob}
	if s.attemptStep(ctx, who, d) == stepPending {
		s.stepFailed(ctx, d, codeStepFailed)
	}
	return nil
}
