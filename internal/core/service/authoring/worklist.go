package authoring

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	WorkSourceEngine     = "engine"
	WorkSourceDepartment = "department"
)

// stepStates is the Deliverable state that matches each step a caller works (§7.3.11 step 2).
var stepStates = map[authoring.Tier]authoring.DeliverableState{
	authoring.TierPrepare: authoring.DeliverableInPreparation,
	authoring.TierReview:  authoring.DeliverableInReview,
	authoring.TierApprove: authoring.DeliverableAwaitingApproval,
}

type WorkItem struct {
	Deliverable           authoring.Deliverable
	TenderTitle           string
	Step                  authoring.Tier
	TaskID                *uuid.UUID
	DueAt                 *time.Time
	SectionsNeedingAction int
	HolderVerified        bool
	restricted            bool
}

type WorkPage struct {
	Items  []WorkItem
	Source string
	Next   *uuid.UUID
}

// WorkItems lists the Deliverables whose step the caller holds, in Deliverable id order. When the engine cannot be
// read it lists the Deliverables of the caller's departments as a visibility list (§7.3.11).
func (r *Reads) WorkItems(ctx context.Context, id identity.Identity, step authoring.Tier, after uuid.UUID, limit int) (WorkPage, error) {
	items, source, err := r.engineItems(ctx, id)
	if err != nil {
		items, source, err = r.departmentItems(ctx, id)
		if err != nil {
			return WorkPage{}, err
		}
	}
	items = slices.DeleteFunc(items, func(w WorkItem) bool {
		return (step != 0 && w.Step != step) || (after != uuid.Nil && compareIDs(w.Deliverable.ID, after) <= 0)
	})
	slices.SortFunc(items, func(a, b WorkItem) int { return compareIDs(a.Deliverable.ID, b.Deliverable.ID) })
	items = r.dropUngranted(ctx, id, items)
	page := WorkPage{Source: source}
	if len(items) > limit {
		items = items[:limit]
		page.Next = &items[limit-1].Deliverable.ID
	}
	for i := range items {
		n, err := r.needingAction(ctx, id.TenantID, items[i])
		if err != nil {
			return WorkPage{}, err
		}
		items[i].SectionsNeedingAction = n
	}
	page.Items = items
	return page, nil
}

func (r *Reads) engineItems(ctx context.Context, id identity.Identity) ([]WorkItem, string, error) {
	steps, _, err := r.d.Engine.MyOpenSteps(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if len(steps) > workListLimit {
		steps = steps[:workListLimit]
	}
	instances := make([]uuid.UUID, 0, len(steps))
	for _, s := range steps {
		if !slices.Contains(instances, s.InstanceID) {
			instances = append(instances, s.InstanceID)
		}
	}
	candidates, err := r.d.Store.AwaitingByInstances(ctx, id.TenantID, instances)
	if err != nil {
		return nil, "", err
	}
	var items []WorkItem
	for _, s := range steps {
		for _, c := range candidates {
			if c.InstanceID == nil || *c.InstanceID != s.InstanceID {
				continue
			}
			tier := c.Nodes.TierOf(s.NodeKey)
			if tier == 0 || stepStates[tier] != c.State {
				continue
			}
			task := s.ID
			items = append(items, WorkItem{Deliverable: c.Deliverable, TenderTitle: c.TenderTitle, Step: tier, TaskID: &task,
				DueAt: s.DueAt, HolderVerified: true, restricted: c.Restricted})
		}
	}
	return items, WorkSourceEngine, nil
}

func (r *Reads) departmentItems(ctx context.Context, id identity.Identity) ([]WorkItem, string, error) {
	departments := make([]uuid.UUID, 0, len(id.Departments))
	for d := range id.Departments {
		departments = append(departments, d)
	}
	candidates, err := r.d.Store.AwaitingByDepartments(ctx, id.TenantID, departments, workListLimit)
	if err != nil {
		return nil, "", err
	}
	items := make([]WorkItem, 0, len(candidates))
	for _, c := range candidates {
		for tier, state := range stepStates {
			if state == c.State {
				items = append(items, WorkItem{Deliverable: c.Deliverable, TenderTitle: c.TenderTitle, Step: tier, restricted: c.Restricted})
			}
		}
	}
	return items, WorkSourceDepartment, nil
}

// dropUngranted keeps a restricted Tender's item only when the batch grant check confirms the level its step
// needs. A failed check drops every restricted item (§7.3.11 step 3).
func (r *Reads) dropUngranted(ctx context.Context, id identity.Identity, items []WorkItem) []WorkItem {
	var pairs []port.GrantPair
	seen := map[uuid.UUID]bool{}
	for _, w := range items {
		if w.restricted && !seen[w.Deliverable.TenderID] {
			seen[w.Deliverable.TenderID] = true
			pairs = append(pairs, port.GrantPair{TenderID: w.Deliverable.TenderID, UserID: id.UserID})
		}
	}
	grants, err := batchCheck(ctx, r.d.Grants, id.TenantID, pairs)
	if err != nil {
		grants = nil
	}
	held := map[uuid.UUID]access.Grant{}
	for i, g := range grants {
		held[pairs[i].TenderID] = g
	}
	now := r.now()
	out := items[:0]
	for _, w := range items {
		if w.restricted {
			need := access.LevelEdit
			if w.Step == authoring.TierApprove {
				need = access.LevelApprove
			}
			if !held[w.Deliverable.TenderID].Allows(need, now) {
				continue
			}
		}
		out = append(out, w)
	}
	return out
}

// needingAction counts the Sections not yet at the tier the caller works (§7.3.11 step 4).
func (r *Reads) needingAction(ctx context.Context, tenantID uuid.UUID, w WorkItem) (int, error) {
	sections, err := r.d.Store.Sections(ctx, tenantID, w.Deliverable.ID, 0, sectionReadLimit)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range sections {
		switch {
		case s.State == authoring.SectionAbandoned:
		case w.Step == authoring.TierPrepare && s.Unsubmitted():
			n++
		case w.Step != authoring.TierPrepare && s.Declares(w.Step) && s.TierReached < w.Step:
			n++
		}
	}
	return n, nil
}

func compareIDs(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }
