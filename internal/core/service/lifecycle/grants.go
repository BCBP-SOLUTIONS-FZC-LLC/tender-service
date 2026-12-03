package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultGrant  = "access_grant"
	resultRevoke = "access_revoke"
	grantLease   = 30 * time.Second
	grantPage    = 500
)

type GrantPage struct {
	Items      []lifecycle.AccessGrant
	NextOffset *int
}

// Grants lists, mints and revokes access grants on a restricted Tender (§7.1.29).
type Grants struct {
	store    portlc.Store
	acl      portlc.GrantAdmin
	engine   portlc.WorkflowEngine
	writes   *write.Runner
	tx       port.Transactor
	evidence port.EvidenceLog
	outbox   port.Outbox
	cache    port.Cache
	crypto   port.Encrypter
	log      port.Logger
	now      func() time.Time
	newID    func() uuid.UUID
}

type GrantDeps struct {
	Store    portlc.Store
	ACL      portlc.GrantAdmin
	Engine   portlc.WorkflowEngine
	Writes   *write.Runner
	Tx       port.Transactor
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Cache    port.Cache
	Crypto   port.Encrypter
	Log      port.Logger
}

func NewGrants(d GrantDeps) *Grants {
	return &Grants{
		store: d.Store, acl: d.ACL, engine: d.Engine, writes: d.Writes, tx: d.Tx, evidence: d.Evidence, outbox: d.Outbox,
		cache: d.Cache, crypto: d.Crypto, log: d.Log, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) },
	}
}

func (s *Grants) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, limit, offset int) (GrantPage, error) {
	t, err := s.restricted(ctx, id, tenderID, false)
	if err != nil || !t.Restricted {
		return GrantPage{}, err
	}
	items, more, err := s.acl.Grants(ctx, id.TenantID, tenderID, limit, offset)
	if err != nil {
		return GrantPage{}, err
	}
	page := GrantPage{Items: items}
	if more {
		next := offset + len(items)
		page.NextOffset = &next
	}
	return page, nil
}

// Grant mints a grant (§7.1.29 steps 4 to 7).
func (s *Grants) Grant(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, bool, error) {
	if _, err := s.restricted(ctx, id, tenderID, true); err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	entryID := s.newID()
	var fields map[string]string
	if g.Reason != nil {
		fields = map[string]string{"reason": *g.Reason}
	}
	text, err := encryptText(ctx, s.crypto, id, entryID, fields)
	if err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	var minted lifecycle.AccessGrant
	_, replayed, err := s.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: grantLease,
		Claimed: func(ctx context.Context) error {
			return s.appendGrantRequested(ctx, id, entryID, tenderID, g, text)
		},
		Call: func(ctx context.Context, _ bool) error {
			var err error
			minted, err = s.mint(ctx, id, tenderID, g)
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			return idempotency.Result{Status: 201, Type: resultGrant, ID: g.UserID}, s.enqueueGranted(ctx, id, tenderID, minted)
		},
	})
	if err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	s.cache.Delete(ctx, dashboardKey(id.TenantID, g.UserID))
	if replayed {
		minted, err = s.find(ctx, id.TenantID, tenderID, g.UserID)
	}
	return minted, replayed, err
}

// Revoke removes a grant, then announces each open step its holder can no
// longer open (§7.1.29 steps 8 and 9).
func (s *Grants) Revoke(ctx context.Context, id identity.Identity, key *write.Key, tenderID, userID uuid.UUID) (bool, error) {
	if _, err := s.restricted(ctx, id, tenderID, true); err != nil {
		return false, err
	}
	_, replayed, err := s.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: grantLease,
		Call:  func(ctx context.Context, repeat bool) error { return s.revoke(ctx, id, tenderID, userID, repeat) },
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if _, err := s.append(ctx, id, s.newID(), tenderID, lifecycle.EntryGrantRevoked,
				map[string]any{"tender_id": tenderID, "user_id": userID}, nil); err != nil {
				return idempotency.Result{}, err
			}
			err := s.outbox.Enqueue(ctx, port.Event{
				Type: "TenderAccessRevoked", TenantID: id.TenantID, OrderingKey: tenderID, Subject: tenderID.String(),
				Payload: map[string]any{"tender_id": tenderID, "user_id": userID, "revoked_by": id.UserID},
			})
			return idempotency.Result{Status: 204, Type: resultRevoke, ID: userID}, err
		},
	})
	if err != nil || replayed {
		return replayed, err
	}
	setSecurityEpoch(ctx, s.cache, s.now(), id.TenantID, tenderID)
	s.cache.Delete(ctx, dashboardKey(id.TenantID, userID))
	if err := s.grantRequired(ctx, id, tenderID, userID, "grant_revoked"); err != nil {
		s.log.Warn("grant required not announced", map[string]any{"tender_id": tenderID.String(), "error": err.Error()})
	}
	return false, nil
}

// mint calls the grant route. A duplicate of the same level is the grant
// already minted by an earlier attempt (§16.3).
func (s *Grants) mint(ctx context.Context, id identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	minted, err := s.acl.Grant(ctx, id, tenderID, g)
	if !errors.Is(err, lifecycle.ErrGrantExists) {
		return minted, err
	}
	held, err := s.find(ctx, id.TenantID, tenderID, g.UserID)
	if err != nil {
		return held, err
	}
	if held.Level != g.Level {
		return held, errcode.New(errcode.GrantDuplicate, "")
	}
	return held, nil
}

// revoke removes the grant. A grant gone after a version conflict, or on a
// repeat after a takeover, was revoked by the other writer or the earlier attempt.
func (s *Grants) revoke(ctx context.Context, id identity.Identity, tenderID, userID uuid.UUID, repeat bool) error {
	for attempt := range 2 {
		held, err := s.find(ctx, id.TenantID, tenderID, userID)
		if (repeat || attempt > 0) && notFoundGrant(err) {
			return nil
		}
		if err != nil {
			return err
		}
		err = s.acl.Revoke(ctx, id, tenderID, userID, held.RecordVersion)
		if !errors.Is(err, lifecycle.ErrGrantChanged) {
			return err
		}
	}
	return errcode.New(errcode.TenderAclUnavailable, "the grant kept changing")
}

func notFoundGrant(err error) bool {
	e, ok := errcode.As(err)
	return ok && e.Code == errcode.GrantNotFound
}

func (s *Grants) find(ctx context.Context, tenantID, tenderID, userID uuid.UUID) (lifecycle.AccessGrant, error) {
	for offset := 0; ; offset += grantPage {
		items, more, err := s.acl.Grants(ctx, tenantID, tenderID, grantPage, offset)
		if err != nil {
			return lifecycle.AccessGrant{}, err
		}
		for _, g := range items {
			if g.UserID == userID {
				return g, nil
			}
		}
		if !more {
			return lifecycle.AccessGrant{}, errcode.New(errcode.GrantNotFound, "")
		}
	}
}

// grantRequired publishes TenderGrantRequired for each open step of the Tender
// that the user holds.
func (s *Grants) grantRequired(ctx context.Context, id identity.Identity, tenderID, userID uuid.UUID, reason string) error {
	steps, err := s.engine.OpenSteps(ctx, id, nil, &userID)
	if err != nil {
		return err
	}
	return announceGrantRequired(ctx, s.tx, s.store, s.outbox, id.TenantID, tenderID, steps, map[uuid.UUID]bool{userID: true}, reason)
}

func announceGrantRequired(ctx context.Context, tx port.Transactor, store portlc.Store, out port.Outbox, tenantID, tenderID uuid.UUID,
	steps []portlc.Step, without map[uuid.UUID]bool, reason string,
) error {
	instances := make([]uuid.UUID, 0, len(steps))
	for _, st := range steps {
		instances = append(instances, st.InstanceID)
	}
	stages, err := store.StagesOfInstances(ctx, tenantID, instances)
	if err != nil {
		return err
	}
	var events []port.Event
	for _, st := range steps {
		stage, ok := stages[st.InstanceID]
		if !ok || stage.TenderID != tenderID {
			continue
		}
		for _, holder := range st.Holders {
			if without[holder] {
				events = append(events, port.Event{
					Type: "TenderGrantRequired", TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
					Payload: map[string]any{"tender_id": tenderID, "stage_id": stage.ID, "step_id": st.ID, "user_id": holder, "reason": reason},
				})
			}
		}
	}
	if len(events) == 0 {
		return nil
	}
	return tx.RunInTx(ctx, func(ctx context.Context) error { return out.Enqueue(ctx, events...) })
}

func (s *Grants) appendGrantRequested(ctx context.Context, id identity.Identity, entryID, tenderID uuid.UUID,
	g lifecycle.AccessGrant, text *evidence.Text,
) error {
	facts := map[string]any{"tender_id": tenderID, "user_id": g.UserID, "access_level": g.Level.String()}
	if g.ExpiresAt != nil {
		facts["expires_at"] = g.ExpiresAt.UTC().Format(evidence.OccurredAtLayout)
	}
	_, err := s.append(ctx, id, entryID, tenderID, lifecycle.EntryGrantRequested, facts, text)
	return err
}

func (s *Grants) enqueueGranted(ctx context.Context, id identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) error {
	p := map[string]any{"tender_id": tenderID, "user_id": g.UserID, "access_level": g.Level.String(), "granted_by": id.UserID}
	if g.ExpiresAt != nil {
		p["expires_at"] = g.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return s.outbox.Enqueue(ctx, port.Event{
		Type: "TenderAccessGranted", TenantID: id.TenantID, OrderingKey: tenderID, Subject: tenderID.String(), Payload: p,
	})
}

func (s *Grants) append(ctx context.Context, id identity.Identity, entryID, tenderID uuid.UUID, entryType string,
	facts map[string]any, text *evidence.Text,
) (evidence.Entry, error) {
	if text != nil {
		facts["text_sha256"] = text.SHA256
	}
	return s.evidence.Append(ctx, evidence.Draft{
		ID: entryID, TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: entryType,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID, Text: text,
	})
}

// restricted reads the Tender for an administrator. A write needs it to be
// restricted (§7.1.29 step 2).
func (s *Grants) restricted(ctx context.Context, id identity.Identity, tenderID uuid.UUID, write bool) (lifecycle.Tender, error) {
	if err := requireAdmin(id); err != nil {
		return lifecycle.Tender{}, err
	}
	t, err := s.store.Get(ctx, id.TenantID, tenderID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return t, notFound()
	}
	if err == nil && write && !t.Restricted {
		return t, errcode.New(errcode.TenderNotRestricted, "")
	}
	return t, err
}
