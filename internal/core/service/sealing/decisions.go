package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"slices"
	"time"

	platformseal "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	tableDecision   = "decision_record"
	resultDecision  = "decision"
	roleTenderAdmin = "tender_admin"
	rationaleMax    = 10000
	// takeAttempts bounds the attempts of a decision whose settings change while it is taken (§7.4.2 step 18).
	takeAttempts = 3
	// inputKindDocumentVersion is the input_refs kind that names a document version.
	inputKindDocumentVersion = "document_version"
)

var reasonCategory = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// The kinds whose decisions approval limits consult (§7.4.2 step 14).
var limitKinds = []sealing.DecisionKind{sealing.KindBid, sealing.KindPrice, sealing.KindContractAcceptance}

type DecisionDeps struct {
	Tx           port.Transactor
	Store        portseal.DecisionStore
	Tenders      portlc.TenderAccess
	Moves        portlc.DecisionMoves
	Roles        portauth.RoledDeliverables
	Engine       portlc.WorkflowEngine
	Steps        portlc.StepActions
	Cited        portdoc.CitedMarker
	Refs         portseal.References
	Failures     portlc.FailureRecorder
	Entitlements port.EntitlementSource
	Grants       port.Grants
	Profiles     port.ProfileSource
	// Rates answers the exchange rates; nil takes them from the tenant's own list.
	Rates    portseal.RateSource
	Selector portseal.VendorSelector
	// Securities is the Commercial side of an accepted validity extension; nil asks for no bond extension.
	Securities portcomm.SecurityEffects
	// Pricing is set in release phase 2; without it a price decision records no hand-off.
	Pricing  portcomm.PricingReads
	Starts   portlc.ServiceStages
	Sealer   portseal.RecordSealer
	Crypto   port.Encrypter
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Writes   *write.Runner
	Lease    time.Duration
	// TenantRoles and RoleHolders name the holders of an open slot's tenant role in TenderDecisionRecorded; nil reads
	// none (§6.2.4.1).
	TenantRoles port.TenantRoles
	RoleHolders port.RoleHolders
}

// Decisions takes, reads and cancels the Tender's decisions (§7.4.2 to §7.4.7, §7.4.22, §7.4.23).
type Decisions struct {
	d        DecisionDeps
	triggers portlc.StageTriggers
	now      func() time.Time
	newID    func() uuid.UUID
}

// WithStageTriggers names the stage trigger check, run after a decision is sealed (§7.1.34).
func (s *Decisions) WithStageTriggers(t portlc.StageTriggers) *Decisions {
	s.triggers = t
	return s
}

// WithSelector names the Procurement side of a vendor selection, which is built after the decision service.
func (s *Decisions) WithSelector(v portseal.VendorSelector) *Decisions {
	s.d.Selector = v
	return s
}

// WithSecurities names the Commercial side of an accepted validity extension, which is built after the decision service.
func (s *Decisions) WithSecurities(e portcomm.SecurityEffects) *Decisions {
	s.d.Securities = e
	return s
}

// WithPricing names the Commercial side of a price decision's inputs, which is built after the decision service.
func (s *Decisions) WithPricing(p portcomm.PricingReads) *Decisions {
	s.d.Pricing = p
	return s
}

// pricingInputs records the id and cost build-up of the latest returned pricing hand-off on a price decision (§7.4.2
// step 15). A Tender with no returned hand-off records none.
func (s *Decisions) pricingInputs(ctx context.Context, tenantID, tenderID uuid.UUID, kind sealing.DecisionKind, inputs map[string]any) error {
	if kind != sealing.KindPrice || s.d.Pricing == nil {
		return nil
	}
	h, err := s.d.Pricing.LatestReturned(ctx, tenantID, tenderID)
	if err != nil || h == nil {
		return err
	}
	inputs["pricing_handoff_id"] = h.ID
	// A returned hand-off holds all four result columns together (the table's check).
	costs := map[string]any{}
	for k, v := range map[string]*string{"direct_cost": h.DirectCost, "indirect_cost": h.IndirectCost, "risk_cost": h.RiskCost, "currency": h.Currency} {
		if v != nil {
			costs[k] = *v
		}
	}
	inputs["cost_build_up"] = costs
	return nil
}

// WithStageStarts names the service Stage start a revised offer's new bid preparation round uses (§7.1.22).
func (s *Decisions) WithStageStarts(st portlc.ServiceStages) *Decisions {
	s.d.Starts = st
	return s
}

// sealedTrigger runs the stage trigger check for a decision this call has just sealed and committed.
func (s *Decisions) sealedTrigger(ctx context.Context, d sealing.Decision) {
	if s.triggers != nil && d.State == sealing.DecisionSealed {
		s.triggers.Decision(ctx, d.TenantID, d.TenderID, d.ID, string(d.Kind))
	}
}

func NewDecisions(d DecisionDeps) *Decisions {
	if d.Rates == nil {
		d.Rates = tenantRates{}
	}
	return &Decisions{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

func (s *Decisions) WithClock(now func() time.Time) *Decisions {
	s.now = now
	return s
}

type PriceTerms struct {
	Margin      string `json:"margin"`
	Contingency string `json:"contingency"`
	FinalPrice  string `json:"final_price"`
	Currency    string `json:"currency"`
}

type InputRef struct {
	Kind string    `json:"kind"`
	ID   uuid.UUID `json:"id"`
}

// TakeInput is a decision request (§5.2.4.1.2).
type TakeInput struct {
	Kind                   sealing.DecisionKind
	Outcome                string
	Rationale              string
	ReasonCategory         *string
	StageID                *uuid.UUID
	StepKey                *string
	DeliverableID          *uuid.UUID
	PackageID              *uuid.UUID
	InvitationID           *uuid.UUID
	ResponseID             *uuid.UUID
	RiskProfileID          *uuid.UUID
	PriceTerms             *PriceTerms
	SubmissionDeadline     *time.Time
	ReopenedDeliverableIDs []uuid.UUID
	InputRefs              []InputRef
}

// Decision is a decision with its rationale text, which is null once redacted.
type Decision struct {
	sealing.Decision
	Rationale *string
}

// draft is a decision checked and ready to seal and commit.
type draft struct {
	rec        sealing.Decision
	t          lifecycle.Tender
	risk       *sealing.RiskRef
	validUntil *time.Time
	limit      *int
	// value is the decision's own value (§2.12.2) and compared the same in the base currency, both recorded in the inputs.
	value    *sealing.Money
	compared *sealing.Converted
	// settingsVersion is the version of the settings row the slots rest on, nil for a kind that consults no limits.
	settingsVersion *int64
	// holders are the users a restricted Tender's events name, read before the transaction (§6.2.3.1).
	holders []uuid.UUID
	// roleHolders are the holders of the open slots' tenant roles, read before the transaction (§6.2.4.1).
	roleHolders []uuid.UUID
	// deadline and round are a revised offer's new submission deadline and the service start of its new round.
	deadline *time.Time
	round    *portlc.ServicePlan
}

// Take checks and takes a decision: sealed at once when no approval slot applies, otherwise awaiting approval. A
// repeated key answers the first decision before any check (§7.4.2).
func (s *Decisions) Take(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in TakeInput) (Decision, bool, error) {
	res, replayed, err := s.attempt(ctx, id, key, tenderID, in)
	// The approvers and the seal rest on the settings the checks read, so other settings need another attempt from the
	// checks on. Any other failure, an unclear commit included, goes back to the caller.
	for n := 1; n < takeAttempts && settingsChanged(err); n++ {
		res, replayed, err = s.attempt(ctx, id, key, tenderID, in)
	}
	if err != nil {
		return Decision{}, false, err
	}
	got, err := s.Get(ctx, id, tenderID, res.ID)
	if err == nil && !replayed {
		s.sealedTrigger(ctx, got.Decision)
	}
	if err == nil && !replayed && s.completeStep(ctx, got.Decision) {
		got, err = s.Get(ctx, id, tenderID, res.ID)
	}
	return got, replayed, err
}

// settingsChanged reports an attempt that can start again. A refusal joined with the failure to release its key cannot:
// the next attempt would find its own key in flight.
func settingsChanged(err error) bool {
	if _, joined := err.(interface{ Unwrap() []error }); joined {
		return false
	}
	e, ok := errcode.As(err)
	return ok && e.Code == errcode.DecisionSettingsChanged
}

// attempt checks, seals and commits the decision once. It looks for a completed key first, because a request with the
// same key can commit between two attempts.
func (s *Decisions) attempt(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in TakeInput) (idempotency.Result, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		return res, done, err
	}
	dr, err := s.check(ctx, id, tenderID, in)
	if err != nil {
		return idempotency.Result{}, false, err
	}
	sealed := len(dr.rec.Slots) == 0
	var seal sealing.Seal
	return s.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:        s.d.Lease,
		Serializable: sealed && in.Kind == sealing.KindBid,
		Release:      write.Refused,
		Call: func(ctx context.Context, _ bool) error {
			if !sealed {
				return nil
			}
			var err error
			seal, err = s.d.Sealer.Record(ctx, id.TenantID, CanonicalRecord(dr.rec, dr.risk))
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			rec := dr.rec
			if sealed {
				rec.State, rec.CanonicalHash, rec.Seal, rec.SealKeyVersion = sealing.DecisionSealed, &seal.Hash, seal.Signature, &seal.KeyVersion
				rec.TimestampToken, rec.SealedAt = seal.Token, &seal.SealedAt
				rec.SealVersion, rec.TSAProfile = &seal.Version, &seal.TSAProfile
			}
			return s.commit(ctx, id, rec, dr)
		},
	})
}

// Reject takes the intake rejection of a Received Tender as a sealed reject decision, through the procedure of Take;
// any other state answers ACCEPTANCE_NOT_RECEIVED (§7.1.6).
func (s *Decisions) Reject(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, rationale string,
	category *string,
) error {
	_, _, err := s.Take(ctx, id, key, tenderID, TakeInput{Kind: sealing.KindReject, Outcome: "reject", Rationale: rationale,
		ReasonCategory: category})
	if e, ok := errcode.As(err); ok && slices.Contains([]errcode.Code{errcode.DecisionNotAllowedInState, errcode.TenderClosed,
		errcode.TenderOnHold}, e.Code) {
		return errcode.New(errcode.AcceptanceNotReceived, "")
	}
	return err
}

// check runs steps 1 to 16 of §7.4.2 before anything is sealed.
func (s *Decisions) check(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in TakeInput) (draft, error) {
	if !id.HasRole(roleTenderAdmin) {
		return draft{}, errcode.New(errcode.RoleInsufficient, "")
	}
	authTime, err := time.Parse(time.RFC3339, id.AuthTime)
	if err != nil {
		return draft{}, errcode.New(errcode.FreshAuthenticationRequired, "")
	}
	authTime = micro(authTime)
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelApprove, true)
	if err != nil {
		return draft{}, err
	}
	if !sealing.LegalOutcome(in.Kind, in.Outcome) {
		return draft{}, errcode.New(errcode.DecisionOutcomeInvalid, "")
	}
	if in.Rationale == "" || len([]rune(in.Rationale)) > rationaleMax {
		return draft{}, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "rationale", Message: "is required, at most 10000 characters"})
	}
	if in.ReasonCategory != nil && !reasonCategory.MatchString(*in.ReasonCategory) {
		return draft{}, errcode.New(errcode.ReasonCategoryInvalid, "")
	}
	if err := stateRefusal(t, in.Kind); err != nil {
		return draft{}, err
	}
	if err := s.bidTaken(ctx, t, in.Kind); err != nil {
		return draft{}, err
	}
	dr := draft{t: t, holders: s.d.Tenders.Holders(ctx, t, id.UserID), rec: sealing.Decision{
		ID: s.newID(), TenantID: id.TenantID, TenderID: tenderID, Kind: in.Kind, Outcome: in.Outcome, State: sealing.DecisionAwaiting,
		StageID: in.StageID, StepKey: in.StepKey, AccountableID: id.UserID, TakenAt: micro(s.now()), AuthTime: authTime,
	}}
	inputs := map[string]any{}
	stageType, err := s.references(ctx, id, &dr, in, inputs)
	if err != nil {
		return draft{}, err
	}
	if err := s.inputRefs(ctx, id.TenantID, tenderID, in.InputRefs); err != nil {
		return draft{}, err
	}
	if err := s.stepHeld(ctx, id, tenderID, in); err != nil {
		return draft{}, err
	}
	if in.Kind == sealing.KindBid {
		if t.EstimatedValue == nil {
			return draft{}, errcode.New(errcode.EstimateRequired, "")
		}
		ent, err := s.d.Entitlements.Get(ctx, id.TenantID)
		if err != nil {
			return draft{}, err
		}
		if !ent.Active() {
			return draft{}, errcode.New(errcode.TenantNotActive, "")
		}
		dr.limit = ent.ConcurrentTenderLimit
	}
	var award *sealing.Money
	if in.Kind == sealing.KindContractAcceptance {
		if award, err = s.d.Store.FavourableAwardValue(ctx, id.TenantID, tenderID); err != nil {
			return draft{}, err
		}
	}
	dr.value = decisionValue(t, in.Kind, in.PriceTerms, award)
	slots, provenance, err := s.slots(ctx, &dr, stageType)
	if err != nil {
		return draft{}, err
	}
	dr.rec.Slots = slots
	dr.roleHolders = s.roleHolders(ctx, id.TenantID, t.Restricted, slots)
	if err := s.pricingInputs(ctx, id.TenantID, tenderID, in.Kind, inputs); err != nil {
		return draft{}, err
	}
	s.fillInputs(inputs, t, dr, in, provenance)
	dr.rec.Inputs = inputs
	sum := sha256.Sum256([]byte(in.Rationale))
	dr.rec.RationaleHash = hex.EncodeToString(sum[:])
	dr.rec.Protected, err = s.d.Crypto.Encrypt(ctx, id.TenantID, tableDecision, dr.rec.ID, []byte(in.Rationale))
	return dr, err
}

// stateRefusal answers the state check of §7.4.2 steps 8 and 9.
func stateRefusal(t lifecycle.Tender, kind sealing.DecisionKind) error {
	switch {
	case t.State.Closed():
		return errcode.New(errcode.TenderClosed, "")
	case t.State == lifecycle.StateOnHold && kind != sealing.KindWithdraw:
		return errcode.New(errcode.TenderOnHold, "")
	case !sealing.AllowedIn(kind, t.State):
		return errcode.New(errcode.DecisionNotAllowedInState, "")
	}
	return nil
}

func (s *Decisions) bidTaken(ctx context.Context, t lifecycle.Tender, kind sealing.DecisionKind) error {
	if kind != sealing.KindBid && kind != sealing.KindNoBid {
		return nil
	}
	taken, err := s.d.Store.LiveBidDecision(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	if taken {
		return errcode.New(errcode.DecisionAlreadyTaken, "")
	}
	return nil
}

func refInvalid(msg string) error { return errcode.New(errcode.DecisionReferenceInvalid, msg) }

// references checks the references of the kind and records them (§7.4.2 step 11). It answers the type of the named
// Stage, which narrows the profile's approval entries.
func (s *Decisions) references(ctx context.Context, id identity.Identity, dr *draft, in TakeInput, inputs map[string]any) (string, error) {
	var stageType string
	if in.StageID != nil {
		st, err := s.d.Tenders.Stage(ctx, id.TenantID, dr.t.ID, *in.StageID)
		if e, ok := errcode.As(err); (ok && e.Code == errcode.StageNotFound) || errors.Is(err, lifecycle.ErrNotFound) || (err == nil && st.EndedAt != nil) {
			return "", refInvalid("the Stage is not a live Stage of the Tender")
		}
		if err != nil {
			return "", err
		}
		stageType = st.Type
		inputs["stage_id"] = st.ID
	}
	switch in.Kind {
	case sealing.KindVendorSelection:
		if s.d.Selector == nil || in.PackageID == nil || in.InvitationID == nil {
			return "", refInvalid("no Package of the Tender is under evaluation")
		}
		if err := s.d.Selector.CheckSelection(ctx, id.TenantID, dr.t.ID, *in.PackageID, *in.InvitationID); err != nil {
			return "", err
		}
		dr.rec.PackageID, dr.rec.InvitationID = in.PackageID, in.InvitationID
	case sealing.KindPrice:
		if err := s.roledDeliverable(ctx, id, dr, in, "compiled_offer", "bid_preparation", false); err != nil {
			return "", err
		}
		if !validPriceTerms(in.PriceTerms) {
			return "", errcode.New(errcode.PriceTermsInvalid, "")
		}
		makes, err := s.d.Store.SealedRevisedOfferMakes(ctx, id.TenantID, dr.t.ID)
		if err != nil {
			return "", err
		}
		round := 1 + makes
		dr.rec.OfferRound = &round
	case sealing.KindRevisedOffer:
		if err := s.revisedOffer(ctx, id, dr, in, inputs); err != nil {
			return "", err
		}
	case sealing.KindContractAcceptance:
		if err := s.roledDeliverable(ctx, id, dr, in, "contract_review", "post_bid_award", true); err != nil {
			return "", err
		}
	case sealing.KindValidityExtension:
		req, err := s.d.Store.CurrentValidityRequest(ctx, id.TenantID, dr.t.ID)
		if err != nil {
			return "", err
		}
		if req == nil || in.ResponseID == nil || req.ID != *in.ResponseID {
			return "", refInvalid("the response is not the current validity extension request")
		}
		end := time.Date(req.ValidUntil.Year(), req.ValidUntil.Month(), req.ValidUntil.Day(), 23, 59, 59, 0, time.UTC)
		if in.Outcome == "accept" {
			if dr.t.OfferValidUntil != nil && !end.After(*dr.t.OfferValidUntil) {
				return "", refInvalid("the requested date is not after the offer validity end")
			}
			dr.validUntil = &end
		}
		inputs["response_id"] = req.ID
	case sealing.KindBid, sealing.KindNoBid:
		var err error
		if in.RiskProfileID != nil {
			var ref sealing.RiskRef
			ref, err = s.d.Store.RiskProfile(ctx, id.TenantID, dr.t.ID, *in.RiskProfileID)
			if errors.Is(err, sealing.ErrNotFound) {
				return "", refInvalid("the Risk Profile is not a version of the Tender")
			}
			if err != nil {
				return "", err
			}
			dr.risk = &ref
		} else if dr.risk, err = s.d.Store.LatestRiskProfile(ctx, id.TenantID, dr.t.ID); err != nil {
			return "", err
		}
		if dr.risk != nil {
			dr.rec.RiskProfileID = &dr.risk.ID
		}
	case sealing.KindReject, sealing.KindWithdraw, sealing.KindEOIResponse, sealing.KindPrequalificationPursue, sealing.KindStrategyApproval:
	}
	if dr.risk == nil && slices.Contains(limitKinds, in.Kind) {
		var err error
		if dr.risk, err = s.d.Store.LatestRiskProfile(ctx, id.TenantID, dr.t.ID); err != nil {
			return "", err
		}
	}
	return stageType, nil
}

// revisedOffer checks a revised offer's references (§7.4.2 step 11). A make plans the new bid preparation Stage before
// the transaction (§7.4.2 step 13); a missing binding is recorded in the transaction and the decision still seals.
func (s *Decisions) revisedOffer(ctx context.Context, id identity.Identity, dr *draft, in TakeInput, inputs map[string]any) error {
	req, err := s.d.Store.CurrentRevisedOfferRequest(ctx, id.TenantID, dr.t.ID)
	if err != nil {
		return err
	}
	if req == nil || in.ResponseID == nil || *req != *in.ResponseID {
		return refInvalid("the response is not the current revised-offer request")
	}
	inputs["response_id"] = *req
	if in.Outcome != "make" {
		return nil
	}
	if in.SubmissionDeadline == nil || !in.SubmissionDeadline.After(s.now()) {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "submission_deadline", Message: "is required and in the future"})
	}
	if len(in.ReopenedDeliverableIDs) == 0 {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "reopened_deliverable_ids", Message: "names one or more Deliverables"})
	}
	deadline := micro(*in.SubmissionDeadline)
	inputs["submission_deadline"] = deadline.UTC()
	inputs["reopened_deliverable_ids"] = in.ReopenedDeliverableIDs
	plan, err := s.planRevision(ctx, id, dr.t, in.ReopenedDeliverableIDs)
	if err != nil {
		return err
	}
	dr.deadline, dr.round = &deadline, &plan
	return nil
}

// planRevision checks that each reopened Deliverable is an Approved Deliverable of a bid preparation Stage and plans
// the new round before the transaction (§7.4.2 step 13, §7.4.6 step 8).
func (s *Decisions) planRevision(ctx context.Context, id identity.Identity, t lifecycle.Tender, ids []uuid.UUID) (portlc.ServicePlan, error) {
	var reopen []portlc.Reopen
	for _, did := range ids {
		if slices.ContainsFunc(reopen, func(r portlc.Reopen) bool { return r.DeliverableID == did }) {
			continue
		}
		role, err := s.d.Roles.DeliverableRole(ctx, id.TenantID, t.ID, did)
		if errors.Is(err, authoring.ErrNotFound) {
			return portlc.ServicePlan{}, refInvalid("a reopened Deliverable is not a Deliverable of the Tender")
		}
		if err != nil {
			return portlc.ServicePlan{}, err
		}
		if role.StageType != "bid_preparation" || role.State != authoring.DeliverableApproved {
			return portlc.ServicePlan{}, refInvalid("a reopened Deliverable is not an Approved Deliverable of a bid preparation Stage")
		}
		reopen = append(reopen, portlc.Reopen{DeliverableID: did, Key: role.Key})
	}
	if s.d.Starts == nil {
		return portlc.ServicePlan{}, errcode.New(errcode.InternalError, "no service Stage start is wired")
	}
	return s.d.Starts.PlanService(ctx, id, t, portlc.ServiceStart{StageType: "bid_preparation", Cause: "revised_offer", Reopen: reopen})
}

// inputRefs checks each document version an input reference names (§7.4.2 step 11, §7.2.22 step 18).
func (s *Decisions) inputRefs(ctx context.Context, tenantID, tenderID uuid.UUID, refs []InputRef) error {
	var versions []uuid.UUID
	for _, r := range refs {
		if r.Kind != inputKindDocumentVersion {
			continue
		}
		live, err := s.d.Refs.LiveDocumentVersion(ctx, tenantID, tenderID, r.ID)
		if err != nil {
			return err
		}
		if !live {
			return refInvalid("an input reference is not a live document version of the Tender")
		}
		versions = append(versions, r.ID)
	}
	if len(versions) == 0 {
		return nil
	}
	return s.d.Cited.CheckCitable(ctx, tenantID, versions)
}

// roledDeliverable checks the named Deliverable holds the role in a Stage of the type, approved when asked.
func (s *Decisions) roledDeliverable(ctx context.Context, id identity.Identity, dr *draft, in TakeInput, role, stageType string, approved bool) error {
	if in.DeliverableID == nil {
		return refInvalid("the decision names no Deliverable")
	}
	got, err := s.d.Roles.DeliverableRole(ctx, id.TenantID, dr.t.ID, *in.DeliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return refInvalid("the Deliverable is not a Deliverable of the Tender")
	}
	if err != nil {
		return err
	}
	if got.Role != role || got.StageType != stageType || (approved && got.State != authoring.DeliverableApproved) {
		return refInvalid("the Deliverable is not the " + role + " Deliverable")
	}
	dr.rec.DeliverableID = in.DeliverableID
	return nil
}

// stepHeld reads the named step from the engine: it must be open and held by the caller (§7.4.2 step 12).
func (s *Decisions) stepHeld(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in TakeInput) error {
	if in.StepKey == nil {
		return nil
	}
	if in.StageID == nil {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "stage_id", Message: "is required with step_key"})
	}
	st, err := s.d.Tenders.Stage(ctx, id.TenantID, tenderID, *in.StageID)
	if err != nil {
		return err
	}
	if st.InstanceID == nil {
		return errcode.New(errcode.StepNotOpen, "")
	}
	steps, err := s.d.Engine.OpenSteps(ctx, id, st.InstanceID, nil)
	if err != nil {
		return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
	}
	for _, step := range steps {
		if step.NodeKey != *in.StepKey {
			continue
		}
		if !slices.Contains(step.Holders, id.UserID) {
			return errcode.New(errcode.NotStepHolder, "")
		}
		return nil
	}
	return errcode.New(errcode.StepNotOpen, "")
}

// slots makes the approval slots: the profile's approvers for the kind, narrowed by the Stage type, then one per
// different approver the applicable limits name, so a role crossed by its value and its risk limit approves once
// (§7.4.2 step 14). provenance records what named each slot, for the inputs, and the draft takes the value the limits
// compared.
func (s *Decisions) slots(ctx context.Context, dr *draft, stageType string) ([]sealing.Slot, []map[string]any, error) {
	tenantID, kind := dr.rec.TenantID, dr.rec.Kind
	prof, err := s.d.Profiles.Latest(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	var slots []sealing.Slot
	var provenance []map[string]any
	for _, a := range prof.Approvals(string(kind)) {
		if a.StageType != "" && a.StageType != stageType {
			continue
		}
		dept, err := uuid.Parse(a.DepartmentID)
		if err != nil {
			return nil, nil, errcode.Wrap(errcode.ProfileUnresolvable, "", err)
		}
		if !sealing.KnownRoleLevel(a.RoleLevel) {
			return nil, nil, errcode.New(errcode.ProfileUnresolvable, "")
		}
		level := a.RoleLevel
		slots = append(slots, sealing.Slot{ID: s.newID(), DepartmentID: &dept, RoleLevel: &level})
		provenance = append(provenance, approvalProvenance(prof, kind, a))
	}
	if !slices.Contains(limitKinds, kind) {
		return slots, provenance, nil
	}
	settings, err := s.d.Store.LimitSettings(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	dr.settingsVersion = &settings.RecordVersion
	compared, err := comparedValue(ctx, s.d.Rates, settings, kind, dr.value)
	if err != nil {
		return nil, nil, err
	}
	dr.compared = compared
	if err := riskProfileRequired(settings, kind, dr.risk); err != nil {
		return nil, nil, err
	}
	fromProfile := len(slots)
	for i, l := range settings.Limits {
		if l.DecisionKind != kind || !limitApplies(l, compared, dr.risk) {
			continue
		}
		c, err := platformseal.Canonical(l)
		if err != nil {
			return nil, nil, err
		}
		sum := sha256.Sum256(c)
		named := map[string]any{"position": i, "limit_sha256": hex.EncodeToString(sum[:])}
		at := slices.IndexFunc(slots[fromProfile:], func(sl sealing.Slot) bool { return limitNames(l, sl) })
		if at < 0 {
			slots = append(slots, sealing.Slot{ID: s.newID(), ApproverRole: l.ApproverRole, DepartmentID: l.ApproverDepartmentID, RoleLevel: l.ApproverRoleLevel})
			provenance = append(provenance, map[string]any{"source": "approval_limit", "limits": []map[string]any{named}})
			continue
		}
		p := provenance[fromProfile+at]
		p["limits"] = append(p["limits"].([]map[string]any), named)
	}
	return slots, provenance, nil
}

func approvalProvenance(prof profile.Profile, kind sealing.DecisionKind, a profile.Approver) map[string]any {
	p := map[string]any{"source": "profile_approval", "profile_version": prof.Version, "decision_kind": string(kind)}
	if a.StageType != "" {
		p["stage_type"] = a.StageType
	}
	return p
}

// validPriceTerms reports whether the three amounts follow the Money pattern and the final price is positive.
func validPriceTerms(p *PriceTerms) bool {
	return p != nil && sealing.IsMoney(p.Margin) && sealing.IsMoney(p.Contingency) && sealing.IsMoney(p.FinalPrice) && positive(p.FinalPrice)
}

func positive(amount string) bool {
	v, ok := new(big.Rat).SetString(amount)
	return ok && v.Sign() > 0
}

// inputReason is the reason category a decision's inputs hold (§7.4.2 step 15), which the outcome record keeps.
func inputReason(inputs map[string]any) *string {
	if v, ok := inputs["reason_category"].(string); ok {
		return &v
	}
	return nil
}

// fillInputs records what the decision rested on (§7.4.2 step 15).
func (s *Decisions) fillInputs(inputs map[string]any, t lifecycle.Tender, dr draft, in TakeInput, provenance []map[string]any) {
	if t.EstimatedValue != nil {
		inputs["estimated_value"] = *t.EstimatedValue
	}
	if t.EstimatedValueCurrency != nil {
		inputs["estimated_value_currency"] = *t.EstimatedValueCurrency
	}
	if dr.value != nil {
		inputs["compared_value"] = dr.value.Amount
		if dr.value.Currency != nil {
			inputs["compared_value_currency"] = *dr.value.Currency
		}
	}
	if dr.compared != nil && dr.compared.Rate != nil {
		inputs["converted_value"], inputs["converted_value_currency"] = dr.compared.Amount, dr.compared.Currency
		inputs["exchange_rate"] = *dr.compared.Rate
	}
	if dr.risk != nil {
		inputs["risk_profile_id"], inputs["risk_score"], inputs["rule_version"] = dr.risk.ID, dr.risk.Score, dr.risk.RuleVersion
	}
	if dr.rec.DeliverableID != nil {
		inputs["deliverable_id"] = *dr.rec.DeliverableID
	}
	if in.PriceTerms != nil {
		inputs["price_terms"] = in.PriceTerms
	}
	if in.ReasonCategory != nil {
		inputs["reason_category"] = *in.ReasonCategory
	}
	if len(in.InputRefs) > 0 {
		inputs["input_refs"] = in.InputRefs
	}
	if len(provenance) > 0 {
		inputs["slots"] = provenance
	}
}

// CanonicalRecord is the serialisation a decision's seal covers (§7.4.3 step 1), the one a verifier rebuilds from the
// stored decision. The rationale is outside it, by hash.
func CanonicalRecord(d sealing.Decision, risk *sealing.RiskRef) map[string]any {
	approvals := []map[string]any{}
	for _, sl := range d.Slots {
		if sl.Open() {
			continue
		}
		a := map[string]any{"slot_id": sl.ID, "approver": sl.ApprovedBy, "approved_at": sl.ApprovedAt.UTC(), "auth_time": sl.AuthTime.UTC()}
		if len(sl.Warnings) > 0 {
			a["warnings"] = sl.Warnings
		}
		approvals = append(approvals, a)
	}
	rec := map[string]any{
		"tenant_id": d.TenantID, "decision_id": d.ID, "kind": string(d.Kind), "outcome": d.Outcome, "tender_id": d.TenderID,
		"accountable_user_id": d.AccountableID, "auth_time": d.AuthTime.UTC(), "taken_at": d.TakenAt.UTC(), "inputs": d.Inputs,
		"rationale_hash": d.RationaleHash, "approvals": approvals,
	}
	if risk != nil {
		rec["risk_profile_version"] = risk.Version
	}
	return rec
}

// commit runs the writes of §7.4.2 steps 18 to 22 under the Tender row lock.
func (s *Decisions) commit(ctx context.Context, id identity.Identity, rec sealing.Decision, dr draft) (idempotency.Result, error) {
	cur, err := s.d.Tenders.Lock(ctx, id.TenantID, rec.TenderID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := stateRefusal(cur, rec.Kind); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.bidTaken(ctx, cur, rec.Kind); err != nil {
		return idempotency.Result{}, err
	}
	if dr.settingsVersion != nil {
		version, err := s.d.Store.ShareSettingsVersion(ctx, id.TenantID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if version != *dr.settingsVersion {
			return idempotency.Result{}, errcode.New(errcode.DecisionSettingsChanged, "")
		}
	}
	sealed := rec.State == sealing.DecisionSealed
	if sealed && rec.Kind == sealing.KindBid && dr.limit != nil {
		n, err := s.d.Moves.CountTowardLimit(ctx, id.TenantID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if n >= *dr.limit {
			return idempotency.Result{}, errcode.New(errcode.TenderLimitReached, "")
		}
	}
	if _, err := s.d.Store.InsertDecision(ctx, rec); errors.Is(err, sealing.ErrDecisionTaken) {
		return idempotency.Result{}, errcode.New(errcode.DecisionAlreadyTaken, "")
	} else if err != nil {
		return idempotency.Result{}, err
	}
	facts := map[string]any{"decision_id": rec.ID, "kind": string(rec.Kind), "outcome": rec.Outcome, "state": string(rec.State),
		"rationale_hash": rec.RationaleHash, "slot_count": len(rec.Slots)}
	if rec.RiskProfileID != nil {
		facts["risk_profile_id"] = *rec.RiskProfileID
	}
	if sealed {
		facts["canonical_hash"] = *rec.CanonicalHash
	}
	e, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: rec.TenderID, OccurredAt: s.now(), EntryType: sealing.EntryDecisionRecorded,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	if sealed {
		if err := s.applySelection(ctx, id, rec, *rec.SealedAt); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Moves.ApplyDecision(ctx, id, cur, portlc.DecisionMove{DecisionID: rec.ID, Kind: string(rec.Kind), Outcome: rec.Outcome,
			OfferValidUntil: dr.validUntil, PackageID: rec.PackageID, SubmissionDeadline: dr.deadline, ReasonCategory: inputReason(rec.Inputs),
			Holders: dr.holders}); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.requestBondExtensions(ctx, id, rec, dr.validUntil); err != nil {
			return idempotency.Result{}, err
		}
		if dr.round != nil {
			if err := s.d.Starts.InsertService(ctx, id, rec.TenderID, s.newID(), *dr.round); err != nil {
				return idempotency.Result{}, err
			}
		}
		if err := s.d.Cited.MarkCited(ctx, id.TenantID, rec.TenderID, citedDocuments(rec.Inputs)); err != nil {
			return idempotency.Result{}, err
		}
	} else if err := s.d.Cited.LockCitable(ctx, id.TenantID, citedDocuments(rec.Inputs)); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.d.Outbox.Enqueue(ctx, recordedEvent(rec, e.Seq, s.now(), recordedRecipients(rec, cur.Restricted, dr.holders, dr.roleHolders))); err != nil {
		return idempotency.Result{}, err
	}
	return idempotency.Result{Status: 201, Type: resultDecision, ID: rec.ID}, nil
}

// applySelection selects the invitation a sealed vendor selection names and moves its Package (§7.4.5). A Package or
// invitation that moved while the decision waited for approval refuses the seal, and the author cancels the decision.
func (s *Decisions) applySelection(ctx context.Context, id identity.Identity, d sealing.Decision, at time.Time) error {
	if d.Kind != sealing.KindVendorSelection {
		return nil
	}
	if s.d.Selector == nil || d.PackageID == nil || d.InvitationID == nil {
		return refInvalid("no Package of the Tender is under evaluation")
	}
	return s.d.Selector.ApplySelection(ctx, id, d.TenderID, *d.PackageID, *d.InvitationID, at)
}

// requestBondExtensions asks Commercial to move the bid bonds the accepted extension leaves uncovered to
// extension_requested, in the sealing transaction after the Tender lock (§7.4.5, §7.6.5 step 2).
func (s *Decisions) requestBondExtensions(ctx context.Context, id identity.Identity, d sealing.Decision, validUntil *time.Time) error {
	if s.d.Securities == nil || d.Kind != sealing.KindValidityExtension || d.Outcome != "accept" || validUntil == nil {
		return nil
	}
	return s.d.Securities.RequestBidBondExtensions(ctx, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID,
		d.TenantID, d.TenderID, *validUntil)
}

// citedDocuments are the document versions a decision's inputs name (§7.4.2 step 20). The inputs are typed when the
// decision is taken and decoded when an approval seals it, so both forms are read through JSON.
func citedDocuments(inputs map[string]any) []uuid.UUID {
	raw, err := json.Marshal(inputs["input_refs"])
	if err != nil {
		return nil
	}
	var refs []InputRef
	if json.Unmarshal(raw, &refs) != nil {
		return nil
	}
	var out []uuid.UUID
	for _, r := range refs {
		if r.Kind == inputKindDocumentVersion {
			out = append(out, r.ID)
		}
	}
	return out
}

// recordedRecipients lists who TenderDecisionRecorded tells (§6.2.3.1, §6.2.4.1). A decision waiting for approval
// tells the department of each open slot that names one, once, then, as users, the holders of the open slots' tenant
// roles; on a restricted Tender it tells the grant holders read before the transaction and no one else. A decision in
// any other state names no one, since Notification tells its accountable user.
func recordedRecipients(d sealing.Decision, restricted bool, holders, roleHolders []uuid.UUID) []map[string]any {
	if d.State != sealing.DecisionAwaiting {
		return []map[string]any{}
	}
	var departments []uuid.UUID
	for _, sl := range d.Slots {
		if sl.Open() && sl.DepartmentID != nil && sl.RoleLevel != nil && !slices.Contains(departments, *sl.DepartmentID) {
			departments = append(departments, *sl.DepartmentID)
		}
	}
	out := lifecycle.Recipients(restricted, departments, holders)
	if restricted {
		return out
	}
	for _, u := range roleHolders {
		out = append(out, map[string]any{"kind": "user", "id": u.String()})
	}
	return out
}

// roleHolders reads, before the transaction, the active holders of each open slot's tenant role on an ordinary Tender,
// each once (§6.2.4.1). A failed read adds no one (§16.4 rule 3, §16.7 rule 8). A retired role the read holds is still
// looked up: its holders are the people the open slot waits for.
func (s *Decisions) roleHolders(ctx context.Context, tenantID uuid.UUID, restricted bool, slots []sealing.Slot) []uuid.UUID {
	if restricted || s.d.TenantRoles == nil || s.d.RoleHolders == nil {
		return nil
	}
	var codes []string
	for _, sl := range slots {
		if sl.Open() && sl.ApproverRole != nil && !slices.Contains(codes, *sl.ApproverRole) {
			codes = append(codes, *sl.ApproverRole)
		}
	}
	if len(codes) == 0 {
		return nil
	}
	roles, err := s.d.TenantRoles.Roles(ctx, tenantID)
	if err != nil {
		return nil
	}
	var out []uuid.UUID
	for _, code := range codes {
		role, ok := roles[code]
		if !ok {
			continue
		}
		users, err := s.d.RoleHolders.Holders(ctx, tenantID, role.ID)
		if err != nil {
			continue
		}
		for _, u := range users {
			if !slices.Contains(out, u) {
				out = append(out, u)
			}
		}
	}
	return out
}

// recordedEvent is TenderDecisionRecorded (§6.2.4.1).
func recordedEvent(d sealing.Decision, chainSeq int64, at time.Time, to []map[string]any) port.Event {
	p := map[string]any{
		"tender_id": d.TenderID, "decision_id": d.ID, "kind": string(d.Kind), "outcome": d.Outcome, "state": string(d.State),
		"accountable_user_id": d.AccountableID, "taken_at": d.TakenAt.UTC(), "recipients": to, "occurred_at": at.UTC(), "chain_seq": chainSeq,
	}
	if d.SealedAt != nil {
		p["sealed_at"], p["canonical_hash"] = d.SealedAt.UTC(), *d.CanonicalHash
	}
	for k, v := range map[string]*uuid.UUID{"risk_profile_id": d.RiskProfileID, "stage_id": d.StageID, "package_id": d.PackageID,
		"invitation_id": d.InvitationID, "deliverable_id": d.DeliverableID} {
		if v != nil {
			p[k] = *v
		}
	}
	if d.OfferRound != nil {
		p["offer_round"] = *d.OfferRound
	}
	var approvers []uuid.UUID
	var slots []map[string]any
	for _, sl := range d.Slots {
		if sl.ApprovedBy != nil {
			approvers = append(approvers, *sl.ApprovedBy)
		}
		slot := map[string]any{"slot_id": sl.ID}
		if sl.ApproverRole != nil {
			slot["approver_role"] = *sl.ApproverRole
		}
		if sl.DepartmentID != nil {
			slot["department_id"], slot["role_level"] = *sl.DepartmentID, *sl.RoleLevel
		}
		slots = append(slots, slot)
	}
	if len(approvers) > 0 {
		p["approver_user_ids"] = approvers
	}
	if len(slots) > 0 {
		p["approval_slots"] = slots
	}
	return port.Event{Type: sealing.EventDecisionRecorded, TenantID: d.TenantID, OrderingKey: d.TenderID, Subject: d.TenderID.String(), Payload: p}
}

// Get reads a decision of the Tender with its slots and rationale (§7.4.23).
func (s *Decisions) Get(ctx context.Context, id identity.Identity, tenderID, decisionID uuid.UUID) (Decision, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return Decision{}, err
	}
	d, err := s.d.Store.Decision(ctx, id.TenantID, decisionID)
	if errors.Is(err, sealing.ErrNotFound) || (err == nil && d.TenderID != tenderID) {
		return Decision{}, errcode.New(errcode.DecisionNotFound, "")
	}
	if err != nil {
		return Decision{}, err
	}
	out, err := s.withRationale(ctx, id.TenantID, []sealing.Decision{d})
	if err != nil {
		return Decision{}, err
	}
	return out[0], nil
}

// List reads a page of the Tender's decisions, newest first, decrypting the rationales in one call (§7.4.23 step 2).
func (s *Decisions) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portseal.DecisionFilter) ([]Decision, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	limit := f.Limit
	f.Limit = limit + 1
	rows, err := s.d.Store.Decisions(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	out, err := s.withRationale(ctx, id.TenantID, rows)
	return out, more, err
}

// redacted is the marker that replaces an erased rationale (§7.4.3 step 2).
const redacted = "redacted"

func (s *Decisions) withRationale(ctx context.Context, tenantID uuid.UUID, rows []sealing.Decision) ([]Decision, error) {
	out := make([]Decision, len(rows))
	var items []port.Protected
	var at []int
	for i, d := range rows {
		out[i] = Decision{Decision: d}
		if d.Protected != redacted {
			items = append(items, port.Protected{Table: tableDecision, RowID: d.ID, Ciphertext: d.Protected})
			at = append(at, i)
		}
	}
	if len(items) == 0 {
		return out, nil
	}
	plain, err := s.d.Crypto.Decrypt(ctx, tenantID, items)
	if err != nil {
		return nil, err
	}
	for j, i := range at {
		text := string(plain[j])
		out[i].Rationale = &text
	}
	return out, nil
}

// Cancel withdraws an awaiting decision its author took (§7.4.7).
func (s *Decisions) Cancel(ctx context.Context, id identity.Identity, key *write.Key, tenderID, decisionID uuid.UUID, recordVersion int64) (Decision, bool, error) {
	if !id.HasRole(roleTenderAdmin) {
		return Decision{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelApprove, true); err != nil {
		return Decision{}, false, err
	}
	_, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		if _, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		d, err := s.d.Store.Decision(ctx, id.TenantID, decisionID)
		switch {
		case errors.Is(err, sealing.ErrNotFound) || (err == nil && d.TenderID != tenderID):
			return idempotency.Result{}, errcode.New(errcode.DecisionNotFound, "")
		case err != nil:
			return idempotency.Result{}, err
		case d.AccountableID != id.UserID:
			return idempotency.Result{}, errcode.New(errcode.NotDecisionAuthor, "")
		case d.State != sealing.DecisionAwaiting:
			return idempotency.Result{}, errcode.New(errcode.DecisionNotAwaitingApproval, "")
		case d.RecordVersion != recordVersion:
			return idempotency.Result{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
		}
		if err := s.d.Store.CancelByAuthor(ctx, id.TenantID, decisionID, id.UserID, s.now()); err != nil {
			return idempotency.Result{}, err
		}
		_, err = s.d.Evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: sealing.EntryDecisionCancelled,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID,
			Payload: map[string]any{"decision_id": decisionID, "reason": sealing.CancelByAuthor},
		})
		return idempotency.Result{Status: 200, Type: resultDecision, ID: decisionID}, err
	})
	if err != nil {
		return Decision{}, false, err
	}
	got, err := s.Get(ctx, id, tenderID, decisionID)
	return got, replayed, err
}

// OnTenderClosed cancels every decision of the Tender awaiting approval in the closing transaction (§7.4.22).
func (s *Decisions) OnTenderClosed(ctx context.Context, t lifecycle.Tender) error {
	ids, err := s.d.Store.CancelOnClose(ctx, t.TenantID, t.ID, s.now())
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.d.Evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: t.TenantID, ChainKey: t.ID, OccurredAt: s.now(), EntryType: sealing.EntryDecisionCancelled,
			Actor: evidence.JobActor("tender_closed"), Payload: map[string]any{"decision_id": id, "reason": sealing.CancelTenderClosed},
		}); err != nil {
			return err
		}
	}
	return nil
}
