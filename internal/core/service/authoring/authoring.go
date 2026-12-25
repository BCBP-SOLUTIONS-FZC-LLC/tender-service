package authoring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// stepHolderTTL is how long a positive step-holder answer is cached for the draft routes (§7.3.1 rule 7).
const stepHolderTTL = 30 * time.Second

const (
	tableDraft = "section_draft"
	tableGap   = "gap"
)

type Deps struct {
	Tx       port.Transactor
	Store    portauth.Store
	Reads    portauth.ReadStore
	Tenders  portlc.TenderAccess
	Engine   portlc.WorkflowEngine
	Steps    portlc.StepActions
	Catalog  portlc.WorkflowCatalog
	Failures portlc.FailureRecorder
	// FailureStore reads and resolves the terminal-failure records the authoring runs job replays (§7.3.26 item 8).
	FailureStore portlc.FailureStore
	// Log receives the failed attempts of the decision step job and the error lines of store failures; nil logs
	// nothing.
	Log    port.Logger
	Grants port.Grants
	// Memberships checks a Deliverable's owner (§7.3.32).
	Memberships port.Memberships
	// Directory names the raising departments in a Register export (§7.3.33).
	Directory port.DepartmentDirectory
	// Artifacts is the sealing module's render and void (§7.4.10).
	Artifacts portauth.Artifacts
	// ArtifactSeals tells an approval under way to the late verdict of a file.
	ArtifactSeals portauth.ArtifactSeals
	// Citations checks the source document of a counterparty item (§7.2.22 step 18).
	Citations portauth.Citations
	// Keys records a supplied key information field (§7.3.20 step 6).
	Keys portauth.KeySupplier
	// Terms is the documents module's check of a gap's term; nil leaves every gap to its resolution routes.
	Terms        portauth.GapTerms
	Profiles     port.ProfileSource
	Objects      port.ObjectStore
	Crypto       port.Encrypter
	Cache        port.Cache
	Evidence     port.EvidenceLog
	Outbox       port.Outbox
	Writes       *write.Runner
	Lease        time.Duration
	Generation   portauth.Generation
	Principals   portauth.Principals
	Entitlements port.EntitlementSource
	// Limiter applies the generation limiter of §14.5 with GenerationLimit.
	Limiter         *ratelimit.Limiter
	GenerationLimit ratelimit.Limit
	// RenderLimit is the render limiter of §14.5, counted by a submission that renders the artifact for approval.
	RenderLimit ratelimit.Limit
	// FileMaxBytes is the native-file limit of an uploaded file version (§7.3.7 step 1).
	FileMaxBytes int64
	// Metrics counts the failures the module cannot answer; nil records nothing.
	Metrics port.Metrics
	// Promoter and Promotions serve the library promotion route of release phase 2 (§7.6.9); both are nil before it.
	Promoter   portauth.LibraryPromoter
	Promotions portauth.PromotionStore
}

// Authoring holds the module's write use cases (§7.3).
type Authoring struct {
	d     Deps
	now   func() time.Time
	newID func() uuid.UUID
}

func New(d Deps) *Authoring {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &Authoring{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// target is a Section with its Deliverable and Tender, read before a write.
type target struct {
	tender      lifecycle.Tender
	section     authoring.Section
	deliverable authoring.Deliverable
}

func (a *Authoring) target(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID, need access.Level) (target, error) {
	t, err := a.d.Tenders.Load(ctx, id, tenderID, need, need > access.LevelView)
	if err != nil {
		return target{}, err
	}
	s, err := a.d.Reads.Section(ctx, id.TenantID, tenderID, sectionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return target{}, errcode.New(errcode.SectionNotFound, "")
	}
	if err != nil {
		return target{}, err
	}
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, s.DeliverableID)
	return target{tender: t, section: s, deliverable: d}, err
}

// open refuses a write on a closed Tender (§7.3.1 rule 4).
func open(t lifecycle.Tender) error {
	if t.TerminalAt != nil || t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

// lockOpen locks the Tender row, the first lock of a write transaction, and refuses on it a Tender closed since the
// unlocked check (§7.3.1 rules 4 and 12).
func (a *Authoring) lockOpen(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	t, err := a.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	return open(t)
}

// lockWorkable is lockOpen for a route that acts on a workflow, which also refuses a Tender put On hold since the
// unlocked check (§7.3.1 rule 4).
func (a *Authoring) lockWorkable(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	t, err := a.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	if err := open(t); err != nil {
		return err
	}
	if t.State == lifecycle.StateOnHold {
		return errcode.New(errcode.TenderOnHold, "")
	}
	return nil
}

// engineReadError maps a failed read of the Workflow Engine: a refusal of the service's rights and an answer the
// service does not map are INTERNAL_ERROR; a transport failure, a timeout and a 5xx are WORKFLOW_ENGINE_UNAVAILABLE
// (§16.1.5 rule 4).
func engineReadError(err error) error {
	var e *portlc.EngineError
	if errors.As(err, &e) {
		switch e.Kind {
		case portlc.EngineForbidden:
			return errcode.Wrap(errcode.InternalError, "the service's rights at the Workflow Engine are wrong", err)
		case portlc.EngineUnmapped:
			return errcode.Wrap(errcode.InternalError, "", err)
		case portlc.EngineUnavailable, portlc.EngineRefused, portlc.EngineDuplicate, portlc.EngineAlreadyTerminal, portlc.EngineInvalidState:
			return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
		}
	}
	return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
}

// steps reads the open tasks at the Deliverable's nodes with the caller's identity (§7.3.1 rule 6).
func (a *Authoring) steps(ctx context.Context, id identity.Identity, d authoring.Deliverable) ([]portlc.Step, error) {
	instance, err := a.d.Reads.StageInstance(ctx, id.TenantID, d.StageID)
	if err != nil || instance == nil {
		return nil, err
	}
	all, err := a.d.Engine.OpenSteps(ctx, id, instance, nil)
	if err != nil {
		return nil, engineReadError(err)
	}
	return slices.DeleteFunc(all, func(s portlc.Step) bool {
		return d.Nodes.TierOf(s.NodeKey) == 0 || (s.Status != "READY" && s.Status != "IN_PROGRESS")
	}), nil
}

// holder requires the caller to hold the prepare step. Only the draft routes pass cached (§7.3.1 rule 7).
func (a *Authoring) holder(ctx context.Context, id identity.Identity, d authoring.Deliverable, cached bool) error {
	tier := authoring.TierPrepare
	key := StepHolderKey(id.TenantID, d.ID, id.UserID)
	if cached {
		if v, ok := a.d.Cache.Get(ctx, key); ok && bytes.Equal(v, []byte{byte(tier)}) {
			return nil
		}
	}
	steps, err := a.steps(ctx, id, d)
	if err != nil {
		return err
	}
	if !holds(steps, d, id.UserID) {
		return errcode.New(errcode.NotStepHolder, "")
	}
	a.d.Cache.Set(ctx, key, []byte{byte(tier)}, stepHolderTTL)
	return nil
}

// grantBatch is the most pairs one batch grant check of the Tender ACL Service takes (§16.3).
const grantBatch = 50

// batchCheck runs the batch grant check in batches of at most grantBatch pairs and answers in the order of pairs; one
// failed batch fails the check.
func batchCheck(ctx context.Context, g port.Grants, tenantID uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	out := make([]access.Grant, 0, len(pairs))
	for batch := range slices.Chunk(pairs, grantBatch) {
		grants, err := g.BatchCheck(ctx, tenantID, batch)
		if err != nil {
			return nil, err
		}
		out = append(out, grants...)
	}
	return out, nil
}

// recipients lists who follows a Section event: on an ordinary Tender the owning department and the step holders,
// on a restricted Tender the holders confirmed by the batch grant check; never the actor (§6.2.3.1).
func (a *Authoring) recipients(ctx context.Context, id identity.Identity, t lifecycle.Tender, d authoring.Deliverable, steps []portlc.Step) []map[string]any {
	users := holders(id, steps)
	if t.Restricted {
		users = a.confirmed(ctx, id, t.ID, users)
	}
	return recipientList(t.Restricted, d, users)
}

// holders lists the holders of the steps, once each, without the actor.
func holders(id identity.Identity, steps []portlc.Step) []uuid.UUID {
	var users []uuid.UUID
	for _, s := range steps {
		for _, u := range s.Holders {
			if u != id.UserID && !slices.Contains(users, u) {
				users = append(users, u)
			}
		}
	}
	return users
}

// confirmed keeps the users the batch grant check gives a view grant on the Tender; a failed check confirms none.
func (a *Authoring) confirmed(ctx context.Context, id identity.Identity, tenderID uuid.UUID, users []uuid.UUID) []uuid.UUID {
	if len(users) == 0 {
		return nil
	}
	pairs := make([]port.GrantPair, len(users))
	for i, u := range users {
		pairs[i] = port.GrantPair{TenderID: tenderID, UserID: u}
	}
	grants, err := batchCheck(ctx, a.d.Grants, id.TenantID, pairs)
	var out []uuid.UUID
	for i, u := range users {
		if err == nil && i < len(grants) && grants[i].Allows(access.LevelView, a.now()) {
			out = append(out, u)
		}
	}
	return out
}

// recipientList names the owning department on an ordinary Tender, then the users.
func recipientList(restricted bool, d authoring.Deliverable, users []uuid.UUID) []map[string]any {
	out := []map[string]any{}
	if !restricted {
		out = append(out, map[string]any{"kind": "department", "id": d.OwningDepartmentID.String()})
	}
	for _, u := range users {
		out = append(out, map[string]any{"kind": "user", "id": u.String()})
	}
	return out
}

// putObject stores bytes as one object and returns their SHA-256 in hex (§7.3.1 rule 14).
func (a *Authoring) putObject(ctx context.Context, key string, body []byte) (string, error) {
	upload, err := a.d.Objects.StartUpload(ctx, key, nil)
	if err == nil {
		err = a.d.Objects.UploadPart(ctx, key, upload, 1, body)
	}
	if err == nil {
		_, err = a.d.Objects.CompleteUpload(ctx, key, upload)
	}
	if err != nil {
		return "", errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func (a *Authoring) decrypt(ctx context.Context, tenantID uuid.UUID, table string, row uuid.UUID, ciphertext string) (string, error) {
	plain, err := a.d.Crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: table, RowID: row, Ciphertext: ciphertext}})
	if err != nil {
		return "", err
	}
	return string(plain[0]), nil
}

// StepHolderKey is the cache key of a positive step-holder answer (§7.3.1 rule 7).
func StepHolderKey(tenantID, deliverableID, userID uuid.UUID) string {
	return "tnd:steph:" + tenantID.String() + ":" + deliverableID.String() + ":" + userID.String()
}

// StepHolderKeys are the cached step-holder answers that a reassigned or superseded task at the node invalidates
// for the named users (§6.2.3.11).
func (a *Authoring) StepHolderKeys(ctx context.Context, tenantID, stageID uuid.UUID, nodeKey string, users []uuid.UUID) ([]string, error) {
	deliverables, err := a.d.Reads.DeliverablesOfStage(ctx, tenantID, stageID)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, d := range deliverables {
		if d.Nodes.TierOf(nodeKey) == 0 {
			continue
		}
		for _, u := range users {
			keys = append(keys, StepHolderKey(tenantID, d.ID, u))
		}
	}
	return keys, nil
}

// person is the actor of an entry: the caller, or the job or consumer that a system identity or one with no user
// names in its trace.
func person(id identity.Identity) evidence.Actor {
	if id.System || id.UserID == uuid.Nil {
		// A system identity names a subject only when it records for a run's automation principal (§7.3.27).
		a := evidence.JobActor(id.RequestID)
		if id.System {
			a.SubjectID = id.UserID
		}
		return a
	}
	return evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
}

func (a *Authoring) append(ctx context.Context, id identity.Identity, tenderID uuid.UUID, entryType string, payload map[string]any) (int64, error) {
	e, err := a.d.Evidence.Append(ctx, evidence.Draft{
		ID: a.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: a.now(), EntryType: entryType, Actor: person(id),
		Payload: payload, TraceID: id.RequestID,
	})
	return e.Seq, err
}

func (a *Authoring) enqueue(ctx context.Context, tenantID, tenderID uuid.UUID, typ string, payload map[string]any) error {
	return a.d.Outbox.Enqueue(ctx, port.Event{Type: typ, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(), Payload: payload})
}

// moveDeliverable moves a locked Deliverable, appends DeliverableMoved and enqueues TenderDeliverableChanged.
func (a *Authoring) moveDeliverable(ctx context.Context, id identity.Identity, d authoring.Deliverable, to authoring.DeliverableState,
	cause string, sections []uuid.UUID,
) (authoring.Deliverable, error) {
	after, err := a.d.Store.MoveDeliverable(ctx, d, to)
	if err != nil {
		return after, err
	}
	seq, err := a.append(ctx, id, d.TenderID, authoring.EntryDeliverableMoved, authoring.MovedFacts(after, &d.State, cause, sections, nil))
	if err != nil {
		return after, err
	}
	return after, a.enqueue(ctx, id.TenantID, d.TenderID, authoring.EventDeliverableChanged, authoring.ChangedEvent(after, seq, a.now()))
}

func (a *Authoring) at() string { return a.now().UTC().Format(time.RFC3339Nano) }
