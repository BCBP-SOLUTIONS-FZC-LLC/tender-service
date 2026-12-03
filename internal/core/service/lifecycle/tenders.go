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
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// Result type of a Tender in an Idempotency-Key row.
const resultTender = "tender"

// reportingFields are the edits that enqueue TenderDetailsChanged (§7.1.0 Reporting details).
var reportingFields = []string{"client_id", "sector", "region", "estimated_value", "bd_owner_user_id"}

// Detail is a Tender with what its detail shows: the client name and the live Stages.
type Detail struct {
	lifecycle.Tender
	LiveStages []lifecycle.LiveStage
}

// Headline is the displayed status (§2.1.3).
func (d Detail) Headline() string { return lifecycle.Headline(d.State, d.LiveStages) }

// Cursor is the keyset position after the last row of a page.
type Cursor struct {
	ReceivedAt time.Time
	ID         uuid.UUID
}

// Page is one page of the Tender list. Next is nil on the last page.
type Page struct {
	Items []Detail
	Next  *Cursor
}

// Tenders holds the Tender record use cases (§7.1.1 to §7.1.3, §7.1.5).
type Tenders struct {
	access   *Access
	store    portlc.Store
	evidence port.EvidenceLog
	outbox   port.Outbox
	writes   *write.Runner
	now      func() time.Time
	newID    func() uuid.UUID
}

// NewTenders returns the use cases.
func NewTenders(a *Access, store portlc.Store, log port.EvidenceLog, out port.Outbox, writes *write.Runner) *Tenders {
	return &Tenders{access: a, store: store, evidence: log, outbox: out, writes: writes, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// Create records a Tender by hand (§7.1.1). A replayed key re-reads the Tender
// through the normal read path (§10.3 rule 8).
func (s *Tenders) Create(ctx context.Context, id identity.Identity, key *write.Key, in lifecycle.NewTender) (Detail, bool, error) {
	if err := s.access.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return Detail{}, false, err
	}
	if err := in.Validate(); err != nil {
		return Detail{}, false, err
	}
	if err := s.checkClient(ctx, id.TenantID, in.ClientID); err != nil {
		return Detail{}, false, err
	}
	if err := s.checkReissued(ctx, id, in.ReissuesTenderID); err != nil {
		return Detail{}, false, err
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
		})
		if err := s.enqueue(ctx, t, "TenderReceived", ev); err != nil {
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

// Get reads a Tender the caller has standing on (§5.2.1.1.3).
func (s *Tenders) Get(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (Detail, error) {
	t, err := s.load(ctx, id, tenderID, access.LevelView, false)
	if err != nil {
		return Detail{}, err
	}
	return s.detail(ctx, t)
}

// List reads one page of the Tender list (§5.2.1.1.1). Ordinary Tenders are
// filtered by standing in the query; restricted ones by the batch grant check.
func (s *Tenders) List(ctx context.Context, id identity.Identity, f portlc.ListFilter) (Page, error) {
	broad, err := s.access.broad(ctx, id)
	if err != nil {
		return Page{}, err
	}
	f.TenantID, f.BroadStanding = id.TenantID, broad
	for dep := range id.Departments {
		f.CallerDepartment = append(f.CallerDepartment, dep)
	}
	want := f.Limit
	f.Limit = want + 1
	rows, err := s.store.List(ctx, f)
	if err != nil {
		return Page{}, err
	}
	var page Page
	if len(rows) > want {
		rows = rows[:want]
		last := rows[len(rows)-1]
		page.Next = &Cursor{ReceivedAt: last.ReceivedAt, ID: last.ID}
	}
	var restricted []uuid.UUID
	for _, t := range rows {
		if t.Restricted {
			restricted = append(restricted, t.ID)
		}
	}
	visible, err := s.access.VisibleRestricted(ctx, id, restricted)
	if err != nil {
		return Page{}, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, t := range rows {
		ids = append(ids, t.ID)
	}
	live, err := s.store.LiveStages(ctx, id.TenantID, ids)
	if err != nil {
		return Page{}, err
	}
	for _, t := range rows {
		if t.Restricted && !visible[t.ID] {
			continue
		}
		page.Items = append(page.Items, Detail{Tender: t, LiveStages: live[t.ID]})
	}
	return page, nil
}

// Edit applies a Tender edit (§7.1.2).
func (s *Tenders) Edit(ctx context.Context, id identity.Identity, tenderID uuid.UUID, p lifecycle.Patch) (Detail, error) {
	if err := s.access.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return Detail{}, err
	}
	if err := p.Validate(); err != nil {
		return Detail{}, err
	}
	if _, err := s.load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return Detail{}, err
	}
	if p.ClientID.Set {
		if err := s.checkClient(ctx, id.TenantID, p.ClientID.Value); err != nil {
			return Detail{}, err
		}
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
		t, err := s.store.UpdateMetadata(ctx, id.TenantID, tenderID, p)
		if err != nil {
			return idempotency.Result{}, versioned(err)
		}
		changed := p.Changed()
		seq, err := s.appendFact(ctx, id, t.ID, lifecycle.EntryTenderUpdated, lifecycle.UpdatedFacts(t, changed))
		if err != nil {
			return idempotency.Result{}, err
		}
		if slices.ContainsFunc(changed, func(f string) bool { return slices.Contains(reportingFields, f) }) {
			if err := s.enqueue(ctx, t, "TenderDetailsChanged", lifecycle.DetailsEvent(t, seq)); err != nil {
				return idempotency.Result{}, err
			}
		}
		out = t
		return idempotency.Result{}, nil
	})
	if err != nil {
		return Detail{}, err
	}
	return s.detail(ctx, out)
}

// SetBidCost sets or clears the effort and cost spent on the bid (§7.1.3).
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
		if _, err := s.lock(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		t, err := s.store.UpdateBidCost(ctx, id.TenantID, tenderID, b)
		if err != nil {
			return idempotency.Result{}, versioned(err)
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
	return s.detail(ctx, out)
}

// Accept moves a Received enquiry to Assessing (§7.1.5).
func (s *Tenders) Accept(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID) (Detail, bool, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return Detail{}, false, err
	}
	if _, err := s.load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return Detail{}, false, err
	}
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
		seq, err := s.appendFact(ctx, id, t.ID, lifecycle.EntryTenderMoved, facts)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.enqueue(ctx, t, "TenderAccepted", lifecycle.LifecycleEvent(t, seq, nil)); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 200, Type: resultTender, ID: t.ID}, nil
	})
	if err != nil {
		return Detail{}, false, err
	}
	d, err := s.Get(ctx, id, tenderID)
	return d, replayed, err
}

// load reads the Tender and checks the caller's standing at need.
func (s *Tenders) load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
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

// lock locks the Tender row before any other row (§7.1.0 step 5).
func (s *Tenders) lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.store.GetForUpdate(ctx, tenantID, tenderID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return lifecycle.Tender{}, notFound()
	}
	return t, err
}

func (s *Tenders) detail(ctx context.Context, t lifecycle.Tender) (Detail, error) {
	if t.ClientID != nil && t.ClientName == nil {
		c, err := s.store.Client(ctx, t.TenantID, *t.ClientID)
		if err == nil {
			t.ClientName = &c.Name
		}
	}
	live, err := s.store.LiveStages(ctx, t.TenantID, []uuid.UUID{t.ID})
	if err != nil {
		return Detail{}, err
	}
	return Detail{Tender: t, LiveStages: live[t.ID]}, nil
}

func (s *Tenders) checkClient(ctx context.Context, tenantID uuid.UUID, clientID *uuid.UUID) error {
	if clientID == nil {
		return nil
	}
	c, err := s.store.Client(ctx, tenantID, *clientID)
	switch {
	case errors.Is(err, lifecycle.ErrNotFound):
		return errcode.New(errcode.ClientReferenceInvalid, "")
	case err != nil:
		return err
	case c.Archived:
		return errcode.New(errcode.ClientArchived, "")
	}
	return nil
}

// checkReissued requires that the reissued Tender exists and that the caller
// has standing on it (§7.1.1 step 4).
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
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	return e.Seq, err
}

func (s *Tenders) enqueue(ctx context.Context, t lifecycle.Tender, eventType string, payload map[string]any) error {
	return s.outbox.Enqueue(ctx, port.Event{
		Type: eventType, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: payload,
	})
}

func versioned(err error) error {
	if errors.Is(err, lifecycle.ErrVersionConflict) {
		return errcode.New(errcode.OptimisticLockConflict, "")
	}
	return err
}
