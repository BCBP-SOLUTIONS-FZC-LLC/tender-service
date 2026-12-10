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
	s.check(ctx, tenantID, tenderID, versionID, profile.TriggerDocumentRole, func(p profile.Profile) []string {
		return p.StageTypesTriggeredByRole(role)
	})
}

// KeyFields enqueues TenderStageTriggerMet for each stage type a found field of the Key Tender Information version
// triggers and the Tender holds no Stage of.
func (s *StageTriggers) KeyFields(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, found []portlc.KeyFieldValue) {
	s.check(ctx, tenantID, tenderID, versionID, profile.TriggerKeyField, func(p profile.Profile) []string {
		var types []string
		for _, f := range found {
			types = append(types, p.StageTypesTriggeredByField(f.Key, f.Value)...)
		}
		slices.Sort(types)
		return slices.Compact(types)
	})
}

// Decision enqueues TenderStageTriggerMet for each stage type the kind of a sealed decision triggers and the Tender holds
// no Stage of.
func (s *StageTriggers) Decision(ctx context.Context, tenantID, tenderID, decisionID uuid.UUID, kind string) {
	s.check(ctx, tenantID, tenderID, decisionID, profile.TriggerDecision, func(p profile.Profile) []string {
		return p.StageTypesTriggeredByDecision(kind)
	})
}

// check enqueues the notice of each stage type the fact meets and the Tender holds no Stage of, logging a failure.
func (s *StageTriggers) check(ctx context.Context, tenantID, tenderID, factID uuid.UUID, kind string, pick func(profile.Profile) []string) {
	if err := s.enqueue(ctx, tenantID, tenderID, factID, kind, pick); err != nil {
		s.log.Error("stage trigger check failed", map[string]any{
			"tenant_id": tenantID.String(), "tender_id": tenderID.String(), "fact_id": factID.String(), "trigger_kind": kind, "error": err.Error(),
		})
	}
}

func (s *StageTriggers) enqueue(ctx context.Context, tenantID, tenderID, factID uuid.UUID, kind string, pick func(profile.Profile) []string) error {
	prof, err := s.profiles.Latest(ctx, tenantID)
	if err != nil {
		return err
	}
	types := pick(prof)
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
			_, err := s.outbox.EnqueueOnce(ctx, lifecycle.StageTriggerEnvelopeID(tenderID, stageType, factID), port.Event{
				Type: lifecycle.EventStageTriggerMet, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
				Payload: lifecycle.StageTriggerPayload(tenderID, stageType, kind, factID),
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}
