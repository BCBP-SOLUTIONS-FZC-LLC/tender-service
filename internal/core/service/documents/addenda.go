package documents

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultAddendum = "addendum_decision"

// flagVersion adds reasons to a version's addendum flag and appends AddendumFlagged when the flag took, inside the
// caller's transaction. A decided or deleted version is left alone (§7.2.13 step 2).
func flagVersion(ctx context.Context, keys portdoc.KeyStore, log port.EvidenceLog, actor evidence.Actor, trace string,
	tenantID, tenderID, versionID uuid.UUID, now time.Time, reasons ...string,
) error {
	flagged, err := keys.FlagAddendum(ctx, tenantID, versionID, reasons...)
	if err != nil || !flagged {
		return err
	}
	_, err = log.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: tenantID, ChainKey: tenderID, OccurredAt: now, EntryType: documents.EntryAddendumFlagged,
		Actor: actor, Payload: map[string]any{"document_version_id": versionID, "reasons": anySlice(reasons)}, TraceID: trace,
	})
	return err
}

func anySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// Addenda flags a version on a Regime or Structure change and records a Tender Admin's decision on a flag (§7.1.7
// step 6, §7.2.13).
type Addenda struct {
	tenders  portlc.TenderAccess
	store    portdoc.Store
	addenda  portdoc.AddendumStore
	keys     portdoc.KeyStore
	stages   portlc.GenericStages
	dates    portlc.KeyDates
	evidence port.EvidenceLog
	writes   *write.Runner
	now      func() time.Time
}

func NewAddenda(tenders portlc.TenderAccess, store portdoc.Store, addenda portdoc.AddendumStore, keys portdoc.KeyStore,
	stages portlc.GenericStages, dates portlc.KeyDates, log port.EvidenceLog, writes *write.Runner,
) *Addenda {
	return &Addenda{tenders: tenders, store: store, addenda: addenda, keys: keys, stages: stages, dates: dates, evidence: log,
		writes: writes, now: time.Now}
}

var _ portlc.AddendumFlagger = (*Addenda)(nil)

// FlagLatest flags the latest live version that arrived since the Tender left Received; none flags nothing.
func (a *Addenda) FlagLatest(ctx context.Context, id identity.Identity, t lifecycle.Tender, reason string) error {
	versionID, err := a.addenda.LatestSinceReceived(ctx, t.TenantID, t.ID)
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return flagVersion(ctx, a.keys, a.evidence, person(id), id.RequestID, t.TenantID, t.ID, versionID, a.now(), reason)
}

// Decided is a decision with the generic Stage a confirmation started.
type Decided struct {
	Version documents.Version
	StageID *uuid.UUID
}

// Decide records a Tender Admin's decision on a flagged version. A dismissal starts nothing; a confirmation starts the
// generic Stage as the confirming person's start, in the decision's transaction, and sends the start after the commit
// (§7.2.13 steps 3 to 11).
func (a *Addenda) Decide(ctx context.Context, id identity.Identity, key *write.Key, tenderID, documentID, versionID uuid.UUID,
	material bool, workflowID *uuid.UUID,
) (Decided, bool, error) {
	if res, done, err := a.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Decided{}, true, err
		}
		if _, err := a.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
			return Decided{}, true, err
		}
		return a.decided(ctx, id.TenantID, res.ID, versionID)
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		return Decided{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := a.tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Decided{}, false, err
	}
	v, err := a.store.Get(ctx, id.TenantID, versionID)
	if err := belongs(v, err, tenderID, documentID); err != nil {
		return Decided{}, false, err
	}
	if err := pending(v); err != nil {
		return Decided{}, false, err
	}
	var plan portlc.GenericPlan
	var stageID *uuid.UUID
	var holders []uuid.UUID
	if material {
		holders = a.tenders.Holders(ctx, t, id.UserID)
		if plan, err = a.stages.PlanGeneric(ctx, id, t, workflowID); err != nil {
			return Decided{}, false, err
		}
		sid := uuid.NewSHA1(id.TenantID, []byte("addendum-confirmation:"+key.Value))
		stageID = &sid
	}
	res, _, err := a.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		result := idempotency.Result{Status: 200, Type: resultAddendum, ID: versionID}
		if stageID != nil {
			result.ID = *stageID
		}
		locked, err := a.tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return result, err
		}
		if stageID != nil {
			if err := a.stages.InsertGeneric(ctx, id, tenderID, *stageID, plan); err != nil {
				return result, err
			}
		}
		out, err := a.addenda.DecideAddendum(ctx, id.TenantID, tenderID, versionID, material, id.UserID, stageID)
		if errors.Is(err, documents.ErrNotFound) {
			cur, rerr := a.store.Get(ctx, id.TenantID, versionID)
			if rerr != nil {
				return result, rerr
			}
			return result, pending(cur)
		}
		if err != nil {
			return result, err
		}
		e, err := a.evidence.Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: a.now(), EntryType: documents.EntryAddendumDecided,
			Actor: person(id), TraceID: id.RequestID,
			Payload: map[string]any{"document_version_id": versionID, "material": material, "decided_by": id.UserID, "stage_id": optUUID(stageID)},
		})
		if err != nil {
			return result, err
		}
		if material && slices.Contains(out.AddendumReasons, documents.ReasonDeadlineMoved) {
			return result, a.dates.Confirmed(ctx, locked, e.Seq, holders)
		}
		return result, nil
	})
	if err != nil {
		return Decided{}, false, err
	}
	if stageID != nil {
		a.stages.Start(ctx, id.TenantID, tenderID, *stageID)
	}
	return a.decided(ctx, id.TenantID, res.ID, versionID)
}

// pending refuses a version with no pending flag or a decided one (§7.2.13 step 4).
func pending(v documents.Version) error {
	switch {
	case v.AddendumMaterial != nil:
		return errcode.New(errcode.AddendumAlreadyDecided, "")
	case !v.AddendumPending() || v.DeletedAt != nil:
		return errcode.New(errcode.AddendumNotPending, "")
	}
	return nil
}

func (a *Addenda) decided(ctx context.Context, tenantID, resultID, versionID uuid.UUID) (Decided, bool, error) {
	v, err := a.store.Get(ctx, tenantID, versionID)
	if err != nil {
		return Decided{}, true, err
	}
	out := Decided{Version: v}
	if resultID != versionID {
		out.StageID = &resultID
	}
	return out, true, nil
}

func optUUID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}
