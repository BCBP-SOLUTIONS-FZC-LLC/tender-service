package sealing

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	// Result types of a recompute, which say whether a version was inserted when a repeated key replays it.
	resultRiskInserted  = "risk_profile_inserted"
	resultRiskUnchanged = "risk_profile_unchanged"
	// outcomeLimit is the number of earlier outcomes a computation reads (§7.4.20 step 3).
	outcomeLimit = 200
	// riskAttempts bounds the passes of a computation whose inputs moved between its reads and its lock.
	riskAttempts = 3
	riskJob      = "risk_profile"
)

// errInputsMoved is a computation whose inputs changed between its reads and the Tender row lock.
var errInputsMoved = errors.New("risk profile inputs moved")

type RiskDeps struct {
	Tx       port.Transactor
	Store    portseal.RiskStore
	Keys     portdoc.KeyReader
	Tenders  portlc.TenderAccess
	Profiles port.ProfileSource
	Scorer   portseal.RiskScorer
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Writes   *write.Runner
}

// Risk computes, reads and recomputes the Risk Profile of a Tender (§7.4.20, §7.4.21).
type Risk struct {
	d     RiskDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewRisk(d RiskDeps) *Risk {
	return &Risk{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// RiskResult is the answer of a recompute: the latest version, and whether this call inserted it.
type RiskResult struct {
	Profile    sealing.RiskProfile
	Recomputed bool
}

// Get reads the latest version, or the version named (§7.4.21 step 1).
func (r *Risk) Get(ctx context.Context, id identity.Identity, tenderID uuid.UUID, version *int) (sealing.RiskProfile, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return sealing.RiskProfile{}, err
	}
	var p sealing.RiskProfile
	var err error
	if version == nil {
		p, err = r.d.Store.LatestRisk(ctx, id.TenantID, tenderID)
	} else {
		p, err = r.d.Store.RiskByVersion(ctx, id.TenantID, tenderID, *version)
	}
	if errors.Is(err, sealing.ErrNotFound) {
		return p, errcode.New(errcode.RiskProfileNotFound, "")
	}
	return p, err
}

// Versions lists the versions newest first, those below before when it is set.
func (r *Risk) Versions(ctx context.Context, id identity.Identity, tenderID uuid.UUID, before *int, limit int) ([]sealing.RiskVersion, bool, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	rows, err := r.d.Store.RiskVersions(ctx, id.TenantID, tenderID, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	return rows, more, nil
}

// Recompute is the caller port of the Commercial module (port.RiskRecompute): the automatic computation after the
// change's transaction committed. Inputs that did not change insert nothing, and a Tender the computation cannot resolve
// is left for the risk reconciler.
func (r *Risk) Recompute(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	_, err := r.RiskRecompute(ctx, tenantID, tenderID)
	return err
}

// RecomputeByUser computes a new version of a Tender that is not closed when its inputs changed, otherwise it answers the
// latest version (§7.4.21). A Tender/BD user or a Tender Admin may ask.
func (r *Risk) RecomputeByUser(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID) (RiskResult, bool, error) {
	if res, done, err := r.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return RiskResult{}, false, err
		}
		return r.answered(ctx, id, tenderID, res)
	}
	if err := r.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return RiskResult{}, false, err
	}
	t, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return RiskResult{}, false, err
	}
	if t.State.Closed() {
		return RiskResult{}, false, errcode.New(errcode.TenderClosed, "")
	}
	actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
	for range riskAttempts {
		in, err := r.read(ctx, id.TenantID, tenderID)
		if err != nil {
			return RiskResult{}, false, err
		}
		var out RiskResult
		res, replayed, err := r.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
			p, inserted, err := r.apply(ctx, tenderID, in, actor, id.RequestID, false)
			if err != nil {
				return idempotency.Result{}, err
			}
			out = RiskResult{Profile: p, Recomputed: inserted}
			kind := resultRiskUnchanged
			if inserted {
				kind = resultRiskInserted
			}
			return idempotency.Result{Status: 200, Type: kind, ID: p.ID}, nil
		})
		if errors.Is(err, errInputsMoved) {
			continue
		}
		if err != nil {
			return RiskResult{}, false, err
		}
		if replayed {
			return r.answered(ctx, id, tenderID, res)
		}
		return out, false, nil
	}
	return RiskResult{}, false, errcode.New(errcode.OptimisticLockConflict, "")
}

// answered is the replay of a recompute: the version the first call answered, which the stored result names.
func (r *Risk) answered(ctx context.Context, id identity.Identity, tenderID uuid.UUID, res idempotency.Result) (RiskResult, bool, error) {
	ref, err := r.d.Store.RiskProfile(ctx, id.TenantID, tenderID, res.ID)
	if errors.Is(err, sealing.ErrNotFound) {
		err = errcode.New(errcode.RiskProfileNotFound, "")
	}
	if err != nil {
		return RiskResult{}, true, err
	}
	p, err := r.Get(ctx, id, tenderID, &ref.Version)
	return RiskResult{Profile: p, Recomputed: res.Type == resultRiskInserted}, true, err
}

// RiskRecompute is the automatic computation, which the step that stores a Key Tender Information version and every
// compliance write call after their own commit (§7.4.20 steps 1 to 12). It runs in its own transactions, because it
// locks the Tender row and reads the key service before it does. It reports whether it inserted a version. A Tender not in
// Assessing, with no Key Tender Information version or with a rule set that cannot be resolved is left for the risk
// reconciler.
func (r *Risk) RiskRecompute(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	actor := evidence.JobActor(riskJob)
	for range riskAttempts {
		t, err := r.d.Store.RiskTender(ctx, tenantID, tenderID)
		if errors.Is(err, sealing.ErrNotFound) || (err == nil && lifecycle.State(t.State) != lifecycle.StateAssessing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		in, err := r.read(ctx, tenantID, tenderID)
		if e, ok := errcode.As(err); ok && (e.Code == errcode.NoKeyInformation || e.Code == errcode.ProfileUnresolvable) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var inserted bool
		err = r.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
			var err error
			_, inserted, err = r.apply(ctx, tenderID, in, actor, "", true)
			return err
		})
		if errors.Is(err, errInputsMoved) {
			continue
		}
		return inserted, err
	}
	return false, nil
}

// RiskPass is one run of the risk reconciler: it claims Assessing Tenders and computes each as the automatic computation
// does (§7.4.20 step 13). It answers the versions inserted. A Tender that fails keeps the run's error and leaves the
// rest of the batch to be processed.
func (r *Risk) RiskPass(ctx context.Context, batch int, lease time.Duration) (int, error) {
	refs, err := r.d.Store.ClaimRiskChecks(ctx, lease, batch)
	if err != nil {
		return 0, err
	}
	inserted := 0
	var failed error
	for _, ref := range refs {
		ok, err := r.RiskRecompute(ctx, ref.TenantID, ref.ID)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if ok {
			inserted++
		}
	}
	return inserted, failed
}

// riskRead is what a computation read before its transaction (§7.4.20 steps 3 to 7).
type riskRead struct {
	tenantID      uuid.UUID
	kti           documents.KeyVersion
	values        map[string]any
	notApplicable []string
	rules         profile.RiskRules
	record        sealing.RiskInputsRecord
	score         sealing.RiskScore
	latestID      uuid.UUID
}

// read makes the reads of steps 3 and 4 and the scoring of steps 5 to 8, before the transaction: the key service, the
// Domain Profile and a scorer may be peers.
func (r *Risk) read(ctx context.Context, tenantID, tenderID uuid.UUID) (riskRead, error) {
	// Read before the field values, so that a version stored after them shows in apply (LLD §7.4.20 steps 2 and 12).
	before, err := r.d.Store.LatestRisk(ctx, tenantID, tenderID)
	if err != nil && !errors.Is(err, sealing.ErrNotFound) {
		return riskRead{}, err
	}
	v, info, err := r.d.Keys.LatestKeyInformation(ctx, tenantID, tenderID)
	if errors.Is(err, documents.ErrNotFound) {
		return riskRead{}, errcode.New(errcode.NoKeyInformation, "")
	}
	if err != nil {
		return riskRead{}, err
	}
	prof, err := r.d.Profiles.Latest(ctx, tenantID)
	if err != nil {
		return riskRead{}, errcode.Wrap(errcode.ProfileUnresolvable, "", err)
	}
	rules, ok := prof.RiskRuleSet()
	if !ok {
		return riskRead{}, errcode.New(errcode.ProfileUnresolvable, "")
	}
	values, notApplicable := keyValues(info)
	record, err := r.inputs(ctx, tenantID, tenderID, v.ID, rules.RuleVersion, values, notApplicable)
	if err != nil {
		return riskRead{}, err
	}
	score, err := r.d.Scorer.Score(ctx, sealing.RiskInputs{Rules: rules, Values: values, NotApplicable: notApplicable,
		Positions: record.Positions, Deviations: record.Deviations})
	if err != nil {
		return riskRead{}, err
	}
	return riskRead{tenantID: tenantID, latestID: before.ID, kti: v, values: values, notApplicable: notApplicable, rules: rules, record: record, score: score}, nil
}

// inputs reads the positions, the active deviations and the earlier outcomes and signs them with the version, the field
// values and the rule version (§7.4.20 steps 3 and 5). The transaction cannot read the fields again, so it signs the
// values read before it; a field edited after that read is computed by the recompute that edit triggers (§7.4.20 step 12). The outcomes of restricted Tenders are left out by the store.
func (r *Risk) inputs(ctx context.Context, tenantID, tenderID, ktiID uuid.UUID, ruleVersion string, values map[string]any, notApplicable []string,
) (sealing.RiskInputsRecord, error) {
	var rec sealing.RiskInputsRecord
	t, err := r.d.Store.RiskTender(ctx, tenantID, tenderID)
	if err != nil {
		return rec, err
	}
	if rec.Positions, err = r.d.Store.ContractPositions(ctx, tenantID); err != nil {
		return rec, err
	}
	if rec.Deviations, err = r.d.Store.ActiveDeviations(ctx, tenantID, tenderID); err != nil {
		return rec, err
	}
	if t.ClientID != nil {
		if rec.OutcomeIDs, err = r.d.Store.OutcomeTenders(ctx, tenantID, *t.ClientID, outcomeLimit); err != nil {
			return rec, err
		}
	}
	rec.Signature, err = sealing.RiskSignature(ktiID, ruleVersion, values, notApplicable, rec)
	return rec, err
}

// keyValues are the values of the fields with evidence, by field key, and the sorted keys of the fields that do not
// apply to the Tender.
func keyValues(info documents.KeyInformation) (map[string]any, []string) {
	out := map[string]any{}
	var notApplicable []string
	for _, f := range info.Fields {
		switch f.Outcome {
		case documents.OutcomeFound:
			if v, ok := f.Interpretation["value"]; ok {
				out[f.Key] = v
			}
		case documents.OutcomeNotApplicable:
			notApplicable = append(notApplicable, f.Key)
		}
	}
	slices.Sort(notApplicable)
	return out, notApplicable
}

// apply is the transaction of steps 2 and 6 to 10: it locks the Tender, confirms the inputs are those that were read,
// and inserts a version unless the latest one has the same signature. It answers the latest version otherwise.
func (r *Risk) apply(ctx context.Context, tenderID uuid.UUID, in riskRead, actor evidence.Actor, traceID string, assessingOnly bool,
) (sealing.RiskProfile, bool, error) {
	t, err := r.d.Tenders.Lock(ctx, in.tenantID, tenderID)
	if err != nil {
		return sealing.RiskProfile{}, false, err
	}
	if assessingOnly && t.State != lifecycle.StateAssessing {
		return sealing.RiskProfile{}, false, nil
	}
	if !assessingOnly && t.State.Closed() {
		return sealing.RiskProfile{}, false, errcode.New(errcode.TenderClosed, "")
	}
	latestKey, err := r.d.Store.LatestKeyVersion(ctx, in.tenantID, tenderID)
	if err != nil {
		return sealing.RiskProfile{}, false, err
	}
	now, err := r.inputs(ctx, in.tenantID, tenderID, in.kti.ID, in.rules.RuleVersion, in.values, in.notApplicable)
	if err != nil {
		return sealing.RiskProfile{}, false, err
	}
	if latestKey != in.kti.ID || now.Signature != in.record.Signature {
		return sealing.RiskProfile{}, false, errInputsMoved
	}
	latest, err := r.d.Store.LatestRisk(ctx, in.tenantID, tenderID)
	if err != nil && !errors.Is(err, sealing.ErrNotFound) {
		return sealing.RiskProfile{}, false, err
	}
	if err == nil && latest.Inputs.Signature == in.record.Signature {
		return latest, false, nil
	}
	// A version stored since the field values were read may come from newer ones, which these must not replace.
	if err == nil && latest.ID != in.latestID {
		return sealing.RiskProfile{}, false, errInputsMoved
	}
	p, err := r.d.Store.InsertRisk(ctx, sealing.RiskProfile{
		ID: r.newID(), TenantID: in.tenantID, TenderID: tenderID, KTIVersionID: in.kti.ID, RuleVersion: in.rules.RuleVersion,
		Score: sealing.FormatScore(in.score.Score), Factors: in.score.Factors,
		RecommendBid: sealing.RecommendBid(in.score.Score, in.rules.BidThreshold), Inputs: in.record,
	})
	if err != nil {
		return sealing.RiskProfile{}, false, err
	}
	return p, true, r.announce(ctx, p, actor, traceID)
}

// announce appends RiskProfileComputed and enqueues TenderRecommendationReady (§7.4.20 step 10).
func (r *Risk) announce(ctx context.Context, p sealing.RiskProfile, actor evidence.Actor, traceID string) error {
	if _, err := r.d.Evidence.Append(ctx, evidence.Draft{
		ID: r.newID(), TenantID: p.TenantID, ChainKey: p.TenderID, OccurredAt: r.now(), EntryType: sealing.EntryRiskComputed, Actor: actor,
		TraceID: traceID, Payload: map[string]any{
			"risk_profile_id": p.ID, "version_no": p.VersionNo, "kti_version_id": p.KTIVersionID, "rule_version": p.RuleVersion,
			"score": p.Score, "recommend_bid": p.RecommendBid, "input_signature": p.Inputs.Signature,
		},
	}); err != nil {
		return err
	}
	return r.d.Outbox.Enqueue(ctx, port.Event{Type: sealing.EventRecommendationRead, TenantID: p.TenantID, OrderingKey: p.TenderID,
		Subject: p.TenderID.String(), Payload: map[string]any{
			"tender_id": p.TenderID, "risk_profile_id": p.ID, "version_no": p.VersionNo, "kti_version_id": p.KTIVersionID,
			"rule_version": p.RuleVersion, "score": scoreNumber(p.Score), "recommend_bid": p.RecommendBid, "occurred_at": r.now().UTC(),
		}})
}
