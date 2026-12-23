// Package profile holds the resolved Domain Profile of the tender domain (LLD §16.12).
package profile

import (
	"encoding/json"
	"path"
	"reflect"
	"slices"
	"strings"
)

type Profile struct {
	Version string
	body    body
	raw     json.RawMessage
}

type body struct {
	Version  string `json:"version"`
	Taxonomy struct {
		DocumentRoles    []string `json:"document_roles"`
		VendorIssueRoles []string `json:"vendor_issue_roles"`
	} `json:"taxonomy"`
	ClassificationRules struct {
		Regimes    []Regime   `json:"regimes"`
		Structures []keyed    `json:"structures"`
		FileRules  []FileRule `json:"file_rules"`
	} `json:"classification_rules"`
	ExtractionSchemas map[string]Schema `json:"extraction_schemas"`
	FactKeys          json.RawMessage   `json:"fact_keys"`
	IntakeFlow        struct {
		StageTypes    map[string]StageType `json:"stage_types"`
		ResponseNodes map[string]string    `json:"response_nodes"`
		// SubmissionNodes maps the key of a connector send step to the Submission kind it records (§7.4.17).
		SubmissionNodes map[string]string `json:"submission_nodes"`
	} `json:"intake_flow"`
	Compliance struct {
		RiskRules *RiskRules `json:"risk_rules"`
	} `json:"compliance"`
	OutlineSkeletons map[string]Skeleton   `json:"outline_skeletons"`
	RequiredFacts    map[string][]string   `json:"required_facts"`
	Approvals        map[string][]Approver `json:"approvals"`

	RenderingTemplates struct {
		Templates []RenderingTemplate `json:"templates"`
		Defaults  map[string]string   `json:"defaults"`
	} `json:"rendering_templates"`
}

// RenderingTemplate is one version of a company's Word template. The file itself is read by its id and version (§16.12).
type RenderingTemplate struct {
	ID      string `json:"template_id"`
	Version string `json:"version"`
	Name    string `json:"name"`
	SHA256  string `json:"sha256"`
}

type Regime struct {
	Key           string   `json:"key"`
	ExpectedRoles []string `json:"expected_roles"`
}

type FileRule struct {
	Pattern   string `json:"pattern"`
	MediaType string `json:"media_type"`
	Role      string `json:"role"`
}

type Schema struct {
	Fields []SchemaField `json:"fields"`
}

type SchemaField struct {
	FieldKey     string `json:"field_key"`
	Group        string `json:"group"`
	Conditional  bool   `json:"conditional"`
	GapOnMissing bool   `json:"gap_on_missing"`
}

type StageType struct {
	Deliverables     []Deliverable     `json:"deliverables"`
	DeliverableRoles map[string]string `json:"deliverable_roles"`
	Trigger          Trigger           `json:"trigger"`
	StepOutcomes     []StepOutcome     `json:"step_outcomes"`
}

type Deliverable struct {
	Key                     string            `json:"key"`
	Title                   string            `json:"title"`
	OwningDepartment        string            `json:"owning_department"`
	ContributingDepartments []string          `json:"contributing_departments"`
	Eligibility             json.RawMessage   `json:"eligibility"`
	Regimes                 []string          `json:"regimes"`
	Skeletons               map[string]string `json:"skeletons"`
	AskParticipation        bool              `json:"ask_participation"`
}

type Trigger struct {
	Kind      string          `json:"kind"`
	Value     string          `json:"value"`
	Condition json.RawMessage `json:"condition"`
}

type StepOutcome struct {
	Outcome string `json:"outcome"`
}

type Skeleton struct {
	Entries []SkeletonEntry `json:"entries"`
}

type SkeletonEntry struct {
	EntryKey     string   `json:"entry_key"`
	Title        string   `json:"title"`
	Position     int      `json:"position"`
	SectionType  string   `json:"section_type"`
	Tiers        []string `json:"tiers"`
	Mandatory    bool     `json:"mandatory"`
	Dependencies []string `json:"dependencies"`
}

type Approver struct {
	DepartmentID string `json:"department_id"`
	RoleLevel    string `json:"role_level"`
	StageType    string `json:"stage_type"`
}

// keyed reads a key given as a bare string or as an object with a key field.
type keyed string

func (k *keyed) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*k = keyed(s)
		return nil
	}
	var o struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	*k = keyed(o.Key)
	return nil
}

func (r *Regime) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*r = Regime{Key: s}
		return nil
	}
	type plain Regime
	return json.Unmarshal(b, (*plain)(r))
}

// Parse reads the whole body of a profile answer and keeps it whole for fields modelled later.
func Parse(raw []byte) (Profile, error) {
	var b body
	if err := json.Unmarshal(raw, &b); err != nil {
		return Profile{}, err
	}
	return Profile{Version: b.Version, body: b, raw: append(json.RawMessage(nil), raw...)}, nil
}

// Raw is the whole body, for fields not modelled here.
func (p Profile) Raw() json.RawMessage { return p.raw }

func (p Profile) DocumentRoles() []string { return p.body.Taxonomy.DocumentRoles }

// DefaultVendorIssueRole is the one role taken when a profile carries no taxonomy.vendor_issue_roles.
const DefaultVendorIssueRole = "addendum"

// VendorIssueRoles are the document roles of client addenda and clarifications (§7.5.6 step 1).
func (p Profile) VendorIssueRoles() []string {
	if len(p.body.Taxonomy.VendorIssueRoles) == 0 {
		return []string{DefaultVendorIssueRole}
	}
	return p.body.Taxonomy.VendorIssueRoles
}

func (p Profile) Regimes() []Regime { return p.body.ClassificationRules.Regimes }

func (p Profile) FileRules() []FileRule { return p.body.ClassificationRules.FileRules }

func (p Profile) FactKeys() json.RawMessage { return p.body.FactKeys }

// DateFields maps each date kind of fact_keys to its field key. An entry is the field key itself
// or an object with a field_key.
func (p Profile) DateFields() map[string]string {
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(p.body.FactKeys, &raw)
	out := map[string]string{}
	for kind, v := range raw {
		var key string
		if json.Unmarshal(v, &key) != nil {
			var obj struct {
				FieldKey string `json:"field_key"`
			}
			_ = json.Unmarshal(v, &obj)
			key = obj.FieldKey
		}
		if key != "" {
			out[kind] = key
		}
	}
	return out
}

// ExtractionSchemaRef is the key of the profile's extraction schema, the first in key order when there are several.
func (p Profile) ExtractionSchemaRef() (string, bool) {
	keys := make([]string, 0, len(p.body.ExtractionSchemas))
	for k := range p.body.ExtractionSchemas {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return "", false
	}
	slices.Sort(keys)
	return keys[0], true
}

// ExtractionSchema returns one entry of extraction_schemas.
func (p Profile) ExtractionSchema(ref string) (Schema, bool) {
	s, ok := p.body.ExtractionSchemas[ref]
	return s, ok
}

func (p Profile) StageType(stageType string) (StageType, bool) {
	st, ok := p.body.IntakeFlow.StageTypes[stageType]
	return st, ok
}

// StageTypes lists the profile's stage types in key order.
func (p Profile) StageTypes() []StageType {
	keys := make([]string, 0, len(p.body.IntakeFlow.StageTypes))
	for k := range p.body.IntakeFlow.StageTypes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]StageType, len(keys))
	for i, k := range keys {
		out[i] = p.body.IntakeFlow.StageTypes[k]
	}
	return out
}

// The trigger kinds of a stage type (§7.1.34).
const (
	TriggerDocumentRole = "document_role"
	TriggerKeyField     = "key_field"
	TriggerDecision     = "decision"
)

// StageTypesTriggeredByRole lists the keys of the stage types whose trigger is the document role, in key order.
func (p Profile) StageTypesTriggeredByRole(role string) []string {
	return p.stageTypesWhere(role != "", func(t Trigger) bool { return t.Kind == TriggerDocumentRole && t.Value == role })
}

// StageTypesTriggeredByDecision lists the keys of the stage types whose trigger is a sealed decision of the kind, in key order.
func (p Profile) StageTypesTriggeredByDecision(kind string) []string {
	return p.stageTypesWhere(kind != "", func(t Trigger) bool { return t.Kind == TriggerDecision && t.Value == kind })
}

// StageTypesTriggeredByField lists the keys of the stage types whose trigger is the Key Tender Information field, in key
// order, for a field extracted with outcome found and the interpreted value. A trigger with no condition is met by the
// field being found. A condition {"equals": <json value>} is met when the value equals it.
func (p Profile) StageTypesTriggeredByField(field string, value any) []string {
	return p.stageTypesWhere(field != "", func(t Trigger) bool {
		return t.Kind == TriggerKeyField && t.Value == field && t.conditionMet(value)
	})
}

func (p Profile) stageTypesWhere(named bool, match func(Trigger) bool) []string {
	var out []string
	for k, st := range p.body.IntakeFlow.StageTypes {
		if named && match(st.Trigger) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// conditionMet reads the condition of a key_field trigger against a found field's value; a condition that cannot be
// read is never met.
func (t Trigger) conditionMet(value any) bool {
	if len(t.Condition) == 0 || string(t.Condition) == "null" {
		return true
	}
	var c map[string]json.RawMessage
	if json.Unmarshal(t.Condition, &c) != nil {
		return false
	}
	equals, ok := c["equals"]
	if !ok {
		return len(c) == 0
	}
	var want, got any
	b, err := json.Marshal(value)
	if err != nil || json.Unmarshal(equals, &want) != nil || json.Unmarshal(b, &got) != nil {
		return false
	}
	return reflect.DeepEqual(want, got)
}

func (p Profile) Skeleton(key string) (Skeleton, bool) {
	s, ok := p.body.OutlineSkeletons[key]
	return s, ok
}

// RequiredFacts are the fact keys a Section of the type must name (§7.3.20 step 14).
func (p Profile) RequiredFacts(sectionType string) []string { return p.body.RequiredFacts[sectionType] }

// RenderingTemplate is the company's default template of a Deliverable key. named is false when the company has none; a
// default that names no template of the profile is named with an empty RenderingTemplate (§2.9.5).
func (p Profile) RenderingTemplate(deliverableKey string) (t RenderingTemplate, named bool) {
	id, named := p.body.RenderingTemplates.Defaults[deliverableKey]
	for _, t := range p.body.RenderingTemplates.Templates {
		if named && t.ID == id {
			return t, true
		}
	}
	return RenderingTemplate{}, named
}

func (p Profile) Approvals(decisionKind string) []Approver { return p.body.Approvals[decisionKind] }

func (p Profile) HasRole(key string) bool {
	for _, r := range p.body.Taxonomy.DocumentRoles {
		if r == key {
			return true
		}
	}
	return false
}

// RoleFor applies the file rules in order and the first match wins (LLD §16.12). A
// pattern is a case-insensitive glob on the file name, and an empty media type
// matches any type.
func (p Profile) RoleFor(fileName, mediaType string) (string, bool) {
	name := strings.ToLower(fileName)
	for _, r := range p.body.ClassificationRules.FileRules {
		if ok, _ := path.Match(strings.ToLower(r.Pattern), name); !ok {
			continue
		}
		if r.MediaType == "" || strings.EqualFold(r.MediaType, mediaType) {
			return r.Role, true
		}
	}
	return "", false
}

func (p Profile) ExpectedRoles(regime string) []string {
	for _, r := range p.body.ClassificationRules.Regimes {
		if r.Key == regime {
			return r.ExpectedRoles
		}
	}
	return nil
}

func (p Profile) Schema(ref string) (Schema, bool) {
	s, ok := p.body.ExtractionSchemas[ref]
	return s, ok
}

func (p Profile) HasRegime(key string) bool {
	for _, r := range p.body.ClassificationRules.Regimes {
		if r.Key == key {
			return true
		}
	}
	return false
}

func (p Profile) HasStructure(key string) bool {
	for _, s := range p.body.ClassificationRules.Structures {
		if string(s) == key {
			return true
		}
	}
	return false
}
