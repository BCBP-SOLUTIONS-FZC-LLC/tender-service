package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	axisRegime       = "regime"
	axisStructure    = "structure"
	kindConfirmation = "confirmation"
	kindCorrection   = "correction"
	reasonRegime     = "regime_or_structure_changed"
)

// WithClassification names the profile source the classification checks against, the documents module that flags an
// addendum, and the authoring module's required-document check (§7.1.7, §7.2.20).
func (s *Tenders) WithClassification(profiles port.ProfileSource, flagger portlc.AddendumFlagger, required portauth.RequiredDocuments) *Tenders {
	s.profiles, s.flagger, s.required = profiles, flagger, required
	return s
}

// Classification is a person's Regime and Structure, each optional, with a note.
type Classification struct {
	Regime    *string
	Structure *string
	Note      *string
}

// Classify confirms or corrects the Tender's Regime and Structure. A change after the Tender left Received flags the
// latest version as a possible addendum, and a Regime change re-runs the required-document check (§7.1.7, §7.2.20).
func (s *Tenders) Classify(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in Classification) (lifecycle.Tender, error) {
	if err := s.access.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return lifecycle.Tender{}, err
	}
	current, err := s.load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return lifecycle.Tender{}, err
	}
	if in.Regime == nil && in.Structure == nil {
		return lifecycle.Tender{}, errcode.New(errcode.ClassificationEmpty, "")
	}
	prof, err := s.profiles.Latest(ctx, id.TenantID)
	if err != nil {
		return lifecycle.Tender{}, err
	}
	if (in.Regime != nil && !prof.HasRegime(*in.Regime)) || (in.Structure != nil && !prof.HasStructure(*in.Structure)) {
		return lifecycle.Tender{}, errcode.New(errcode.ProfileClassificationUnknown, "")
	}
	entryID := s.newID()
	var text *evidence.Text
	if in.Note != nil {
		if text, err = write.EntryText(ctx, s.crypto, id, entryID, map[string]string{"note": *in.Note}); err != nil {
			return lifecycle.Tender{}, err
		}
	}
	var required profile.RequiredDocumentsInput
	if s.required != nil && differs(current.Regime, in.Regime) {
		if required, err = s.required.PrepareRequiredDocuments(ctx, id.TenantID, in.Regime); err != nil {
			return lifecycle.Tender{}, err
		}
	}
	var out lifecycle.Tender
	_, _, err = s.writes.Local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
		return idempotency.Result{}, s.classify(ctx, id, tenderID, in, entryID, text, required, &out)
	})
	return out, err
}

func (s *Tenders) classify(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in Classification, entryID uuid.UUID,
	text *evidence.Text, required profile.RequiredDocumentsInput, out *lifecycle.Tender,
) error {
	t, err := s.lock(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	if *out, err = s.store.SetClassification(ctx, id.TenantID, tenderID, in.Regime, in.Structure); err != nil {
		return err
	}
	regimeChanged, structureChanged := differs(t.Regime, in.Regime), differs(t.Structure, in.Structure)
	for _, ax := range []struct {
		name      string
		prev, val *string
		changed   bool
	}{{axisRegime, t.Regime, in.Regime, regimeChanged}, {axisStructure, t.Structure, in.Structure, structureChanged}} {
		if ax.val == nil {
			continue
		}
		kind := kindConfirmation
		if ax.changed {
			kind = kindCorrection
		}
		facts := map[string]any{"axis": ax.name, "previous": opt(ax.prev), "value": *ax.val, "kind": kind}
		draft := evidence.Draft{
			ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: lifecycle.EntryClassified,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
		}
		if text != nil {
			draft.ID, draft.Text, facts["note_sha256"] = entryID, text, text.SHA256
			text = nil
		}
		if _, err := s.evidence.Append(ctx, draft); err != nil {
			return err
		}
	}
	if err := s.enqueue(ctx, *out, lifecycle.EventClassified, map[string]any{
		"tender_id": out.ID, "regime": opt(out.Regime), "structure": opt(out.Structure),
	}); err != nil {
		return err
	}
	if (regimeChanged || structureChanged) && t.State != lifecycle.StateReceived && s.flagger != nil {
		if err := s.flagger.FlagLatest(ctx, id, *out, reasonRegime); err != nil {
			return err
		}
	}
	if regimeChanged && s.required != nil {
		return s.required.CheckRequiredDocuments(ctx, id, tenderID, required)
	}
	return nil
}

func differs(prev, next *string) bool {
	return next != nil && (prev == nil || *prev != *next)
}

func opt(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
