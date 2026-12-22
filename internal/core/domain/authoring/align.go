package authoring

import (
	"errors"
	"slices"

	"github.com/google/uuid"
)

// ErrMissingNodeKey refuses a profile move whose new skeleton declares a tier with no node key (§7.3.14 step 5).
var ErrMissingNodeKey = errors.New("authoring: a declared tier has no node key")

// SectionMove is one Section changed by a force route, an alignment or a profile move.
type SectionMove struct {
	SectionID   uuid.UUID
	EntryKey    *string
	Title       string
	Action      string
	From        *SectionState
	To          SectionState
	TierReached Tier
}

// LandingState is the Deliverable state of a live step at the tier (§7.3.12 step 3).
func LandingState(t Tier) DeliverableState {
	switch t {
	case TierReview:
		return DeliverableInReview
	case TierApprove:
		return DeliverableAwaitingApproval
	case TierPrepare:
	}
	return DeliverableInPreparation
}

// BehindStep is true when a Deliverable that is under way is in an earlier state than the live step holds, as after a
// restore that lost the Deliverable's moves while the engine kept the step.
func BehindStep(state DeliverableState, held Tier) bool {
	order := []DeliverableState{DeliverableInPreparation, DeliverableInReview, DeliverableAwaitingApproval}
	at := slices.Index(order, state)
	return held != 0 && at >= 0 && at < slices.Index(order, LandingState(held))
}

var landings = map[DeliverableState][]DeliverableState{
	DeliverableInReview:         {DeliverableInPreparation},
	DeliverableAwaitingApproval: {DeliverableInReview, DeliverableInPreparation},
	DeliverableApproved:         {DeliverableAwaitingApproval, DeliverableInReview, DeliverableInPreparation},
}

// LegalLanding is true for a force-back landing the deliverable machine has a row for (§7.3.12 step 4).
func LegalLanding(from, to DeliverableState) bool { return slices.Contains(landings[from], to) }

// AlignSections moves each Section above the step the workflow now holds to the largest tier it declares below that
// step, or 0 (§7.3.12 step 6).
func AlignSections(sections []Section, held Tier) []SectionMove {
	var out []SectionMove
	for _, s := range sections {
		if s.State == SectionAbandoned || s.State == SectionNotStarted || len(s.Tiers) == 0 {
			continue
		}
		var below Tier
		for _, t := range s.Tiers {
			if t < held && t > below {
				below = t
			}
		}
		if s.TierReached <= below {
			continue
		}
		to := SectionInReview
		switch {
		case below == 0:
			to = SectionDrafting
		case below == s.Highest():
			to = SectionApproved
		}
		from := s.State
		out = append(out, SectionMove{SectionID: s.ID, EntryKey: s.EntryKey, Title: s.Title, Action: "reset", From: &from, To: to, TierReached: below})
	}
	return out
}

// ProfileSection is a current Section with whether it holds a draft or a content version.
type ProfileSection struct {
	Section
	Content bool
}

// ProfilePlan is the result of a profile move computed before any write (§7.3.14 step 6).
type ProfilePlan struct {
	Moves []SectionMove
	// Updates are the kept Sections with their new title, type, tiers and mandatory flag.
	Updates []Section
	Added   []SectionPlan
	// Drafting and Reviewing report a Section left in Drafting or moved from Approved to In review (§7.3.14 step 7).
	Drafting  bool
	Reviewing bool
}

// PlanProfileMove applies the rules of §7.3.14 step 6 to the Sections against the new skeleton.
func PlanProfileMove(current []ProfileSection, next []SectionPlan, nodes NodeKeys) (ProfilePlan, error) {
	for _, e := range next {
		for _, t := range e.Tiers {
			if nodes.Of(t) == nil {
				return ProfilePlan{}, ErrMissingNodeKey
			}
		}
	}
	var plan ProfilePlan
	byKey := map[string]SectionPlan{}
	for _, e := range next {
		byKey[*e.EntryKey] = e
	}
	seen := map[string]bool{}
	for _, cur := range current {
		s := cur.Section
		from := s.State
		if s.EntryKey == nil {
			continue
		}
		e, ok := byKey[*s.EntryKey]
		if !ok {
			if !cur.Content && s.State != SectionAbandoned {
				plan.Moves = append(plan.Moves, SectionMove{SectionID: s.ID, EntryKey: s.EntryKey, Title: s.Title, Action: "abandoned", From: &from, To: SectionAbandoned, TierReached: s.TierReached})
			} else {
				plan.Moves = append(plan.Moves, SectionMove{SectionID: s.ID, EntryKey: s.EntryKey, Title: s.Title, Action: "unchanged", From: &from, To: s.State, TierReached: s.TierReached})
			}
			continue
		}
		seen[*s.EntryKey] = true
		updated := s
		updated.Title, updated.Type, updated.Tiers, updated.Mandatory = e.Title, e.Type, e.Tiers, e.Mandatory
		action := "kept"
		if e.Title != s.Title {
			action = "retitled"
		}
		switch {
		case s.State == SectionNotStarted || s.State == SectionAbandoned:
		case s.TierReached > 0 && !slices.Contains(e.Tiers, s.TierReached):
			updated.State, updated.TierReached, action = SectionDrafting, 0, "returned_to_drafting"
			plan.Drafting = true
		case s.State == SectionApproved && updated.Highest() > s.TierReached:
			updated.State, action = SectionInReview, "moved_to_review"
			plan.Reviewing = true
		case s.State == SectionInReview && s.TierReached == updated.Highest():
			updated.State, action = SectionApproved, "approved"
		}
		if updated.State == SectionDrafting && s.State != SectionDrafting {
			plan.Drafting = true
		}
		plan.Updates = append(plan.Updates, updated)
		plan.Moves = append(plan.Moves, SectionMove{SectionID: s.ID, EntryKey: s.EntryKey, Title: updated.Title, Action: action, From: &from, To: updated.State, TierReached: updated.TierReached})
	}
	for _, e := range next {
		if !seen[*e.EntryKey] {
			plan.Added = append(plan.Added, e)
			plan.Moves = append(plan.Moves, SectionMove{EntryKey: e.EntryKey, Title: e.Title, Action: "added", To: SectionNotStarted})
		}
	}
	return plan, nil
}
