package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

// withWaiverReasons sets two_person_rule_off_reason on each outcome that names a waiver, decrypting the reasons of the
// page in one batch call. An outcome made with the rule on, and one whose waiver reason an erasure replaced with a
// tombstone, carries none (§7.3.24 step 9).
func withWaiverReasons(ctx context.Context, store portauth.ReadStore, crypto port.Encrypter, tenantID uuid.UUID,
	outcomes []authoring.ReviewOutcome,
) ([]authoring.ReviewOutcome, error) {
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, o := range outcomes {
		if o.TwoPersonRuleWaiverID != nil && !seen[*o.TwoPersonRuleWaiverID] {
			seen[*o.TwoPersonRuleWaiverID] = true
			ids = append(ids, *o.TwoPersonRuleWaiverID)
		}
	}
	if len(ids) == 0 {
		return outcomes, nil
	}
	reasons, err := waiverReasons(ctx, store, crypto, tenantID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]authoring.ReviewOutcome, len(outcomes))
	for i, o := range outcomes {
		if o.TwoPersonRuleWaiverID != nil {
			o.TwoPersonRuleOffReason = reasons[*o.TwoPersonRuleWaiverID]
		}
		out[i] = o
	}
	return out, nil
}

// WaiverReasons answers the reasons for the sealing module's approved documents.
func (a *Authoring) WaiverReasons(ctx context.Context, tenantID uuid.UUID, waiverIDs []uuid.UUID) (map[uuid.UUID]*string, error) {
	return waiverReasons(ctx, a.d.Reads, a.d.Crypto, tenantID, waiverIDs)
}

func waiverReasons(ctx context.Context, store portauth.ReadStore, crypto port.Encrypter, tenantID uuid.UUID, ids []uuid.UUID,
) (map[uuid.UUID]*string, error) {
	waivers, err := store.Waivers(ctx, tenantID, ids)
	if err != nil {
		return nil, err
	}
	items := make([]port.Protected, len(waivers))
	for i, w := range waivers {
		items[i] = port.Protected{Table: authoring.TableWaiver, RowID: w.ID, Ciphertext: w.Protected}
	}
	plain, err := crypto.Decrypt(ctx, tenantID, items)
	if err != nil {
		return nil, err
	}
	reasons := make(map[uuid.UUID]*string, len(waivers))
	for i, w := range waivers {
		if reasons[w.ID], err = authoring.WaiverReason(plain[i]); err != nil {
			return nil, err
		}
	}
	return reasons, nil
}
