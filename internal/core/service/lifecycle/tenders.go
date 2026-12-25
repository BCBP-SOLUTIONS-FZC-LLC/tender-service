package lifecycle

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultTender = "tender"

var reportingFields = []string{"client_id", "sector", "region", "estimated_value", "bd_owner_user_id"}

type Detail struct {
	lifecycle.Tender
	LiveStages []lifecycle.LiveStage
	// BidCostItems is set by the single-Tender reads and writes, not by the list.
	BidCostItems []lifecycle.BidCostItem
	// BidCostCategories are the categories the Tender can hold, set with BidCostItems (§5.2.1.1.3).
	BidCostCategories []lifecycle.BidCostCategoryView
	// MailLinks is set with BidCostItems, and empty for a caller outside Tender/BD (§7.2.23).
	MailLinks []lifecycle.MailLinkCount
}

func (s *Tenders) mailLinksFor(ctx context.Context, id identity.Identity, t lifecycle.Tender) ([]lifecycle.MailLinkCount, error) {
	none := []lifecycle.MailLinkCount{}
	if s.mailLinks == nil {
		return none, nil
	}
	err := s.access.RequireTenderBDOrAdmin(ctx, id)
	if e, ok := errcode.As(err); ok && e.Code == errcode.RoleInsufficient {
		return none, nil
	}
	if err != nil {
		return nil, err
	}
	links, err := s.mailLinks.TenderMailLinks(ctx, t.TenantID, t.ID)
	if err != nil || links == nil {
		return none, err
	}
	return links, nil
}

func (d Detail) Headline() string { return lifecycle.Headline(d.State, d.LiveStages) }

type Page struct {
	Items []Detail
	Next  *lifecycle.Cursor
}

type Tenders struct {
	access      *Access
	store       portlc.Store
	evidence    port.EvidenceLog
	outbox      port.Outbox
	writes      *write.Runner
	citations   portlc.Citations
	crypto      port.Encrypter
	closedHooks []ClosedHook
	outcome     OutcomeHook
	profiles    port.ProfileSource
	flagger     portlc.AddendumFlagger
	required    portauth.RequiredDocuments
	engine      EngineSettler
	stages      portauth.StageDeliverables
	packages    portlc.TenderPackages
	extraction  portlc.ExtractionTrigger
	grantList   portlc.SystemGrantList
	mailLinks   portlc.MailLinks
	metrics     port.Metrics
	now         func() time.Time
	newID       func() uuid.UUID
}

func NewTenders(a *Access, store portlc.Store, log port.EvidenceLog, out port.Outbox, writes *write.Runner,
	crypto port.Encrypter, hooks ...ClosedHook,
) *Tenders {
	return &Tenders{access: a, store: store, evidence: log, outbox: out, writes: writes, crypto: crypto, closedHooks: hooks, metrics: port.NopMetrics{}, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// WithMailLinks puts the handovers that have file links on the Tender detail.
func (s *Tenders) WithMailLinks(m portlc.MailLinks) *Tenders {
	s.mailLinks = m
	return s
}

// EngineSettler makes a Tender's pending Stage calls inline after a hold or resume.
type EngineSettler interface {
	Settle(ctx context.Context, tenantID, tenderID uuid.UUID, each, budget time.Duration)
}

func (s *Tenders) WithEngine(e EngineSettler) *Tenders {
	s.engine = e
	return s
}

// WithCitations names the clean-files check of the executed contract copy (§7.2.22 step 18).
func (s *Tenders) WithCitations(c portlc.Citations) *Tenders {
	s.citations = c
	return s
}

// WithPackages names the Packages the evaluation's Stage row waits for; without it the row never completes.
func (s *Tenders) WithPackages(p portlc.TenderPackages) *Tenders {
	s.packages = p
	return s
}

func (s *Tenders) WithMetrics(m port.Metrics) *Tenders {
	s.metrics = m
	return s
}

func (s *Tenders) WithExtractions(x portlc.ExtractionTrigger) *Tenders {
	s.extraction = x
	return s
}

// WithDecisions runs the sealing module's closed-state effect first, as §7.1.13 step 5 orders: decisions awaiting
// approval are cancelled before the other modules' effects.
func (s *Tenders) WithDecisions(h ClosedHook) *Tenders {
	s.closedHooks = append([]ClosedHook{h}, s.closedHooks...)
	return s
}

// WithClosedHook runs another module's closed-state effects after those already named.
func (s *Tenders) WithClosedHook(h ClosedHook) *Tenders {
	s.closedHooks = append(s.closedHooks, h)
	return s
}

// WithOutcomeHook names the module that writes the outcome record. It runs after every closed-state hook (§7.6.12).
func (s *Tenders) WithOutcomeHook(h OutcomeHook) *Tenders {
	s.outcome = h
	return s
}

// WithDeliverables names the module that creates and abandons a Stage's Deliverables (§7.3.2, §7.3.31), and runs
// its closed-state effects when it has any (§6.2.3.14).
func (s *Tenders) WithDeliverables(d portauth.StageDeliverables) *Tenders {
	s.stages = d
	if h, ok := d.(ClosedHook); ok {
		s.closedHooks = append(s.closedHooks, h)
	}
	return s
}

func (s *Tenders) Create(ctx context.Context, id identity.Identity, key *write.Key, in lifecycle.NewTender) (Detail, bool, error) {
	if err := s.access.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return Detail{}, false, err
	}
	if stored, done, err := s.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Detail{}, false, err
		}
		d, err := s.Get(ctx, id, stored.ID)
		return d, true, err
	}
	if err := in.Validate(); err != nil {
		return Detail{}, false, err
	}
	client, err := s.checkClient(ctx, id.TenantID, in.ClientID)
	if err != nil {
		return Detail{}, false, err
	}
	in.TakeClientDetails(client.Sector, client.Region)
	if err := s.checkReissued(ctx, id, in.ReissuesTenderID); err != nil {
		return Detail{}, false, err
	}
	// A catalogue that cannot be read leaves the list empty, because a notice is not held back for it (§6.2.1.1).
	var departments []uuid.UUID
	if bd, err := s.access.TenderBDDepartment(ctx, id.TenantID); err == nil {
		departments = []uuid.UUID{bd}
	}
	res, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		now := s.now()
		t, err := s.store.Insert(ctx, s.newID(), id.TenantID, in, now)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.evidence.CreateTenderChain(ctx, id.TenantID, t.ID); err != nil {
			return idempotency.Result{}, err
		}
		seq, err := s.appendFact(ctx, id, t.ID, lifecycle.EntryTenderRecorded, lifecycle.RecordedFacts(t, "manual"))
		if err != nil {
			return idempotency.Result{}, err
		}
		ev := lifecycle.LifecycleEvent(t, seq, map[string]any{
			"origin": "manual", "received_at": t.ReceivedAt.UTC().Format(time.RFC3339Nano),
			"recipients": lifecycle.Recipients(t.Restricted, departments, nil),
		})
		if err := s.enqueue(ctx, t, lifecycle.EventReceived, ev); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 201, Type: resultTender, ID: t.ID}, nil
	})
	if err != nil {
		return Detail{}, false, err
	}
	d, err := s.Get(ctx, id, res.ID)
	return d, replayed, err
}

func (s *Tenders) Get(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (Detail, error) {
	t, err := s.load(ctx, id, tenderID, access.LevelView, false)
	if err != nil {
		return Detail{}, err
	}
	return s.detail(ctx, id, t)
}

func (s *Tenders) List(ctx context.Context, id identity.Identity, f portlc.ListFilter) (Page, error) {
	broad, err := s.access.broad(ctx, id)
	if err != nil {
		return Page{}, err
	}
	f.TenantID, f.BroadStanding = id.TenantID, broad
	for dep := range id.Departments {
		f.CallerDepartment = append(f.CallerDepartment, dep)
	}
	shown, next, err := s.visiblePage(ctx, id, f)
	if err != nil {
		return Page{}, err
	}
	page := Page{Next: next}
	ids := make([]uuid.UUID, 0, len(shown))
	for _, t := range shown {
		ids = append(ids, t.ID)
	}
	live, err := s.store.LiveStages(ctx, id.TenantID, ids)
	if err != nil {
		return Page{}, err
	}
	for _, t := range shown {
		page.Items = append(page.Items, Detail{Tender: t, LiveStages: live[t.ID]})
	}
	return page, nil
}

// maxVisibleRounds bounds the reads of one list call (§7.1.3 step 3).
const maxVisibleRounds = 3

// visiblePage reads until it holds a page of Tenders the caller may see, the
// rows run out or maxVisibleRounds reads are done. A full page continues after
// its last shown Tender. A page cut short by the round bound continues after
// the last row examined, which may be a Tender the caller cannot see (§7.1.3
// step 4).
func (s *Tenders) visiblePage(ctx context.Context, id identity.Identity, f portlc.ListFilter) ([]lifecycle.Tender, *lifecycle.Cursor, error) {
	want := f.Limit
	f.Limit = want + 1
	var shown []lifecycle.Tender
	for round := 1; ; round++ {
		rows, err := s.store.List(ctx, f)
		if err != nil {
			return nil, nil, err
		}
		var restricted []uuid.UUID
		for _, t := range rows {
			if t.Restricted {
				restricted = append(restricted, t.ID)
			}
		}
		visible, err := s.access.VisibleRestricted(ctx, id, restricted)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range rows {
			if t.Restricted && !visible[t.ID] {
				continue
			}
			if len(shown) == want {
				last := shown[want-1]
				return shown, &lifecycle.Cursor{At: last.ReceivedAt, ID: last.ID}, nil
			}
			shown = append(shown, t)
		}
		if len(rows) < f.Limit {
			return shown, nil, nil
		}
		last := rows[len(rows)-1]
		if round == maxVisibleRounds {
			return shown, &lifecycle.Cursor{At: last.ReceivedAt, ID: last.ID}, nil
		}
		f.AfterReceivedAt, f.AfterID = &last.ReceivedAt, &last.ID
	}
}

func (s *Tenders) Edit(ctx context.Context, id identity.Identity, tenderID uuid.UUID, p lifecycle.Patch) (Detail, error) {
	if err := s.access.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return Detail{}, err
	}
	if err := p.Validate(); err != nil {
		return Detail{}, err
	}
	loaded, err := s.load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Detail{}, err
	}
	if loaded.State.Closed() {
		return Detail{}, errcode.New(errcode.TenderClosed, "")
	}
	var client portlc.Client
	if p.ClientID.Set && !sameClient(loaded.ClientID, p.ClientID.Value) {
		if client, err = s.checkClient(ctx, id.TenantID, p.ClientID.Value); err != nil {
			return Detail{}, err
		}
	}
	var out lifecycle.Tender
	_, _, err = s.writes.Local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
		cur, err := s.lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if cur.State.Closed() {
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		p := p // A deadlock re-runs this function, which must fill from the request as it came.
		p.TakeClientDetails(cur, client.Sector, client.Region)
		t, err := s.store.UpdateMetadata(ctx, id.TenantID, tenderID, p)
		if err != nil {
			return idempotency.Result{}, versioned(err, cur.RecordVersion)
		}
		changed := p.Changed()
		seq, err := s.appendFact(ctx, id, t.ID, lifecycle.EntryTenderUpdated, lifecycle.UpdatedFacts(t, changed))
		if err != nil {
			return idempotency.Result{}, err
		}
		if slices.ContainsFunc(changed, func(f string) bool { return slices.Contains(reportingFields, f) }) {
			if err := s.enqueue(ctx, t, lifecycle.EventDetailsChanged, lifecycle.DetailsEvent(t, seq)); err != nil {
				return idempotency.Result{}, err
			}
		}
		out = t
		return idempotency.Result{}, nil
	})
	if err != nil {
		return Detail{}, err
	}
	return s.detail(ctx, id, out)
}

// sameClient reports whether a patch names the client the Tender already has, which is not checked again.
func sameClient(current, patched *uuid.UUID) bool {
	if current == nil || patched == nil {
		return current == nil && patched == nil
	}
	return *current == *patched
}

func (s *Tenders) SetBidCost(ctx context.Context, id identity.Identity, tenderID uuid.UUID, b lifecycle.BidCost) (Detail, error) {
	if err := s.access.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return Detail{}, err
	}
	if err := b.Validate(); err != nil {
		return Detail{}, err
	}
	if _, err := s.load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return Detail{}, err
	}
	var out lifecycle.Tender
	_, _, err := s.writes.Local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
		cur, err := s.lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if cur.State.Closed() {
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		// The currency rule reads the stored categories, so a stale caller is refused before it is judged on them.
		if cur.RecordVersion != b.RecordVersion {
			return idempotency.Result{}, versioned(lifecycle.ErrVersionConflict, cur.RecordVersion)
		}
		held, err := s.store.BidCostItems(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		tenant, err := s.store.ShareTenantBidCostCategories(ctx, id.TenantID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := b.CheckKeys(tenant, held); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.store.SetBidCostItems(ctx, id.TenantID, tenderID, b.Categories); err != nil {
			return idempotency.Result{}, err
		}
		items, err := s.store.BidCostItems(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		// A category the request leaves alone may still be set, so the currency is checked against the stored rows.
		if len(items) > 0 && b.Currency == nil {
			return idempotency.Result{}, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "currency", Message: "is required while a category is set"})
		}
		t, err := s.store.UpdateBidCost(ctx, id.TenantID, tenderID, b)
		if err != nil {
			return idempotency.Result{}, versioned(err, cur.RecordVersion)
		}
		if _, err := s.appendFact(ctx, id, t.ID, lifecycle.EntryTenderUpdated, lifecycle.UpdatedFacts(t, []string{"bid_cost"})); err != nil {
			return idempotency.Result{}, err
		}
		out = t
		return idempotency.Result{}, nil
	})
	if err != nil {
		return Detail{}, err
	}
	return s.detail(ctx, id, out)
}

func (s *Tenders) Accept(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, note *string) (Detail, bool, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return Detail{}, false, err
	}
	if _, err := s.load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return Detail{}, false, err
	}
	entryID := s.newID()
	var fields map[string]string
	if note != nil {
		fields = map[string]string{"note": *note}
	}
	text, err := write.EntryText(ctx, s.crypto, id, entryID, fields)
	if err != nil {
		return Detail{}, false, err
	}
	extract := s.extraction != nil && s.extraction.Allowed(ctx, id.TenantID)
	_, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		cur, err := s.lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if cur.State != lifecycle.StateReceived {
			return idempotency.Result{}, errcode.New(errcode.AcceptanceNotReceived, "")
		}
		t, err := s.store.Move(ctx, id.TenantID, tenderID, lifecycle.StateReceived, lifecycle.StateAssessing)
		if err != nil {
			return idempotency.Result{}, err
		}
		facts := lifecycle.MovedFacts(t.ID, lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.CauseAcceptance)
		if text != nil {
			facts["text_sha256"] = text.SHA256
		}
		e, err := s.evidence.Append(ctx, evidence.Draft{
			ID: entryID, TenantID: id.TenantID, ChainKey: t.ID, OccurredAt: s.now(), EntryType: lifecycle.EntryTenderMoved,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID, Text: text,
		})
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.enqueue(ctx, t, lifecycle.EventAccepted, lifecycle.LifecycleEvent(t, e.Seq, nil)); err != nil {
			return idempotency.Result{}, err
		}
		if extract {
			if err := s.extraction.Ask(ctx, id.TenantID, t.ID); err != nil {
				return idempotency.Result{}, err
			}
		}
		return idempotency.Result{Status: 200, Type: resultTender, ID: t.ID}, nil
	})
	if err != nil {
		return Detail{}, false, err
	}
	if !replayed {
		s.metrics.TenderMoved(string(lifecycle.StateAssessing))
	}
	d, err := s.Get(ctx, id, tenderID)
	return d, replayed, err
}

func (s *Tenders) load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	if err := s.access.Prepare(ctx, id); err != nil {
		return lifecycle.Tender{}, err
	}
	t, err := s.store.Get(ctx, id.TenantID, tenderID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return lifecycle.Tender{}, notFound()
	}
	if err != nil {
		return lifecycle.Tender{}, err
	}
	if err := s.access.Standing(ctx, id, t, need, strong); err != nil {
		return lifecycle.Tender{}, err
	}
	return t, nil
}

func (s *Tenders) lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.store.GetForUpdate(ctx, tenantID, tenderID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return lifecycle.Tender{}, notFound()
	}
	return t, err
}

func (s *Tenders) detail(ctx context.Context, id identity.Identity, t lifecycle.Tender) (Detail, error) {
	if t.ClientID != nil && t.ClientName == nil {
		c, err := s.store.Client(ctx, t.TenantID, *t.ClientID)
		switch {
		case err == nil:
			t.ClientName = &c.Name
		case !errors.Is(err, lifecycle.ErrNotFound):
			return Detail{}, err
		}
	}
	live, err := s.store.LiveStages(ctx, t.TenantID, []uuid.UUID{t.ID})
	if err != nil {
		return Detail{}, err
	}
	items, err := s.store.BidCostItems(ctx, t.TenantID, t.ID)
	if err != nil {
		return Detail{}, err
	}
	if items == nil {
		items = []lifecycle.BidCostItem{}
	}
	tenant, err := s.store.TenantBidCostCategories(ctx, t.TenantID)
	if err != nil {
		return Detail{}, err
	}
	mail, err := s.mailLinksFor(ctx, id, t)
	if err != nil {
		return Detail{}, err
	}
	return Detail{
		Tender: t, LiveStages: live[t.ID], BidCostItems: items, BidCostCategories: lifecycle.BidCostCategoryViews(tenant, items), MailLinks: mail,
	}, nil
}

func (s *Tenders) checkClient(ctx context.Context, tenantID uuid.UUID, clientID *uuid.UUID) (portlc.Client, error) {
	if clientID == nil {
		return portlc.Client{}, nil
	}
	c, err := s.store.Client(ctx, tenantID, *clientID)
	switch {
	case errors.Is(err, lifecycle.ErrNotFound):
		return portlc.Client{}, errcode.New(errcode.ClientReferenceInvalid, "")
	case err != nil:
		return portlc.Client{}, err
	case c.Archived:
		return portlc.Client{}, errcode.New(errcode.ClientArchived, "")
	}
	return c, nil
}

func (s *Tenders) checkReissued(ctx context.Context, id identity.Identity, tenderID *uuid.UUID) error {
	if tenderID == nil {
		return nil
	}
	_, err := s.load(ctx, id, *tenderID, access.LevelView, false)
	if e, ok := errcode.As(err); ok && (e.Code == errcode.TenderNotFound || e.Code == errcode.GrantLevelInsufficient) {
		return errcode.New(errcode.ReissuedTenderNotFound, "")
	}
	return err
}

func (s *Tenders) appendFact(ctx context.Context, id identity.Identity, tenderID uuid.UUID, entryType string, facts map[string]any) (int64, error) {
	e, err := s.evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: entryType,
		Actor: actorOf(id), Payload: facts, TraceID: id.RequestID,
	})
	return e.Seq, err
}

func actorOf(id identity.Identity) evidence.Actor {
	if id.System {
		return evidence.JobActor(id.RequestID)
	}
	return evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
}

func (s *Tenders) enqueue(ctx context.Context, t lifecycle.Tender, eventType string, payload map[string]any) error {
	return s.outbox.Enqueue(ctx, port.Event{
		Type: eventType, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: payload,
	})
}

// versioned carries the current version on a lost lock (§10.1 rule 2).
func versioned(err error, current int64) error {
	if errors.Is(err, lifecycle.ErrVersionConflict) {
		return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current)
	}
	return err
}
