package lifecycle

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// stageHeldBound is the most Stages of one Tender the check reads.
const stageHeldBound = 1000

// StageTriggers is the stage trigger check of §7.1.34.
type StageTriggers struct {
	tx       port.Transactor
	store    portlc.Store
	profiles port.ProfileSource
	outbox   port.OnceOutbox
	log      port.Logger
}

var _ portlc.StageTriggers = (*StageTriggers)(nil)

func NewStageTriggers(tx port.Transactor, store portlc.Store, profiles port.ProfileSource, out port.OnceOutbox, log port.Logger) *StageTriggers {
	return &StageTriggers{tx: tx, store: store, profiles: profiles, outbox: out, log: log}
}

// DocumentRole enqueues TenderStageTriggerMet for each stage type the role triggers and the Tender holds no Stage of.
func (s *StageTriggers) DocumentRole(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, role string) {
	if err := s.documentRole(ctx, tenantID, tenderID, versionID, role); err != nil {
		s.log.Error("stage trigger check failed", map[string]any{
			"tenant_id": tenantID.String(), "tender_id": tenderID.String(), "fact_id": versionID.String(), "error": err.Error(),
		})
	}
}

func (s *StageTriggers) documentRole(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, role string) error {
	prof, err := s.profiles.Latest(ctx, tenantID)
	if err != nil {
		return err
	}
	types := prof.StageTypesTriggeredByRole(role)
	if len(types) == 0 {
		return nil
	}
	return s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		t, err := s.store.GetForUpdate(ctx, tenantID, tenderID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return nil
		}
		if err != nil || !t.State.TakesStageTriggerNotice() {
			return err
		}
		held, err := s.store.Stages(ctx, tenantID, tenderID, false, nil, stageHeldBound)
		if err != nil {
			return err
		}
		for _, stageType := range types {
			if slices.ContainsFunc(held, func(st lifecycle.Stage) bool { return st.Type == stageType }) {
				continue
			}
			_, err := s.outbox.EnqueueOnce(ctx, lifecycle.StageTriggerEnvelopeID(tenderID, stageType, versionID), port.Event{
				Type: lifecycle.EventStageTriggerMet, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
				Payload: lifecycle.StageTriggerPayload(tenderID, stageType, profile.TriggerDocumentRole, versionID),
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}
