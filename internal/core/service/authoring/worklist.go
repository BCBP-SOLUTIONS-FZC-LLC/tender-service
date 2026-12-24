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
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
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
	// Artifact is the rendered artifact of an approve item, nil for another tier or a Deliverable with none.
	Artifact   *portauth.ArtifactSummary
	restricted bool
}

type WorkPage struct {
	Items  []WorkItem
	Source string
	Next   *uuid.UUID
}

// WorkItems lists the Deliverables whose step the caller holds, once each, in Deliverable id order. When the engine
// cannot be read it lists the Deliverables of the caller's departments as a visibility list (§7.3.11). A failure of the
// service's own store is an error and never a reason to fall back.
func (r *Reads) WorkItems(ctx context.Context, id identity.Identity, step authoring.Tier, after uuid.UUID, limit int) (WorkPage, error) {
	var items []WorkItem
	var source string
	steps, _, err := r.d.Engine.WorkListSteps(ctx, id)
	if err == nil {
		items, source, err = r.engineItems(ctx, id, steps)
	} else {
		items, source, err = r.departmentItems(ctx, id)
	}
	if err != nil {
		return WorkPage{}, err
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
	if err := r.attachArtifacts(ctx, id.TenantID, items); err != nil {
		return WorkPage{}, err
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

func (r *Reads) engineItems(ctx context.Context, id identity.Identity, steps []portlc.Step) ([]WorkItem, string, error) {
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
	listed := map[uuid.UUID]bool{}
	for _, s := range steps {
		for _, c := range candidates {
			if c.InstanceID == nil || *c.InstanceID != s.InstanceID || listed[c.ID] {
				continue
			}
			tier := c.Nodes.TierOf(s.NodeKey)
			if tier == 0 || stepStates[tier] != c.State {
				continue
			}
			listed[c.ID] = true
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

// attachArtifacts sets the rendered artifact on each approve item (§7.3.11 step 5).
func (r *Reads) attachArtifacts(ctx context.Context, tenantID uuid.UUID, items []WorkItem) error {
	var ids []uuid.UUID
	for _, w := range items {
		if w.Step == authoring.TierApprove {
			ids = append(ids, w.Deliverable.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	live, err := r.d.Artifacts.Live(ctx, tenantID, ids)
	if err != nil {
		return err
	}
	for i := range items {
		if a, ok := live[items[i].Deliverable.ID]; ok && items[i].Step == authoring.TierApprove {
			items[i].Artifact = &a
		}
	}
	return nil
}

// needingAction counts the Sections not yet at the tier the caller works (§7.3.11 step 4).
func (r *Reads) needingAction(ctx context.Context, tenantID uuid.UUID, w WorkItem) (int, error) {
	sections, err := allSections(ctx, r.d.Store, tenantID, w.Deliverable.ID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range sections {
		switch {
		case s.State == authoring.SectionAbandoned || (s.Waived() && w.Step != authoring.TierPrepare):
		case w.Step == authoring.TierPrepare && s.Unsubmitted():
			n++
		case w.Step != authoring.TierPrepare && s.Declares(w.Step) && s.TierReached < w.Step:
			n++
		}
	}
	return n, nil
}

func compareIDs(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }
