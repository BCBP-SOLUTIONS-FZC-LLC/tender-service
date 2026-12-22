package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultResponse = "counterparty_response"
	// opResponseReceive is the terminal-failure operation of a failed outside answer (§7.4.18 step 14).
	opResponseReceive = "response_receive_completion"
	// codeWaitNotFound is the engine's answer to a node that holds no wait (§16.2.1).
	codeWaitNotFound = "WAIT_NOT_FOUND"
)

type ResponseDeps struct {
	Tx       port.Transactor
	Store    portseal.ResponseStore
	Refs     portseal.References
	Tenders  portlc.TenderAccess
	Moves    portlc.ResponseMoves
	Reader   portlc.InstanceReader
	Engine   portlc.NodeCompleter
	Profiles port.ProfileSource
	Failures portlc.FailureRecorder
	Crypto   port.Encrypter
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Writes   *write.Runner
	Log      port.Logger
	// Metrics counts the outside answer results that are not stored; nil counts nothing.
	Metrics port.Metrics
	// Conditions opens the post-bid item of a favourable conditional award; nil refuses such an award.
	Conditions portseal.ConditionRecorder
	// Securities and PostAward make the post-award records of a letter of award (§7.6.6); either nil makes none.
	Securities portcomm.SecurityEffects
	PostAward  portdoc.PostAwardReader
	// Outcomes updates the outcome record from a superseding award (§7.4.19 step 5); nil updates none.
	Outcomes portcomm.OutcomeEffects
}

// Responses records, corrects and reads the counterparty responses of a Tender (§7.4.18, §7.4.19, §7.4.23).
type Responses struct {
	d     ResponseDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewResponses(d ResponseDeps) *Responses {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &Responses{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// WithConditions sets the post-bid register that records a conditional award's condition. It is set after
// construction because the register is built after the responses.
func (s *Responses) WithConditions(c portseal.ConditionRecorder) *Responses {
	s.d.Conditions = c
	return s
}

// WithSecurities names the Commercial side of a letter of award and the Key Tender Information reader that states its
// post-award requirements. They are set after construction because Commercial is built after the responses.
func (s *Responses) WithSecurities(e portcomm.SecurityEffects, r portdoc.PostAwardReader) *Responses {
	s.d.Securities, s.d.PostAward = e, r
	return s
}

// letterOfAward reports whether the response is a favourable award of kind letter_of_award (§7.4.18 step 10).
func letterOfAward(r sealing.Response) bool {
	return r.Kind == sealing.ResponseAward && r.Favourable != nil && *r.Favourable && r.AwardKind != nil && *r.AwardKind == "letter_of_award"
}

// postAwardRequirements reads the requirements of a letter of award before the transaction, because the Key Tender
// Information is encrypted under the key service (§7.6.6 step 1).
func (s *Responses) postAwardRequirements(ctx context.Context, rec sealing.Response) ([]documents.PostAwardRequirement, error) {
	if s.d.Securities == nil || s.d.PostAward == nil || !letterOfAward(rec) {
		return nil, nil
	}
	return s.d.PostAward.PostAwardRequirements(ctx, rec.TenantID, rec.TenderID)
}

// awardSecurities makes the post-award records and marks the bid bonds, once per Tender: a letter of award that
// follows another makes none (§7.4.18 step 10, §7.4.19 step 6).
func (s *Responses) awardSecurities(ctx context.Context, id identity.Identity, rec sealing.Response, reqs []documents.PostAwardRequirement) error {
	if s.d.Securities == nil || !letterOfAward(rec) {
		return nil
	}
	earlier, err := s.d.Store.LetterOfAwardRecorded(ctx, rec.TenantID, rec.TenderID, rec.ID)
	if err != nil || earlier {
		return err
	}
	return s.d.Securities.AwardSecurities(ctx, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID,
		rec.TenantID, rec.TenderID, *rec.AwardedOn, reqs)
}

// awardFacts is what an award response says for the outcome record (§7.6.12 rule 6); other kinds say nothing.
func awardFacts(r sealing.Response) *lifecycle.AwardFacts {
	if r.Kind != sealing.ResponseAward || r.AwardedOn == nil {
		return nil
	}
	a := &lifecycle.AwardFacts{AwardedOn: *r.AwardedOn, Value: r.ContractValue, Currency: r.Currency}
	for _, c := range r.Competitors {
		a.Competitors = append(a.Competitors, lifecycle.Competitor{Name: c.Name, Price: c.Price, Currency: c.Currency, Rank: c.Rank})
	}
	return a
}

// laterOutcome hands a letter of award recorded on a Won Tender to the outcome record. The move to Won wrote the record
// from an earlier response, so this one moves nothing (§7.4.18 step 8).
func (s *Responses) laterOutcome(ctx context.Context, id identity.Identity, cur lifecycle.Tender, rec sealing.Response) error {
	if s.d.Outcomes == nil || cur.State != lifecycle.StateWon || !letterOfAward(rec) {
		return nil
	}
	return s.d.Outcomes.LaterAward(ctx, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID,
		rec.TenantID, rec.TenderID, *awardFacts(rec), rec.ReasonCategory)
}

// correctOutcome hands a correction of the outcome record's award to the record, when the Tender has one (§7.4.19
// step 5).
func (s *Responses) correctOutcome(ctx context.Context, id identity.Identity, rec sealing.Response) error {
	award := awardFacts(rec)
	if s.d.Outcomes == nil || award == nil {
		return nil
	}
	rests, err := s.d.Store.InRecordAward(ctx, rec.TenantID, rec.TenderID, rec.ID)
	if err != nil || !rests {
		return err
	}
	return s.d.Outcomes.CorrectAward(ctx, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID,
		rec.TenantID, rec.TenderID, *award, rec.ReasonCategory)
}

// WithOutcomes names the Commercial side of a superseding award. It is set after construction because Commercial is
// built after the responses.
func (s *Responses) WithOutcomes(o portcomm.OutcomeEffects) *Responses {
	s.d.Outcomes = o
	return s
}

// ResponseInput is a recording request (§5.2.4.4.2).
type ResponseInput struct {
	Kind                sealing.ResponseKind
	ReceivedAt          time.Time
	SubmissionID        *uuid.UUID
	DocumentVersionID   *uuid.UUID
	Favourable          *bool
	AwardKind           *string
	AwardedOn           *string
	ContractValue       *string
	Currency            *string
	ReasonCategory      *string
	Competitors         []sealing.Competitor
	RequestedValidUntil *string
	Text                sealing.ResponseText
}

// Response is a response with its decrypted text, which is null once redacted.
type Response struct {
	sealing.Response
	Text sealing.ResponseText
}

func (s *Responses) requireRecorder(ctx context.Context, id identity.Identity) error {
	return s.d.Tenders.RequireTenderBDOrAdmin(ctx, id)
}

// Record checks and records a response, moves the Tender or a Stage when the kind says so, and after the commit posts
// the outside answer to the workflow. A repeated key answers the first response before any check (§7.4.18).
func (s *Responses) Record(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in ResponseInput) (Response, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Response{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if err := s.requireRecorder(ctx, id); err != nil {
		return Response{}, false, err
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Response{}, false, err
	}
	rec := s.newResponse(id, tenderID, in)
	holders := s.d.Tenders.Holders(ctx, t, id.UserID)
	if err := s.checkRecording(ctx, t, rec, in); err != nil {
		return Response{}, false, err
	}
	if err := s.encryptText(ctx, id.TenantID, &rec, in.Text); err != nil {
		return Response{}, false, err
	}
	cond, err := s.sealCondition(ctx, id.TenantID, rec, in.Text)
	if err != nil {
		return Response{}, false, err
	}
	awardReqs, err := s.postAwardRequirements(ctx, rec)
	if err != nil {
		return Response{}, false, err
	}
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		cur, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := checkRecordingState(cur, rec); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Store.InsertResponse(ctx, rec); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Moves.ApplyResponse(ctx, id, cur, portlc.ResponseMove{ResponseID: rec.ID, Kind: string(rec.Kind), Favourable: rec.Favourable,
			AwardKind: rec.AwardKind, ReasonCategory: rec.ReasonCategory, Award: awardFacts(rec), Holders: holders}); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.laterOutcome(ctx, id, cur, rec); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.awardSecurities(ctx, id, rec, awardReqs); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.recordCondition(ctx, id, rec, cond); err != nil {
			return idempotency.Result{}, err
		}
		return s.commit(ctx, id, cur, rec, in.Text)
	})
	if err != nil {
		return Response{}, false, err
	}
	if !replayed {
		s.answer(ctx, id, rec)
	}
	got, err := s.Get(ctx, id, tenderID, res.ID)
	return got, replayed, err
}

func (s *Responses) newResponse(id identity.Identity, tenderID uuid.UUID, in ResponseInput) sealing.Response {
	return sealing.Response{
		ID: s.newID(), TenantID: id.TenantID, TenderID: tenderID, Kind: in.Kind, SubmissionID: in.SubmissionID,
		DocumentVersionID: in.DocumentVersionID, ReceivedAt: in.ReceivedAt, RecordedBy: id.UserID, Favourable: in.Favourable,
		AwardKind: in.AwardKind, AwardedOn: in.AwardedOn, ContractValue: in.ContractValue, Currency: in.Currency,
		ReasonCategory: in.ReasonCategory, Competitors: in.Competitors, RequestedValidUntil: in.RequestedValidUntil,
	}
}

// checkRecording runs steps 1 to 5 of §7.4.18 before the transaction.
func (s *Responses) checkRecording(ctx context.Context, t lifecycle.Tender, rec sealing.Response, in ResponseInput) error {
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	if !slices.Contains(sealing.ResponseKinds, rec.Kind) {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "kind", Message: "is not a response kind"})
	}
	if err := responseFields(rec).Validate(t.OfferValidUntil); err != nil {
		return err
	}
	if err := checkRecordingState(t, rec); err != nil {
		return err
	}
	if err := sealing.CheckReasonCategory(rec.ReasonCategory); err != nil {
		return err
	}
	if err := sealing.CheckResponseText(in.Text); err != nil {
		return err
	}
	if conditionalAward(rec) && (in.Text.Notes == nil || strings.TrimSpace(*in.Text.Notes) == "") {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "notes",
			Message: "is required for a favourable conditional award: it is the condition"})
	}
	return s.checkReferences(ctx, rec)
}

func checkRecordingState(t lifecycle.Tender, rec sealing.Response) error {
	switch {
	case t.State.Closed():
		return errcode.New(errcode.TenderClosed, "")
	case !sealing.ResponseAllowedIn(rec.Kind, rec.Favourable, t.State):
		return errcode.New(errcode.ResponseNotAllowedInState, "")
	}
	return nil
}

func responseFields(r sealing.Response) sealing.ResponseFields {
	return sealing.ResponseFields{Kind: r.Kind, Favourable: r.Favourable, AwardKind: r.AwardKind, AwardedOn: r.AwardedOn,
		ContractValue: r.ContractValue, Currency: r.Currency, RequestedValidUntil: r.RequestedValidUntil, Competitors: r.Competitors}
}

// checkReferences checks the Submission record and the document version a response names (§7.4.18 step 4).
func (s *Responses) checkReferences(ctx context.Context, r sealing.Response) error {
	if r.SubmissionID != nil {
		ok, err := s.d.Refs.CurrentSubmission(ctx, r.TenantID, r.TenderID, *r.SubmissionID)
		if err != nil {
			return err
		}
		if !ok {
			return errcode.New(errcode.SubmissionReferenceInvalid, "")
		}
	}
	if r.DocumentVersionID != nil {
		ok, err := s.d.Refs.LiveDocumentVersion(ctx, r.TenantID, r.TenderID, *r.DocumentVersionID)
		if err != nil {
			return err
		}
		if !ok {
			return errcode.New(errcode.DocumentReferenceInvalid, "")
		}
	}
	return nil
}

// encryptText encrypts the stated reason and the notes under the tenant's key before the transaction (§7.4.18).
// conditionalAward reports whether the response is a favourable conditional award, which opens a post-bid item that
// records the condition (§2.13.6 item 10).
func conditionalAward(r sealing.Response) bool {
	return r.Kind == sealing.ResponseAward && r.Favourable != nil && *r.Favourable &&
		r.AwardKind != nil && *r.AwardKind == sealing.AwardConditional
}

// postBidCondition is the post-bid kind of a condition item, named here because modules meet only through ports.
const postBidCondition = "condition"

// sealedCondition is the condition item sealed before the recording transaction; a zero value records none.
type sealedCondition struct {
	itemID          uuid.UUID
	protected, hash string
}

func (s *Responses) sealCondition(ctx context.Context, tenantID uuid.UUID, rec sealing.Response, text sealing.ResponseText) (sealedCondition, error) {
	if !conditionalAward(rec) {
		return sealedCondition{}, nil
	}
	if s.d.Conditions == nil {
		return sealedCondition{}, errors.New("no post-bid register records the condition of a conditional award")
	}
	id, protected, hash, err := s.d.Conditions.Seal(ctx, tenantID, *text.Notes)
	return sealedCondition{itemID: id, protected: protected, hash: hash}, err
}

func (s *Responses) recordCondition(ctx context.Context, id identity.Identity, rec sealing.Response, c sealedCondition) error {
	if c.itemID == uuid.Nil {
		return nil
	}
	return s.d.Conditions.RecordInTx(ctx, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID,
		id.TenantID, rec.TenderID, c.itemID, postBidCondition, nil, rec.SubmissionID, nil, c.protected, c.hash)
}

func (s *Responses) encryptText(ctx context.Context, tenantID uuid.UUID, rec *sealing.Response, text sealing.ResponseText) error {
	if text.Empty() {
		return nil
	}
	plain, err := json.Marshal(text)
	if err != nil {
		return err
	}
	protected, err := s.d.Crypto.Encrypt(ctx, tenantID, sealing.TableResponse, rec.ID, plain)
	if err != nil {
		return err
	}
	rec.Protected = &protected
	return nil
}

// commit writes the evidence entry and the event of a response, in the recording transaction (§7.4.18 step 11, §7.4.19 step 7).
func (s *Responses) commit(ctx context.Context, id identity.Identity, t lifecycle.Tender, rec sealing.Response, text sealing.ResponseText) (idempotency.Result, error) {
	facts := map[string]any{"response_id": rec.ID, "kind": string(rec.Kind)}
	if rec.Favourable != nil {
		facts["favourable"] = *rec.Favourable
	}
	if rec.AwardKind != nil {
		facts["award_kind"] = *rec.AwardKind
	}
	if rec.SupersedesID != nil {
		facts["supersedes_response_id"] = *rec.SupersedesID
	}
	if !text.Empty() {
		plain, err := json.Marshal(text)
		if err != nil {
			return idempotency.Result{}, err
		}
		sum := sha256.Sum256(plain)
		facts["text_hash"] = hex.EncodeToString(sum[:])
	}
	e, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: rec.TenderID, OccurredAt: s.now(), EntryType: sealing.EntryResponseRecorded,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	to, err := recipients(ctx, s.d.Tenders, t, id.UserID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := s.d.Outbox.Enqueue(ctx, port.Event{Type: sealing.EventResponseReceived, TenantID: rec.TenantID, OrderingKey: rec.TenderID,
		Subject: rec.TenderID.String(), Payload: responseEvent(rec, e.Seq, to, s.now())}); err != nil {
		return idempotency.Result{}, err
	}
	return idempotency.Result{Status: 201, Type: resultResponse, ID: rec.ID}, nil
}

// responseEvent is TenderSubmissionResponseReceived (§6.2.4.4).
func responseEvent(r sealing.Response, chainSeq int64, to []map[string]any, at time.Time) map[string]any {
	p := map[string]any{
		"tender_id": r.TenderID, "response_id": r.ID, "kind": string(r.Kind), "received_at": r.ReceivedAt.UTC(),
		"recorded_by_user_id": r.RecordedBy, "recipients": to, "occurred_at": at.UTC(), "chain_seq": chainSeq,
	}
	if r.SubmissionID != nil {
		p["submission_id"] = *r.SubmissionID
	}
	if r.Favourable != nil {
		p["favourable"] = *r.Favourable
	}
	for k, v := range map[string]*string{"award_kind": r.AwardKind, "awarded_on": r.AwardedOn, "currency": r.Currency} {
		if v != nil {
			p[k] = *v
		}
	}
	if r.ContractValue != nil {
		p["contract_value"] = *r.ContractValue
	}
	if r.SupersedesID != nil {
		p["supersedes_response_id"] = *r.SupersedesID
	}
	return p
}

// outcome is what the receive task is answered with (§7.4.18 step 12).
func outcome(r sealing.Response) string {
	switch {
	case r.Favourable == nil:
		return "received"
	case *r.Favourable:
		return "favourable"
	}
	return "unfavourable"
}

// answer posts the outside answer after the commit and stores its result on the response; the recorded response stands
// whatever the engine did (§7.4.18 steps 12 to 15). A store that fails is tried once more in a fresh transaction. When
// that fails too the caller still gets the response, and the loss is logged and counted.
func (s *Responses) answer(ctx context.Context, id identity.Identity, rec sealing.Response) {
	completion, fail := s.post(ctx, id, rec)
	store := func(ctx context.Context) error {
		if _, err := s.d.Store.SetWorkflowCompletion(ctx, rec.TenantID, rec.ID, completion); err != nil {
			return err
		}
		if fail == nil {
			return nil
		}
		fail.ID, fail.TenantID, fail.TenderID, fail.SubjectID = uuid.Nil, rec.TenantID, &rec.TenderID, &rec.ID
		fail.Operation, fail.Attempts, fail.At = opResponseReceive, 1, s.now()
		return s.d.Failures.Record(ctx, *fail)
	}
	err := s.d.Tx.RunInTx(ctx, store)
	if err != nil {
		err = s.d.Tx.RunInTx(ctx, store)
	}
	if err == nil {
		return
	}
	s.d.Metrics.ResponseResultStoreFailure()
	if s.d.Log != nil {
		s.d.Log.Error("the outside answer of a counterparty response was not stored", map[string]any{
			"response_id": rec.ID.String(), "operation": opResponseReceive, "completion": completion, "error": err.Error(),
		})
	}
}

// post finds the receive task the profile maps the kind to among the current nodes of the Tender's live Stage instances
// and completes it. It answers none when no wait matches.
func (s *Responses) post(ctx context.Context, id identity.Identity, rec sealing.Response) (string, *portlc.TerminalFailure) {
	failed := func(err error, instance *uuid.UUID, node string) (string, *portlc.TerminalFailure) {
		code := "ENGINE_UNAVAILABLE"
		if e := new(portlc.EngineError); errors.As(err, &e) && e.Code != "" {
			code = e.Code
		} else if ec, ok := errcode.As(err); ok {
			code = ec.Code.Name()
		}
		inputs := map[string]any{"response_id": rec.ID, "node_key": node}
		if instance != nil {
			inputs["instance_id"] = *instance
		}
		return sealing.CompletionFailed, &portlc.TerminalFailure{Inputs: inputs, ErrorCode: code}
	}
	if rec.Kind == sealing.ResponseAward && rec.AwardKind != nil && *rec.AwardKind == sealing.AwardConditional {
		return sealing.CompletionNone, nil
	}
	prof, err := s.d.Profiles.Latest(ctx, rec.TenantID)
	if err != nil {
		return failed(err, nil, "")
	}
	node, ok := prof.ResponseNode(string(rec.Kind))
	if !ok {
		return sealing.CompletionNone, nil
	}
	instances, err := s.d.Moves.LiveInstances(ctx, rec.TenantID, rec.TenderID)
	if err != nil {
		return failed(err, nil, node)
	}
	for _, instance := range instances {
		view, err := s.d.Reader.Instance(ctx, rec.TenantID, instance)
		if err != nil {
			return failed(err, &instance, node)
		}
		if !slices.Contains(view.LiveNodes, node) {
			continue
		}
		vars := map[string]any{"outcome": outcome(rec), "response_id": rec.ID, "kind": string(rec.Kind)}
		if rec.Favourable != nil {
			vars["favourable"] = *rec.Favourable
		}
		if rec.AwardKind != nil {
			vars["award_kind"] = *rec.AwardKind
		}
		if err := s.d.Engine.CompleteNode(ctx, id, instance, node, vars, "response-answer-"+rec.ID.String()); err != nil {
			return failed(err, &instance, node)
		}
		return sealing.CompletionCompleted, nil
	}
	return sealing.CompletionNone, nil
}

// ReplayAnswer posts the outside answer of a response again for a Tender Admin's replay of its terminal failure, to the
// node the profile maps, with the key of the first post (§7.1.30 step 4, §7.4.18 steps 12 to 14). It runs before the
// replay's transaction, because it calls the engine. An answer that is no longer failed is left alone. A post that
// reaches the node, or finds no wait, settles the answer. `WAIT_NOT_FOUND` settles it as none and writes no record,
// because no later replay can reach a wait the engine no longer holds. Any other failure, `NOT_WAITING` included, writes
// a new terminal-failure record that can be replayed again (§7.1.30 step 6).
func (s *Responses) ReplayAnswer(ctx context.Context, tenantID, responseID uuid.UUID) error {
	var rec sealing.Response
	err := s.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var e error
		rec, e = s.d.Store.Response(ctx, tenantID, responseID)
		return e
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil
	}
	if err != nil || rec.WorkflowCompletion == nil || *rec.WorkflowCompletion != sealing.CompletionFailed {
		return err
	}
	who := identity.Identity{TenantID: tenantID, UserID: rec.RecordedBy, RequestID: opResponseReceive}
	completion, fail := s.post(ctx, who, rec)
	if fail != nil && fail.ErrorCode == codeWaitNotFound {
		completion, fail = sealing.CompletionNone, nil
	}
	return s.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		if fail != nil {
			fail.ID, fail.TenantID, fail.TenderID, fail.SubjectID = uuid.Nil, rec.TenantID, &rec.TenderID, &rec.ID
			fail.Operation, fail.Attempts, fail.At = opResponseReceive, 1, s.now()
			return s.d.Failures.Record(ctx, *fail)
		}
		_, err := s.d.Store.SettleFailedCompletion(ctx, tenantID, rec.ID, completion)
		return err
	})
}

// CorrectInput is a correction request (§5.2.4.4.4). SameKind and SameFavourable, when sent, must equal those of the
// response corrected; the other fields are stated in full.
type CorrectInput struct {
	ResponseInput
	SameKind       *sealing.ResponseKind
	SameFavourable *bool
}

// Correct records a response that supersedes the current response of its fact. It moves no Tender or Stage and
// completes no task (§7.4.19).
func (s *Responses) Correct(ctx context.Context, id identity.Identity, key *write.Key, tenderID, responseID uuid.UUID, in CorrectInput) (Response, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Response{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if err := s.requireRecorder(ctx, id); err != nil {
		return Response{}, false, err
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Response{}, false, err
	}
	old, err := s.find(ctx, id.TenantID, tenderID, responseID)
	if err != nil {
		return Response{}, false, err
	}
	if old.Superseded {
		return Response{}, false, errcode.New(errcode.ResponseAlreadySuperseded, "")
	}
	if (in.SameKind != nil && *in.SameKind != old.Kind) || (in.SameFavourable != nil && !sameBool(in.SameFavourable, old.Favourable)) {
		return Response{}, false, errcode.New(errcode.SupersedeMismatch, "")
	}
	in.Kind, in.Favourable = old.Kind, old.Favourable
	rec := s.newResponse(id, tenderID, in.ResponseInput)
	rec.SupersedesID = &old.ID
	if err := responseFields(rec).Validate(t.OfferValidUntil); err != nil {
		return Response{}, false, err
	}
	if err := sealing.CheckReasonCategory(rec.ReasonCategory); err != nil {
		return Response{}, false, err
	}
	if err := sealing.CheckResponseText(in.Text); err != nil {
		return Response{}, false, err
	}
	if err := s.checkReferences(ctx, rec); err != nil {
		return Response{}, false, err
	}
	if err := s.encryptText(ctx, id.TenantID, &rec, in.Text); err != nil {
		return Response{}, false, err
	}
	awardReqs, err := s.postAwardRequirements(ctx, rec)
	if err != nil {
		return Response{}, false, err
	}
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		cur, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Store.InsertResponse(ctx, rec); errors.Is(err, sealing.ErrAlreadySuperseded) {
			return idempotency.Result{}, errcode.New(errcode.ResponseAlreadySuperseded, "")
		} else if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.awardSecurities(ctx, id, rec, awardReqs); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.correctOutcome(ctx, id, rec); err != nil {
			return idempotency.Result{}, err
		}
		return s.commit(ctx, id, cur, rec, in.Text)
	})
	if err != nil {
		return Response{}, false, err
	}
	got, err := s.Get(ctx, id, tenderID, res.ID)
	return got, replayed, err
}

func sameBool(a, b *bool) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// find reads a response of the Tender.
func (s *Responses) find(ctx context.Context, tenantID, tenderID, responseID uuid.UUID) (sealing.Response, error) {
	r, err := s.d.Store.Response(ctx, tenantID, responseID)
	if errors.Is(err, sealing.ErrNotFound) || (err == nil && r.TenderID != tenderID) {
		return sealing.Response{}, errcode.New(errcode.ResponseNotFound, "")
	}
	return r, err
}

// Get reads a response with its stated reason and notes (§7.4.23).
func (s *Responses) Get(ctx context.Context, id identity.Identity, tenderID, responseID uuid.UUID) (Response, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return Response{}, err
	}
	r, err := s.find(ctx, id.TenantID, tenderID, responseID)
	if err != nil {
		return Response{}, err
	}
	out, err := s.withText(ctx, id.TenantID, []sealing.Response{r})
	if err != nil {
		return Response{}, err
	}
	return out[0], nil
}

// List reads a page of the Tender's responses, newest received first, decrypting the texts in one call (§7.4.23 step 2).
func (s *Responses) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f sealing.ResponseFilter) ([]Response, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	limit := f.Limit
	f.Limit = limit + 1
	rows, err := s.d.Store.Responses(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	out, err := s.withText(ctx, id.TenantID, rows)
	return out, more, err
}

func (s *Responses) withText(ctx context.Context, tenantID uuid.UUID, rows []sealing.Response) ([]Response, error) {
	out := make([]Response, len(rows))
	var items []port.Protected
	var at []int
	for i, r := range rows {
		out[i] = Response{Response: r}
		if r.Protected != nil && *r.Protected != redacted {
			items = append(items, port.Protected{Table: sealing.TableResponse, RowID: r.ID, Ciphertext: *r.Protected})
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
		if err := json.Unmarshal(plain[j], &out[i].Text); err != nil {
			return nil, err
		}
	}
	return out, nil
}
