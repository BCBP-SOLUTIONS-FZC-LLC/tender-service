package lifecycle

import (
	"context"
	"sync"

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

// mintParallel bounds the grant calls after a restriction (§7.1.27 step 9).
const mintParallel = 5

// RestrictedHook runs another module's effects of a restriction in the
// restricting transaction: the commercial module's outcome record (§7.1.27 step 5).
type RestrictedHook interface {
	OnTenderRestricted(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) error
}

type Holder struct {
	StepID   uuid.UUID
	StageID  uuid.UUID
	NodeKey  string
	UserID   uuid.UUID
	HasGrant bool
}

type RestrictionState struct {
	Restricted bool
	Shared     []lifecycle.Department
	Holders    []Holder
	Complete   bool
}

type GrantOutcome struct {
	UserID    uuid.UUID
	Granted   bool
	ErrorCode string
}

type RestrictionResult struct {
	Tender              Detail
	Grants              []GrantOutcome
	HoldersWithoutGrant []uuid.UUID
	// OpenStepHoldersComplete is false when the engine read was partial; holders of a Stage whose read failed get no
	// TenderGrantRequired from the call.
	OpenStepHoldersComplete bool
}

// Restriction reads and applies the restriction of a Tender (§7.1.27).
type Restriction struct {
	tenders *Tenders
	grants  *Grants
	sharing *Sharing
	access  *Access
	keys    port.IdempotencyStore
	hooks   []RestrictedHook
}

func NewRestriction(t *Tenders, g *Grants, s *Sharing, a *Access, keys port.IdempotencyStore, hooks ...RestrictedHook) *Restriction {
	return &Restriction{tenders: t, grants: g, sharing: s, access: a, keys: keys, hooks: hooks}
}

// WithHook adds a module's restriction effects after construction, for a module built after the restriction service.
func (r *Restriction) WithHook(h RestrictedHook) *Restriction {
	r.hooks = append(r.hooks, h)
	return r
}

func (r *Restriction) State(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (RestrictionState, error) {
	t, err := r.grants.restricted(ctx, id, tenderID, false)
	if err != nil {
		return RestrictionState{}, err
	}
	holders, complete, err := r.holders(ctx, id, t)
	if err != nil {
		return RestrictionState{}, err
	}
	deps, err := r.sharing.list(ctx, t)
	if err != nil {
		return RestrictionState{}, err
	}
	shared := []lifecycle.Department{}
	for _, d := range deps.Items {
		if d.Relation == lifecycle.RelationShared {
			shared = append(shared, d)
		}
	}
	return RestrictionState{Restricted: t.Restricted, Shared: shared, Holders: holders, Complete: complete}, nil
}

// Restrict marks the Tender restricted, then mints the retained grants and
// announces the holders left without one (§7.1.27 steps 2 to 13).
func (r *Restriction) Restrict(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID,
	retained []lifecycle.AccessGrant,
) (RestrictionResult, bool, error) {
	t, err := r.grants.restricted(ctx, id, tenderID, false)
	if err != nil {
		return RestrictionResult{}, false, err
	}
	if _, done, err := r.grants.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return RestrictionResult{}, false, err
		}
		return r.replay(ctx, id, t, retained)
	}
	steps, complete, err := r.openSteps(ctx, id, t)
	if err != nil {
		return RestrictionResult{}, false, err
	}
	texts := make([]*evidence.Text, len(retained))
	entryIDs := make([]uuid.UUID, len(retained))
	pending := make([]string, len(retained))
	for i, g := range retained {
		if pending[i], err = r.grants.sealRequest(ctx, id, requestOf(kindRetained, tenderID, id, g)); err != nil {
			return RestrictionResult{}, false, err
		}
		entryIDs[i] = r.grants.newID()
		if g.Reason != nil {
			if texts[i], err = write.EntryText(ctx, r.grants.crypto, id, entryIDs[i], map[string]string{"reason": *g.Reason}); err != nil {
				return RestrictionResult{}, false, err
			}
		}
	}
	var applied bool
	_, replayed, err := r.grants.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: r.grants.lease,
		Call:  func(context.Context, bool) error { return nil },
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			var err error
			applied, err = r.apply(ctx, id, key, tenderID, retained, entryIDs, texts, pending, steps)
			return idempotency.Result{Status: 200, Type: resultTender, ID: tenderID}, err
		},
	})
	if err != nil {
		return RestrictionResult{}, false, err
	}
	res := RestrictionResult{Grants: []GrantOutcome{}, OpenStepHoldersComplete: complete}
	if applied {
		res.Grants = r.mintAll(ctx, id, key, tenderID, retained)
		setSecurityEpoch(ctx, r.grants.cache, r.grants.now(), id.TenantID, tenderID)
	} else {
		res.Grants = r.outcomesFromList(ctx, id, tenderID, retained)
	}
	res.HoldersWithoutGrant = r.withoutGrant(steps, res.Grants)
	if applied {
		for _, st := range steps {
			for _, h := range st.Holders {
				r.grants.cache.Delete(ctx, DashboardKey(id.TenantID, h))
			}
		}
	}
	res.Tender, err = r.currentTender(ctx, id, tenderID)
	return res, replayed, err
}

// replay answers a completed key from the stored outcome of the first call: no seal, and the open steps are read
// only to name the holders without a grant, so a failed read leaves them empty (§10.3 rule 8).
func (r *Restriction) replay(ctx context.Context, id identity.Identity, t lifecycle.Tender, retained []lifecycle.AccessGrant,
) (RestrictionResult, bool, error) {
	steps, complete, err := r.openSteps(ctx, id, t)
	if err != nil {
		steps, complete = nil, false
	}
	res := RestrictionResult{Grants: r.outcomesFromList(ctx, id, t.ID, retained), OpenStepHoldersComplete: complete}
	res.HoldersWithoutGrant = r.withoutGrant(steps, res.Grants)
	res.Tender, err = r.currentTender(ctx, id, t.ID)
	return res, true, err
}

func (r *Restriction) currentTender(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (Detail, error) {
	after, err := r.tenders.store.Get(ctx, id.TenantID, tenderID)
	if err != nil {
		return Detail{}, err
	}
	return r.tenders.detail(ctx, id, after)
}

// apply is the restricting transaction (§7.1.27 steps 4 to 8). A Tender
// already restricted matches no row and mints no grant.
func (r *Restriction) apply(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID,
	retained []lifecycle.AccessGrant, entryIDs []uuid.UUID, texts []*evidence.Text, pending []string, steps []portlc.Step,
) (bool, error) {
	g := r.grants
	before, err := r.tenders.lock(ctx, id.TenantID, tenderID)
	if err != nil {
		return false, err
	}
	after, changed, err := g.store.Restrict(ctx, id.TenantID, tenderID)
	if err != nil || !changed {
		return false, err
	}
	e, err := g.append(ctx, id, g.newID(), tenderID, lifecycle.EntryRestricted,
		map[string]any{"tender_id": tenderID, "departments_version": after.DepartmentsVersion, "retained_count": len(retained)}, nil)
	if err != nil {
		return false, err
	}
	for _, dep := range before.SharedDepartmentIDs {
		if _, err := g.append(ctx, id, g.newID(), tenderID, lifecycle.EntryUnshared,
			map[string]any{"tender_id": tenderID, "department_id": dep, "departments_version": after.DepartmentsVersion}, nil); err != nil {
			return false, err
		}
	}
	lease := g.now().Add(g.lease)
	for i, grant := range retained {
		if err := g.appendGrantRequested(ctx, id, entryIDs[i], tenderID, grant, texts[i]); err != nil {
			return false, err
		}
		row := grantKey(key, grant.UserID)
		if _, err := r.keys.Claim(ctx, id.TenantID, row, key.Fingerprint, &lease); err != nil {
			return false, err
		}
		if err := r.keys.SetPending(ctx, id.TenantID, row, resultGrant, grant.UserID); err != nil {
			return false, err
		}
		if err := r.keys.SetPendingRequest(ctx, id.TenantID, row, pending[i]); err != nil {
			return false, err
		}
	}
	for _, h := range r.hooks {
		if err := h.OnTenderRestricted(ctx, id.TenantID, tenderID, e.Seq); err != nil {
			return false, err
		}
	}
	working, err := g.store.WorkingDepartments(ctx, id.TenantID, tenderID)
	if err != nil {
		return false, err
	}
	kept := map[uuid.UUID]bool{}
	for _, grant := range retained {
		kept[grant.UserID] = true
	}
	without := map[uuid.UUID]bool{}
	for _, st := range steps {
		for _, h := range st.Holders {
			without[h] = !kept[h]
		}
	}
	required, err := grantRequiredEvents(ctx, g.store, id.TenantID, tenderID, steps, without, "restricted_without_grant")
	if err != nil {
		return false, err
	}
	return true, g.outbox.Enqueue(ctx, append(restrictionEvents(id.TenantID, tenderID, after, working, e.Seq), required...)...)
}

// restrictionEvents are TenderRestricted and TenderDepartmentsChanged, which every restriction announces (§6.2.1.10).
func restrictionEvents(tenantID, tenderID uuid.UUID, after lifecycle.Tender, working []uuid.UUID, chainSeq int64) []port.Event {
	return []port.Event{
		{Type: lifecycle.EventRestricted, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
			Payload: map[string]any{"tender_id": tenderID, "chain_seq": chainSeq}},
		{Type: lifecycle.EventDepartmentsChanged, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(),
			Payload: lifecycle.DepartmentsEvent(after, working, chainSeq)},
	}
}

// mintAll mints the retained grants after the commit, at most five at a time.
// Each completes its own key row; a grant whose call never finished keeps its
// leased row for the stale-lease sweep (§7.1.27 steps 9 and 10).
func (r *Restriction) mintAll(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID,
	retained []lifecycle.AccessGrant,
) []GrantOutcome {
	out := make([]GrantOutcome, len(retained))
	sem := make(chan struct{}, mintParallel)
	var wg sync.WaitGroup
	for i, grant := range retained {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = r.mintOne(ctx, id, key, tenderID, grant)
		})
	}
	wg.Wait()
	return out
}

func (r *Restriction) mintOne(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID,
	grant lifecycle.AccessGrant,
) GrantOutcome {
	g := r.grants
	minted, err := g.mint(ctx, id, tenderID, grant)
	if err == nil {
		err = g.tx.RunInTx(ctx, func(ctx context.Context) error {
			if err := lockTender(ctx, g.store, id.TenantID, tenderID); err != nil {
				return err
			}
			if err := g.enqueueGranted(ctx, id, tenderID, minted); err != nil {
				return err
			}
			return r.keys.Complete(ctx, id.TenantID, grantKey(key, grant.UserID),
				idempotency.Result{Status: 201, Type: resultGrant, ID: grant.UserID})
		})
	}
	if err != nil {
		code := errcode.InternalError.Name()
		if e, ok := errcode.As(err); ok {
			code = e.Code.Name()
		}
		return GrantOutcome{UserID: grant.UserID, ErrorCode: code}
	}
	g.cache.Delete(ctx, DashboardKey(id.TenantID, grant.UserID))
	return GrantOutcome{UserID: grant.UserID, Granted: true}
}

func (r *Restriction) outcomesFromList(ctx context.Context, id identity.Identity, tenderID uuid.UUID,
	retained []lifecycle.AccessGrant,
) []GrantOutcome {
	out := make([]GrantOutcome, len(retained))
	for i, grant := range retained {
		_, err := r.grants.find(ctx, id, tenderID, grant.UserID)
		out[i] = GrantOutcome{UserID: grant.UserID, Granted: err == nil}
		if err != nil {
			out[i].ErrorCode = errcode.InternalError.Name()
			if e, ok := errcode.As(err); ok {
				out[i].ErrorCode = e.Code.Name()
			}
		}
	}
	return out
}

func (r *Restriction) withoutGrant(steps []portlc.Step, outcomes []GrantOutcome) []uuid.UUID {
	granted := map[uuid.UUID]bool{}
	for _, o := range outcomes {
		if o.Granted {
			granted[o.UserID] = true
		}
	}
	seen := map[uuid.UUID]bool{}
	out := []uuid.UUID{}
	for _, st := range steps {
		for _, h := range st.Holders {
			if !granted[h] && !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	return out
}

// openSteps reads the open steps of every live Stage with an instance. A
// failed read leaves the list incomplete; all reads failing is unavailable.
func (r *Restriction) openSteps(ctx context.Context, id identity.Identity, t lifecycle.Tender) ([]portlc.Step, bool, error) {
	stages, err := r.grants.store.Stages(ctx, id.TenantID, t.ID, true, nil, 1000)
	if err != nil {
		return nil, false, err
	}
	var steps []portlc.Step
	complete, read := true, 0
	for _, st := range stages {
		if st.InstanceID == nil || st.EngineEndedAt != nil {
			continue
		}
		found, err := r.grants.engine.OpenSteps(ctx, id, st.InstanceID, nil)
		if err != nil {
			complete = false
			continue
		}
		read++
		steps = append(steps, found...)
	}
	if !complete && read == 0 {
		return nil, false, errcode.New(errcode.WorkflowEngineUnavailable, "")
	}
	return steps, complete, nil
}

func (r *Restriction) holders(ctx context.Context, id identity.Identity, t lifecycle.Tender) ([]Holder, bool, error) {
	steps, complete, err := r.openSteps(ctx, id, t)
	if err != nil {
		return nil, false, err
	}
	instances := make([]uuid.UUID, 0, len(steps))
	for _, st := range steps {
		instances = append(instances, st.InstanceID)
	}
	stages, err := r.grants.store.StagesOfInstances(ctx, id.TenantID, instances)
	if err != nil {
		return nil, false, err
	}
	out := []Holder{}
	var pairs []port.GrantPair
	for _, st := range steps {
		for _, u := range st.Holders {
			out = append(out, Holder{StepID: st.ID, StageID: stages[st.InstanceID].ID, NodeKey: st.NodeKey, UserID: u})
			pairs = append(pairs, port.GrantPair{TenderID: t.ID, UserID: u})
		}
	}
	if !t.Restricted || len(pairs) == 0 {
		return out, complete, nil
	}
	ids := make([]uuid.UUID, 0, len(out))
	for _, h := range out {
		ids = append(ids, h.UserID)
	}
	granted, err := r.access.grantsOf(ctx, id.TenantID, t.ID, ids)
	if err != nil {
		return nil, false, err
	}
	for i := range out {
		out[i].HasGrant = granted[out[i].UserID]
	}
	return out, complete, nil
}

func grantKey(key *write.Key, userID uuid.UUID) string {
	return key.Value + ":" + userID.String()
}
