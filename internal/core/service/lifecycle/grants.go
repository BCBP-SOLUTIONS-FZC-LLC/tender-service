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
	lease    time.Duration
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
	// Lease is the request deadline, the lease of a key row whose request calls a peer (§10.3 rule 5).
	Lease time.Duration
}

func NewGrants(d GrantDeps) *Grants {
	return &Grants{lease: d.Lease,
		store: d.Store, acl: d.ACL, engine: d.Engine, writes: d.Writes, tx: d.Tx, evidence: d.Evidence, outbox: d.Outbox,
		cache: d.Cache, crypto: d.Crypto, log: d.Log, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) },
	}
}

func (s *Grants) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, limit, offset int) (GrantPage, error) {
	t, err := s.restricted(ctx, id, tenderID, false)
	if err != nil || !t.Restricted {
		return GrantPage{}, err
	}
	items, more, err := s.acl.Grants(ctx, id, tenderID, limit, offset)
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
	if done, err := s.replayed(ctx, id, key); done || err != nil {
		if err != nil {
			return lifecycle.AccessGrant{}, false, err
		}
		s.cache.Delete(ctx, DashboardKey(id.TenantID, g.UserID))
		minted, err := s.find(ctx, id, tenderID, g.UserID)
		return minted, true, err
	}
	if _, err := s.restricted(ctx, id, tenderID, true); err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	entryID := s.newID()
	var fields map[string]string
	if g.Reason != nil {
		fields = map[string]string{"reason": *g.Reason}
	}
	text, err := write.EntryText(ctx, s.crypto, id, entryID, fields)
	if err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	protected, err := s.sealRequest(ctx, id, requestOf(kindGrant, tenderID, id, g))
	if err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	var minted lifecycle.AccessGrant
	_, replayed, err := s.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   s.lease,
		Pending: &write.Pending{Type: resultGrant, ID: g.UserID, Protected: protected},
		Claimed: func(ctx context.Context) error {
			if err := lockTender(ctx, s.store, id.TenantID, tenderID); err != nil {
				return err
			}
			return s.appendGrantRequested(ctx, id, entryID, tenderID, g, text)
		},
		Call: func(ctx context.Context, _ bool) error {
			var err error
			minted, err = s.mint(ctx, id, tenderID, g)
			return err
		},
		// A key left by a refusal would be read by the stale-lease sweep, which finishes a grant the peer holds (§8.6).
		ReleaseCall: write.Refused,
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if err := lockTender(ctx, s.store, id.TenantID, tenderID); err != nil {
				return idempotency.Result{}, err
			}
			return idempotency.Result{Status: 201, Type: resultGrant, ID: g.UserID}, s.enqueueGranted(ctx, id, tenderID, minted)
		},
	})
	if err != nil {
		return lifecycle.AccessGrant{}, false, err
	}
	s.cache.Delete(ctx, DashboardKey(id.TenantID, g.UserID))
	if replayed {
		minted, err = s.find(ctx, id, tenderID, g.UserID)
	}
	return minted, replayed, err
}

// Revoke removes a grant and, in the same transaction as its entry, announces
// each open step its holder can no longer open (§7.1.29 steps 8 and 9). The
// steps are read before the revoke, so a failed read changes nothing.
func (s *Grants) Revoke(ctx context.Context, id identity.Identity, key *write.Key, tenderID, userID uuid.UUID) (bool, error) {
	if done, err := s.replayed(ctx, id, key); done || err != nil {
		return done, err
	}
	if _, err := s.restricted(ctx, id, tenderID, true); err != nil {
		return false, err
	}
	steps, err := s.engine.OpenSteps(ctx, id, nil, &userID)
	if err != nil {
		return false, stepFailure(err)
	}
	protected, err := s.sealRequest(ctx, id, grantRequest{Kind: kindRevoke, TenderID: tenderID, UserID: userID, Actor: newActor(id)})
	if err != nil {
		return false, err
	}
	_, replayed, err := s.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   s.lease,
		Pending: &write.Pending{Type: resultRevoke, ID: userID, Protected: protected},
		Call:    func(ctx context.Context, repeat bool) error { return s.revoke(ctx, id, tenderID, userID, repeat) },
		// The sweep reads an absent grant behind a key as a revoke that took effect (§8.6).
		ReleaseCall: func(err error) bool {
			var unsent nothingSent
			return errors.As(err, &unsent) || write.Refused(err)
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			return s.revoked(ctx, id, tenderID, userID, steps)
		},
	})
	if err != nil || replayed {
		return replayed, err
	}
	setSecurityEpoch(ctx, s.cache, s.now(), id.TenantID, tenderID)
	s.cache.Delete(ctx, DashboardKey(id.TenantID, userID))
	return false, nil
}

// revoked is the second transaction of a revoke: the entry, the events for the holder's open steps and the revoke event
// (§7.1.29 steps 8 and 9).
func (s *Grants) revoked(ctx context.Context, id identity.Identity, tenderID, userID uuid.UUID, steps []portlc.Step) (idempotency.Result, error) {
	if err := lockTender(ctx, s.store, id.TenantID, tenderID); err != nil {
		return idempotency.Result{}, err
	}
	if _, err := s.append(ctx, id, s.newID(), tenderID, lifecycle.EntryGrantRevoked,
		map[string]any{"tender_id": tenderID, "user_id": userID}, nil); err != nil {
		return idempotency.Result{}, err
	}
	events, err := grantRequiredEvents(ctx, s.store, id.TenantID, tenderID, steps, map[uuid.UUID]bool{userID: true}, "grant_revoked")
	if err != nil {
		return idempotency.Result{}, err
	}
	events = append(events, port.Event{
		Type: lifecycle.EventAccessRevoked, TenantID: id.TenantID, OrderingKey: tenderID, Subject: tenderID.String(),
		Payload: map[string]any{"tender_id": tenderID, "user_id": userID, "revoked_by": id.UserID},
	})
	return idempotency.Result{Status: 204, Type: resultRevoke, ID: userID}, s.outbox.Enqueue(ctx, events...)
}

// mint calls the grant route. A duplicate of the same level is the grant
// already minted by an earlier attempt (§16.3).
func (s *Grants) mint(ctx context.Context, id identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	minted, err := s.acl.Grant(ctx, id, tenderID, g)
	if !errors.Is(err, lifecycle.ErrGrantExists) {
		return minted, err
	}
	held, err := s.find(ctx, id, tenderID, g.UserID)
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
		held, err := s.find(ctx, id, tenderID, userID)
		if (repeat || attempt > 0) && notFoundGrant(err) {
			return nil
		}
		if err != nil {
			if !repeat && attempt == 0 {
				return nothingSent{err}
			}
			return err
		}
		err = s.acl.Revoke(ctx, id, tenderID, userID, held.RecordVersion)
		if !errors.Is(err, lifecycle.ErrGrantChanged) {
			return err
		}
	}
	return errcode.New(errcode.TenderACLUnavailable, "the grant kept changing")
}

// nothingSent marks a failure that came before the revoke call of a first attempt.
type nothingSent struct{ error }

func (e nothingSent) Unwrap() error { return e.error }

func notFoundGrant(err error) bool {
	e, ok := errcode.As(err)
	return ok && e.Code == errcode.GrantNotFound
}

// find looks the person's grant up in the grant list, read as the acting person whose grant or revoke it serves (§16.3).
func (s *Grants) find(ctx context.Context, caller identity.Identity, tenderID, userID uuid.UUID) (lifecycle.AccessGrant, error) {
	for offset := 0; ; offset += grantPage {
		items, more, err := s.acl.Grants(ctx, caller, tenderID, grantPage, offset)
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

// grantRequiredEvents builds TenderGrantRequired for each open step of the
// Tender held by one of the users without a grant.
func grantRequiredEvents(ctx context.Context, store portlc.Store, tenantID, tenderID uuid.UUID, steps []portlc.Step,
	without map[uuid.UUID]bool, reason string,
) ([]port.Event, error) {
	instances := make([]uuid.UUID, 0, len(steps))
	for _, st := range steps {
		instances = append(instances, st.InstanceID)
	}
	stages, err := store.StagesOfInstances(ctx, tenantID, instances)
	if err != nil {
		return nil, err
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
					Type: lifecycle.EventGrantRequired, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
					Payload: map[string]any{"tender_id": tenderID, "stage_id": stage.ID, "step_id": st.ID, "user_id": holder, "reason": reason},
				})
			}
		}
	}
	return events, nil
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
		Type: lifecycle.EventAccessGranted, TenantID: id.TenantID, OrderingKey: tenderID, Subject: tenderID.String(), Payload: p,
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
// replayed reports a completed key before the route's state checks and before any peer call, so a repeat of a finished
// request does not depend on the Tender's state or on the engine or encryption being up (§10.3 rule 8).
func (s *Grants) replayed(ctx context.Context, id identity.Identity, key *write.Key) (bool, error) {
	if err := requireAdmin(id); err != nil {
		return false, err
	}
	_, done, err := s.writes.Replay(ctx, id.TenantID, key)
	return done, err
}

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
