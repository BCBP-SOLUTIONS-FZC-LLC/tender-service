package authoring

import (
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

// Node is a human task of the published workflow version a Stage runs, with the tier it serves:
// prepare, review, approve or participation (§16.2.2).
type Node struct {
	Key          string
	DepartmentID uuid.UUID
	Tier         string
}

const (
	NodeTierPrepare       = "prepare"
	NodeTierReview        = "review"
	NodeTierApprove       = "approve"
	NodeTierParticipation = "participation"
)

var nodeTiers = map[Tier]string{TierPrepare: NodeTierPrepare, TierReview: NodeTierReview, TierApprove: NodeTierApprove}

// Plan is one Deliverable of a Stage's Deliverable set, resolved before the Stage start's transaction.
type Plan struct {
	Key          string        `json:"key"`
	Title        string        `json:"title"`
	SkeletonKey  *string       `json:"skeleton_key"`
	Owning       uuid.UUID     `json:"owning_department_id"`
	Contributing []uuid.UUID   `json:"contributing_department_ids"`
	Eligibility  Eligibility   `json:"eligibility"`
	NativeFile   bool          `json:"native_file"`
	Nodes        PlanNodes     `json:"nodes"`
	Sections     []SectionPlan `json:"sections"`
}

type PlanNodes struct {
	Prepare *string `json:"prepare"`
	Review  *string `json:"review"`
	Approve *string `json:"approve"`
}

func (n PlanNodes) Keys() NodeKeys { return NodeKeys(n) }

type SectionPlan struct {
	EntryKey     *string      `json:"entry_key"`
	Title        string       `json:"title"`
	Position     int          `json:"position"`
	Type         *SectionType `json:"section_type"`
	Tiers        []Tier       `json:"tiers"`
	Mandatory    bool         `json:"mandatory"`
	Dependencies []string     `json:"dependencies"`
}

// QuestionPlan is the participation question asked in place of a Deliverable whose entry sets
// ask_participation (§2.9.1).
type QuestionPlan struct {
	Key        string
	Department uuid.UUID
	NodeKey    string
	Plan       Plan
}

type Set struct {
	Deliverables []Plan
	Questions    []QuestionPlan
}

// Resolve builds the Deliverable set of a Stage from the profile, the Tender's Regime and Structure,
// and the nodes of the published version the Stage runs (§7.1.21 step 6). A stage type the profile
// does not list has no Deliverables.
func Resolve(p profile.Profile, stageType, regime string, structure *string, nodes []Node) (Set, error) {
	var set Set
	st, ok := p.StageType(stageType)
	if !ok {
		return set, nil
	}
	for _, entry := range st.Deliverables {
		if !slices.Contains(entry.Regimes, regime) {
			continue
		}
		plan, err := planOf(p, entry, structure, nodes)
		if err != nil {
			return Set{}, err
		}
		if !entry.AskParticipation {
			set.Deliverables = append(set.Deliverables, plan)
			continue
		}
		node, ok := nodeOf(nodes, plan.Owning, NodeTierParticipation)
		if !ok {
			return Set{}, errcode.New(errcode.WorkflowBindingInvalid, "no participation node for Deliverable "+entry.Key).
				With("deliverable_key", entry.Key)
		}
		set.Questions = append(set.Questions, QuestionPlan{Key: entry.Key, Department: plan.Owning, NodeKey: node, Plan: plan})
	}
	return set, nil
}

func planOf(p profile.Profile, entry profile.Deliverable, structure *string, nodes []Node) (Plan, error) {
	invalid := func(detail string) error {
		return errcode.New(errcode.ProfileSkeletonInvalid, detail).With("deliverable_key", entry.Key)
	}
	owning, err := uuid.Parse(entry.OwningDepartment)
	if err != nil {
		return Plan{}, invalid("owning department is not a department id")
	}
	plan := Plan{Key: entry.Key, Title: entry.Title, Owning: owning, Eligibility: eligibilityOf(entry.Eligibility)}
	for _, c := range entry.ContributingDepartments {
		id, err := uuid.Parse(c)
		if err != nil {
			return Plan{}, invalid("contributing department is not a department id")
		}
		if id != owning {
			plan.Contributing = append(plan.Contributing, id)
		}
	}
	key := ""
	if structure != nil {
		key = entry.Skeletons[*structure]
	}
	if key == "" {
		plan.NativeFile = true
		plan.Eligibility = NotGeneratable
		section := SectionPlan{Title: entry.Title, Position: 1, Mandatory: true}
		for _, t := range []Tier{TierPrepare, TierReview, TierApprove} {
			if _, ok := nodeOf(nodes, owning, nodeTiers[t]); ok {
				section.Tiers = append(section.Tiers, t)
			}
		}
		if len(section.Tiers) > 0 && section.Tiers[0] != TierPrepare {
			section.Tiers = nil
		}
		plan.Sections = []SectionPlan{section}
	} else {
		skeleton, ok := p.Skeleton(key)
		if !ok {
			return Plan{}, invalid("skeleton " + key + " is not in the profile")
		}
		plan.SkeletonKey = &key
		for _, e := range skeleton.Entries {
			s, err := sectionOf(e)
			if err != nil {
				return Plan{}, invalid(err.Error())
			}
			plan.Sections = append(plan.Sections, s)
		}
		slices.SortStableFunc(plan.Sections, func(a, b SectionPlan) int { return a.Position - b.Position })
	}
	declared := map[Tier]bool{}
	for _, s := range plan.Sections {
		for _, t := range s.Tiers {
			declared[t] = true
		}
	}
	for _, t := range []Tier{TierPrepare, TierReview, TierApprove} {
		if !declared[t] {
			continue
		}
		node, ok := nodeOf(nodes, owning, nodeTiers[t])
		if !ok {
			return Plan{}, errcode.New(errcode.WorkflowBindingInvalid, "no "+nodeTiers[t]+" node for Deliverable "+entry.Key).
				With("deliverable_key", entry.Key)
		}
		switch t {
		case TierPrepare:
			plan.Nodes.Prepare = &node
		case TierReview:
			plan.Nodes.Review = &node
		case TierApprove:
			plan.Nodes.Approve = &node
		}
	}
	return plan, nil
}

// SkeletonSections are the Sections of a skeleton in position order (§7.3.14 step 4).
func SkeletonSections(skeleton profile.Skeleton) ([]SectionPlan, error) {
	out := make([]SectionPlan, 0, len(skeleton.Entries))
	for _, e := range skeleton.Entries {
		s, err := sectionOf(e)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b SectionPlan) int { return a.Position - b.Position })
	return out, nil
}

// EligibilityOf is the eligibility of the Deliverable key in any stage type's Deliverable set of the profile.
func EligibilityOf(p profile.Profile, key string) (Eligibility, bool) {
	for _, st := range p.StageTypes() {
		for _, e := range st.Deliverables {
			if e.Key == key {
				return eligibilityOf(e.Eligibility), true
			}
		}
	}
	return "", false
}

type skeletonError string

func (e skeletonError) Error() string { return string(e) }

func sectionOf(e profile.SkeletonEntry) (SectionPlan, error) {
	t := SectionType(e.SectionType)
	if !t.Valid() {
		return SectionPlan{}, skeletonError("entry " + e.EntryKey + " has an unknown section type")
	}
	key := e.EntryKey
	s := SectionPlan{EntryKey: &key, Title: e.Title, Position: e.Position, Type: &t, Mandatory: e.Mandatory, Dependencies: e.Dependencies}
	for _, raw := range e.Tiers {
		tier, ok := parseTier(raw)
		if !ok {
			return SectionPlan{}, skeletonError("entry " + e.EntryKey + " declares an unknown tier")
		}
		if !slices.Contains(s.Tiers, tier) {
			s.Tiers = append(s.Tiers, tier)
		}
	}
	slices.Sort(s.Tiers)
	if len(s.Tiers) > 0 && s.Tiers[0] != TierPrepare {
		return SectionPlan{}, skeletonError("entry " + e.EntryKey + " declares tiers without tier 1")
	}
	return s, nil
}

// parseTier reads a skeleton tier written as its number or its name.
func parseTier(raw string) (Tier, bool) {
	switch strings.ToLower(raw) {
	case "1", NodeTierPrepare:
		return TierPrepare, true
	case "2", NodeTierReview:
		return TierReview, true
	case "3", NodeTierApprove:
		return TierApprove, true
	}
	return 0, false
}

func eligibilityOf(raw []byte) Eligibility {
	e := Eligibility(strings.Trim(string(raw), `"`))
	if !e.Valid() {
		return NotGeneratable
	}
	return e
}

func nodeOf(nodes []Node, department uuid.UUID, tier string) (string, bool) {
	for _, n := range nodes {
		if n.DepartmentID == department && n.Tier == tier {
			return n.Key, true
		}
	}
	return "", false
}
