package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sample = `{
  "version": "v7",
  "unmodelled": {"x": 1},
  "taxonomy": {"document_roles": ["itt", "boq", "drawings"]},
  "classification_rules": {
    "regimes": [{"key": "public", "expected_roles": ["itt", "boq"]}, "private"],
    "structures": ["single", {"key": "lots"}],
    "file_rules": [
      {"pattern": "BOQ*.xlsx", "media_type": "", "role": "boq"},
      {"pattern": "*.pdf", "media_type": "application/pdf", "role": "itt"},
      {"pattern": "*.pdf", "media_type": "", "role": "drawings"}
    ]
  },
  "extraction_schemas": {"std": {"fields": [
    {"field_key": "submission_deadline", "group": "", "conditional": false, "gap_on_missing": true},
    {"field_key": "bond", "group": "returnables", "conditional": true}
  ]}},
  "fact_keys": {"submission_deadline": "submission_deadline"},
  "intake_flow": {"stage_types": {"bid": {
    "deliverables": [{"key": "tech", "title": "Technical", "owning_department": "d1",
      "contributing_departments": ["d2"], "regimes": ["public"], "skeletons": {"single": "sk1"}, "ask_participation": true}],
    "deliverable_roles": {"compiled_offer": "tech"},
    "trigger": {"kind": "document_role", "value": "itt"},
    "step_outcomes": [{"outcome": "done"}]
  }}},
  "outline_skeletons": {"sk1": {"entries": [{"entry_key": "e1", "title": "Intro", "position": 1, "section_type": "text", "mandatory": true}]}},
  "approvals": {"reject": [{"department_id": "d1", "role_level": "approver", "stage_type": "bid"}]}
}`

func TestRenderingTemplateIsTheDefaultOfTheDeliverableKey(t *testing.T) {
	p, err := Parse([]byte(`{"rendering_templates": {"templates": [
		{"template_id": "letter", "version": "3", "name": "Letter", "sha256": "ab"}, {"template_id": "offer", "version": "1"}],
		"defaults": {"tech": "letter", "price": "gone"}}}`))
	require.NoError(t, err)

	got, named := p.RenderingTemplate("tech")
	assert.True(t, named)
	assert.Equal(t, RenderingTemplate{ID: "letter", Version: "3", Name: "Letter", SHA256: "ab"}, got)

	got, named = p.RenderingTemplate("price")
	assert.True(t, named, "the company chose a template, so the plain one is no answer")
	assert.Empty(t, got)

	_, named = p.RenderingTemplate("plan")
	assert.False(t, named)
}

func TestVendorIssueRolesReadTheTaxonomyFieldAndDefaultToAddendum(t *testing.T) {
	named, err := Parse([]byte(`{"taxonomy": {"vendor_issue_roles": ["addendum", "clarification"]}}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"addendum", "clarification"}, named.VendorIssueRoles())

	for name, body := range map[string]string{"absent": `{"taxonomy": {}}`, "empty": `{"taxonomy": {"vendor_issue_roles": []}}`} {
		p, err := Parse([]byte(body))
		require.NoError(t, err, name)
		assert.Equal(t, []string{"addendum"}, p.VendorIssueRoles(), name)
	}
}

func TestParse(t *testing.T) {
	p, err := Parse([]byte(sample))
	require.NoError(t, err)
	assert.Equal(t, "v7", p.Version)
	assert.Contains(t, string(p.Raw()), "unmodelled", "the whole body is kept")
	assert.Equal(t, []string{"itt", "boq", "drawings"}, p.DocumentRoles())
	assert.Len(t, p.Regimes(), 2)
	assert.Len(t, p.FileRules(), 3)
	assert.JSONEq(t, `{"submission_deadline":"submission_deadline"}`, string(p.FactKeys()))

	st, ok := p.StageType("bid")
	require.True(t, ok)
	assert.Equal(t, "tech", st.DeliverableRoles["compiled_offer"])
	assert.Equal(t, "document_role", st.Trigger.Kind)
	assert.Equal(t, "done", st.StepOutcomes[0].Outcome)
	d := st.Deliverables[0]
	assert.Equal(t, "sk1", d.Skeletons["single"])
	assert.True(t, d.AskParticipation)
	_, ok = p.StageType("none")
	assert.False(t, ok)

	sk, ok := p.Skeleton("sk1")
	require.True(t, ok)
	assert.Equal(t, "e1", sk.Entries[0].EntryKey)
	_, ok = p.Skeleton("none")
	assert.False(t, ok)

	assert.Equal(t, "bid", p.Approvals("reject")[0].StageType)
	assert.Empty(t, p.Approvals("none"))
}

func TestStageTypesTriggeredByRole(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow": {"stage_types": {
		"bid_preparation": {"trigger": {"kind": "document_role", "value": "itt"}},
		"bid_no_bid": {"trigger": {"kind": "document_role", "value": "itt"}},
		"prequalification": {"trigger": {"kind": "document_role", "value": "pqq"}},
		"tender_strategy": {"trigger": {"kind": "key_field", "value": "itt"}},
		"generic": {}
	}}}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"bid_no_bid", "bid_preparation"}, p.StageTypesTriggeredByRole("itt"), "a stage type whose trigger is the role, in key order")
	assert.Equal(t, []string{"prequalification"}, p.StageTypesTriggeredByRole("pqq"))
	assert.Empty(t, p.StageTypesTriggeredByRole("drawings"))
	assert.Empty(t, p.StageTypesTriggeredByRole(""), "an empty role names no trigger")
}

func TestStageTypesTriggeredByDecision(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow": {"stage_types": {
		"post_bid_award": {"trigger": {"kind": "decision", "value": "bid"}},
		"bid_preparation": {"trigger": {"kind": "decision", "value": "bid"}},
		"tender_strategy": {"trigger": {"kind": "decision", "value": "strategy_approval"}},
		"bid_no_bid": {"trigger": {"kind": "document_role", "value": "bid"}},
		"generic": {}
	}}}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"bid_preparation", "post_bid_award"}, p.StageTypesTriggeredByDecision("bid"), "in key order; a role of that name is no decision")
	assert.Equal(t, []string{"tender_strategy"}, p.StageTypesTriggeredByDecision("strategy_approval"))
	assert.Empty(t, p.StageTypesTriggeredByDecision("price"))
	assert.Empty(t, p.StageTypesTriggeredByDecision(""), "an empty kind names no trigger")
}

func TestStageTypesTriggeredByField(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow": {"stage_types": {
		"expression_of_interest": {"trigger": {"kind": "key_field", "value": "bond"}},
		"prequalification": {"trigger": {"kind": "key_field", "value": "bond", "condition": null}},
		"bid_no_bid": {"trigger": {"kind": "key_field", "value": "bond", "condition": {}}},
		"bid_preparation": {"trigger": {"kind": "key_field", "value": "bond", "condition": {"equals": "required"}}},
		"tender_strategy": {"trigger": {"kind": "key_field", "value": "lots", "condition": {"equals": 3}}},
		"subcontractor_procurement": {"trigger": {"kind": "key_field", "value": "flag", "condition": {"equals": null}}},
		"vendor_bid_evaluation": {"trigger": {"kind": "key_field", "value": "bond", "condition": "required"}},
		"post_bid_award": {"trigger": {"kind": "document_role", "value": "bond"}},
		"generic": {}
	}}}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"bid_no_bid", "expression_of_interest", "prequalification"}, p.StageTypesTriggeredByField("bond", "anything"),
		"with no condition, or an empty one, the field being found is the trigger; an unreadable condition is never met")
	assert.Equal(t, []string{"bid_no_bid", "bid_preparation", "expression_of_interest", "prequalification"}, p.StageTypesTriggeredByField("bond", "required"),
		"an equals condition is met by the value it names")
	assert.Equal(t, []string{"tender_strategy"}, p.StageTypesTriggeredByField("lots", 3), "a number compares as JSON does, whatever its Go type")
	assert.Equal(t, []string{"tender_strategy"}, p.StageTypesTriggeredByField("lots", 3.0))
	assert.Empty(t, p.StageTypesTriggeredByField("lots", "3"), "a string is not the number")
	assert.Equal(t, []string{"subcontractor_procurement"}, p.StageTypesTriggeredByField("flag", nil), "equals null is met by a null value")
	assert.Empty(t, p.StageTypesTriggeredByField("flag", false))
	assert.Empty(t, p.StageTypesTriggeredByField("", "required"), "an empty field names no trigger")
	assert.Empty(t, p.StageTypesTriggeredByField("lots", func() {}), "a value that is no JSON is no match for an equals condition")
}

func TestAConditionWithNoEqualsIsUnreadableUnlessEmpty(t *testing.T) {
	p, err := Parse([]byte(`{"intake_flow": {"stage_types": {
		"bid_no_bid": {"trigger": {"kind": "key_field", "value": "bond", "condition": {"equal": "required"}}},
		"prequalification": {"trigger": {"kind": "key_field", "value": "bond", "condition": {}}}
	}}}`))
	require.NoError(t, err)

	assert.Equal(t, []string{"prequalification"}, p.StageTypesTriggeredByField("bond", "required"), "§7.1.34 rule 1")
}

func TestParseFailures(t *testing.T) {
	_, err := Parse([]byte(`{`))
	assert.Error(t, err)
	_, err = Parse([]byte(`{"classification_rules":{"structures":[1]}}`))
	assert.Error(t, err, "a structure is a string or an object")
}

func TestHasRole(t *testing.T) {
	p, _ := Parse([]byte(sample))
	assert.True(t, p.HasRole("boq"))
	assert.False(t, p.HasRole("nope"))
}

func TestRoleFor(t *testing.T) {
	p, _ := Parse([]byte(sample))
	tests := []struct {
		name, file, media, want string
		ok                      bool
	}{
		{"glob is case-insensitive and an empty media type matches any", "boq_final.XLSX", "application/x", "boq", true},
		{"first matching rule wins", "tender.pdf", "application/pdf", "itt", true},
		{"media type mismatch falls to the next rule", "tender.pdf", "text/plain", "drawings", true},
		{"no rule matches", "notes.txt", "text/plain", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := p.RoleFor(tt.file, tt.media)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.ok, ok)
		})
	}
}

func TestExpectedRoles(t *testing.T) {
	p, _ := Parse([]byte(sample))
	assert.Equal(t, []string{"itt", "boq"}, p.ExpectedRoles("public"))
	assert.Empty(t, p.ExpectedRoles("private"))
	assert.Empty(t, p.ExpectedRoles("none"))
}

func TestRequiredFacts(t *testing.T) {
	p, err := Parse([]byte(`{"version":"v1","required_facts":{"compliance":["retention","bond"]}}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"retention", "bond"}, p.RequiredFacts("compliance"))
	assert.Empty(t, p.RequiredFacts("descriptive"), "a Section type with no required facts raises nothing (§7.3.20 step 14)")
}

func TestSchema(t *testing.T) {
	p, _ := Parse([]byte(sample))
	s, ok := p.Schema("std")
	require.True(t, ok)
	assert.True(t, s.Fields[0].GapOnMissing)
	assert.Equal(t, "returnables", s.Fields[1].Group)
	assert.True(t, s.Fields[1].Conditional)
	_, ok = p.Schema("none")
	assert.False(t, ok)
}

func TestHasRegimeAndStructure(t *testing.T) {
	p, _ := Parse([]byte(sample))
	assert.True(t, p.HasRegime("public"))
	assert.True(t, p.HasRegime("private"), "a regime may be a bare key")
	assert.False(t, p.HasRegime("none"))
	assert.True(t, p.HasStructure("single"))
	assert.True(t, p.HasStructure("lots"), "a structure may be an object with a key")
	assert.False(t, p.HasStructure("none"))
}

func TestDateFieldsAndExtractionSchema(t *testing.T) {
	p, err := Parse([]byte(`{"version":"3","fact_keys":{"submission_deadline":"closing_date",
		"offer_validity":{"field_key":"validity"},"submission_envelopes":"two_envelope_mode","bad":{}},
		"extraction_schemas":{"tender_kti":{"fields":[{"field_key":"bid_bond","group":"returnables","gap_on_missing":true}]}}}`))
	require.NoError(t, err)
	got := p.DateFields()
	assert.Equal(t, "closing_date", got["submission_deadline"])
	assert.Equal(t, "validity", got["offer_validity"])
	assert.NotContains(t, got, "bad")
	s, ok := p.ExtractionSchema("tender_kti")
	require.True(t, ok)
	assert.Equal(t, "returnables", s.Fields[0].Group)
	_, ok = p.ExtractionSchema("other")
	assert.False(t, ok)
	ref, ok := p.ExtractionSchemaRef()
	assert.True(t, ok)
	assert.Equal(t, "tender_kti", ref)
	_, ok = Profile{}.ExtractionSchemaRef()
	assert.False(t, ok, "a profile with no extraction schema")
}
