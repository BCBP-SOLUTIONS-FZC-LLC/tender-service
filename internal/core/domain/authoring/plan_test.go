package authoring_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

var (
	eng = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10")
	fin = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11")
)

func testProfile(t *testing.T, deliverables, skeletons string) profile.Profile {
	t.Helper()
	p, err := profile.Parse(fmt.Appendf(nil, `{"version":"v3",
		"intake_flow":{"stage_types":{"bid_preparation":{"deliverables":[%s]}}},
		"outline_skeletons":{%s}}`, deliverables, skeletons))
	require.NoError(t, err)
	return p
}

const offer = `{"key":"offer","title":"Technical offer","owning_department":"` + "0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10" + `",
	"contributing_departments":["0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11"],"eligibility":"generatable","regimes":["public"],
	"skeletons":{"design_build":"offer_db"}}`

const offerSkeleton = `"offer_db":{"entries":[
	{"entry_key":"method","title":"Method","position":2,"section_type":"procedural","tiers":["prepare","review"],"mandatory":true,"dependencies":["scope"]},
	{"entry_key":"scope","title":"Scope","position":1,"section_type":"descriptive","tiers":["1","2","3"],"mandatory":false}]}`

// A Deliverable key that two Stage types name takes the eligibility of the first in key order (§7.3.14 step 7).
func TestEligibilityOfAKeyInTwoStageTypesIsTheFirstInKeyOrder(t *testing.T) {
	entry := func(eligibility string) string {
		return `{"deliverables":[{"key":"offer","title":"Offer","owning_department":"` + eng.String() + `","eligibility":"` + eligibility + `"}]}`
	}
	p, err := profile.Parse([]byte(`{"version":"v3","intake_flow":{"stage_types":{"z_later":` + entry("not_generatable") +
		`,"a_first":` + entry("generatable") + `}}}`))
	require.NoError(t, err)

	got, found := authoring.EligibilityOf(p, "offer")

	require.True(t, found)
	assert.Equal(t, authoring.Generatable, got)
	_, found = authoring.EligibilityOf(p, "bond")
	assert.False(t, found)
}

func nodes(tiers ...string) []authoring.Node {
	out := make([]authoring.Node, 0, len(tiers))
	for _, t := range tiers {
		out = append(out, authoring.Node{Key: "Eng/" + t, DepartmentID: eng, Tier: t})
	}
	return out
}

func TestResolveBuildsTheDeliverablesTheRegimeRequires(t *testing.T) {
	other := `{"key":"pqq","title":"PQQ","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10","eligibility":"not_generatable","regimes":["private"]}`
	p := testProfile(t, offer+","+other, offerSkeleton)

	set, err := authoring.Resolve(p, "bid_preparation", "public", new("design_build"),
		append(nodes("prepare", "review", "approve"), authoring.Node{Key: "Fin/prepare", DepartmentID: fin, Tier: "prepare"}))
	require.NoError(t, err)

	require.Len(t, set.Deliverables, 1, "a Deliverable the Regime does not require is left out (§7.1.21 step 6)")
	d := set.Deliverables[0]
	assert.Equal(t, "offer", d.Key)
	assert.Equal(t, "offer_db", *d.SkeletonKey)
	assert.Equal(t, eng, d.Owning)
	assert.Equal(t, []uuid.UUID{fin}, d.Contributing)
	assert.Equal(t, authoring.Generatable, d.Eligibility)
	assert.Equal(t, "Eng/prepare", *d.Nodes.Prepare)
	assert.Equal(t, "Eng/review", *d.Nodes.Review)
	assert.Equal(t, "Eng/approve", *d.Nodes.Approve, "the node of the owning department, never a contributor's")
	require.Len(t, d.Sections, 2)
	assert.Equal(t, "scope", *d.Sections[0].EntryKey, "Sections follow the skeleton's positions")
	assert.Equal(t, []authoring.Tier{1, 2, 3}, d.Sections[0].Tiers)
	assert.Equal(t, []authoring.Tier{1, 2}, d.Sections[1].Tiers)
	assert.Equal(t, []string{"scope"}, d.Sections[1].Dependencies)
	assert.False(t, d.Sections[0].Mandatory)
	assert.Empty(t, set.Questions)
}

func TestResolveLeavesAnUndeclaredTierWithoutANode(t *testing.T) {
	skeleton := `"offer_db":{"entries":[{"entry_key":"scope","title":"Scope","position":1,"section_type":"descriptive","tiers":["prepare"],"mandatory":true}]}`
	set, err := authoring.Resolve(testProfile(t, offer, skeleton), "bid_preparation", "public", new("design_build"), nodes("prepare", "review"))
	require.NoError(t, err)
	assert.Nil(t, set.Deliverables[0].Nodes.Review, "a tier no Section declares has no node key (§7.3.2 step 4)")
}

func TestResolveRefusals(t *testing.T) {
	cases := []struct {
		name         string
		deliverables string
		skeletons    string
		nodes        []authoring.Node
		code         errcode.Code
	}{
		{"declared tier without a node", offer, offerSkeleton, nodes("prepare", "review"), errcode.WorkflowBindingInvalid},
		{"tiers without tier 1", offer, `"offer_db":{"entries":[{"entry_key":"s","title":"S","position":1,"section_type":"descriptive","tiers":["review"]}]}`,
			nodes("prepare", "review"), errcode.ProfileSkeletonInvalid},
		{"unknown section type", offer, `"offer_db":{"entries":[{"entry_key":"s","title":"S","position":1,"section_type":"poetry","tiers":["prepare"]}]}`,
			nodes("prepare"), errcode.ProfileSkeletonInvalid},
		{"unknown tier", offer, `"offer_db":{"entries":[{"entry_key":"s","title":"S","position":1,"section_type":"descriptive","tiers":["4"]}]}`,
			nodes("prepare"), errcode.ProfileSkeletonInvalid},
		{"skeleton key with no skeleton", offer, `"other":{"entries":[]}`, nodes("prepare"), errcode.ProfileSkeletonInvalid},
		{"owning department not an id", `{"key":"x","title":"X","owning_department":"ENG","eligibility":"generatable","regimes":["public"]}`, `"a":{}`,
			nodes("prepare"), errcode.ProfileSkeletonInvalid},
		{"contributing department not an id", `{"key":"x","title":"X","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10",
			"contributing_departments":["FIN"],"eligibility":"generatable","regimes":["public"]}`, `"a":{}`, nodes("prepare"), errcode.ProfileSkeletonInvalid},
		{"participation without its node", `{"key":"x","title":"X","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10","eligibility":"generatable",
			"regimes":["public"],"ask_participation":true}`, `"a":{}`, nodes("prepare"), errcode.WorkflowBindingInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := authoring.Resolve(testProfile(t, c.deliverables, c.skeletons), "bid_preparation", "public", new("design_build"), c.nodes)
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, c.code, e.Code)
			if c.code == errcode.ProfileSkeletonInvalid {
				assert.Equal(t, 422, e.Code.Status())
				assert.NotEmpty(t, e.Extensions["deliverable_key"], "the answer names the Deliverable whose profile entry is invalid")
			}
		})
	}
}

func TestResolveAsksParticipationInPlaceOfTheDeliverable(t *testing.T) {
	asked := `{"key":"hse","title":"HSE plan","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10","eligibility":"generatable",
		"regimes":["public"],"ask_participation":true}`
	set, err := authoring.Resolve(testProfile(t, asked, `"a":{}`), "bid_preparation", "public", new("design_build"),
		nodes("prepare", "participation"))
	require.NoError(t, err)
	assert.Empty(t, set.Deliverables, "the Deliverable waits for the department's answer (§2.9.1 participation step 1)")
	require.Len(t, set.Questions, 1)
	q := set.Questions[0]
	assert.Equal(t, "hse", q.Key)
	assert.Equal(t, eng, q.Department)
	assert.Equal(t, "Eng/participation", q.NodeKey)
	assert.Equal(t, "hse", q.Plan.Key)
}

func TestResolveGivesANativeFileDeliverableOneSection(t *testing.T) {
	native := `{"key":"boq","title":"Priced BoQ","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10","eligibility":"generatable","regimes":["public"]}`
	set, err := authoring.Resolve(testProfile(t, native, `"a":{}`), "bid_preparation", "public", new("design_build"), nodes("prepare", "approve"))
	require.NoError(t, err)
	d := set.Deliverables[0]
	assert.True(t, d.NativeFile)
	assert.Nil(t, d.SkeletonKey)
	assert.Equal(t, authoring.NotGeneratable, d.Eligibility, "a native-file Deliverable is never generatable (§2.9.1)")
	require.Len(t, d.Sections, 1)
	assert.Nil(t, d.Sections[0].EntryKey)
	assert.Nil(t, d.Sections[0].Type)
	assert.Equal(t, []authoring.Tier{1, 3}, d.Sections[0].Tiers, "its Section declares the tiers the workflow holds for the department")
	assert.Equal(t, "Eng/approve", *d.Nodes.Approve)
}

func TestResolveWithoutTheStageTypeCreatesNothing(t *testing.T) {
	set, err := authoring.Resolve(testProfile(t, offer, offerSkeleton), "generic", "public", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, set.Deliverables)
	assert.Empty(t, set.Questions)
}
