package commercial

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

var pkgSources = Sources{
	DeliverableKeys: map[string]bool{"technical_proposal": true, "price_schedule": true, "forms": true},
	DocumentRoles:   map[string]bool{"compiled_offer": true},
}

const platformMax = int64(4 << 30)

func i64(n int64) *int64 { return &n }

func rulesPath(t *testing.T, err error) string {
	t.Helper()
	var e *errcode.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, "PACKAGING_RULES_INVALID", e.Code.Name())
	p, _ := e.Extensions["path"].(string)
	return p
}

func TestPackagingRulesValidate(t *testing.T) {
	deep := strings.Repeat("a/", 8) + "a"
	level := strings.Repeat("a", 100)
	atLimit := strings.Join([]string{level, level, level, level, level, level, level, strings.Repeat("a", 93)}, "/")
	overLimit := strings.Join([]string{level, level, level, level, level, level, level, level}, "/")
	cases := []struct {
		name  string
		rules PackagingRules
		path  string
	}{
		{"an empty rule set", PackagingRules{}, ""},
		{"a full rule set", PackagingRules{
			Entries:       []RuleEntry{{Source: "deliverable:technical_proposal", Folder: "Technical/Part 1", FileName: "{client_reference}-{n}", Format: FormatPDFA}},
			MaxFileBytes:  i64(MinPackageBytes),
			RequiredForms: []RequiredForm{{FormKey: "form_a", Title: "Form A", Source: "deliverable:forms"}},
		}, ""},
		{"an unknown source", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:nope"}}}, "rules.entries[0].source"},
		{"a source of no known kind", PackagingRules{Entries: []RuleEntry{{Source: "file:x"}}}, "rules.entries[0].source"},
		{"a folder with ..", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: "a/../b"}}}, "rules.entries[0].folder"},
		{"a ninth folder level", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: deep}}}, "rules.entries[0].folder"},
		{"a folder of 800 characters", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: atLimit}}}, ""},
		{"a folder of 807 characters", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: overLimit}}}, "rules.entries[0].folder"},
		{"a leading slash", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: "/a"}}}, "rules.entries[0].folder"},
		{"an empty folder level", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: "a//b"}}}, "rules.entries[0].folder"},
		{"a forbidden folder character", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: "a|b"}}}, "rules.entries[0].folder"},
		{"an unknown template token", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", FileName: "{title}"}}}, "rules.entries[0].file_name"},
		{"a tender reference, which a Tender does not have", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", FileName: "{tender_reference}-{n}"}}}, "rules.entries[0].file_name"},
		{"a slash in a template", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", FileName: "{n}/x"}}}, "rules.entries[0].file_name"},
		{"an over-long template", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", FileName: strings.Repeat("a", 151)}}}, "rules.entries[0].file_name"},
		{"a format outside the list", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Format: "docx"}}}, "rules.entries[0].format"},
		{"a file limit below 1 MiB", PackagingRules{MaxFileBytes: i64(MinPackageBytes - 1)}, "rules.max_file_bytes"},
		{"a package limit above the ceiling", PackagingRules{MaxPackageBytes: i64(platformMax + 1)}, "rules.max_package_bytes"},
		{"a form key out of shape", PackagingRules{RequiredForms: []RequiredForm{{FormKey: "Form A", Title: "t", Source: "deliverable:forms"}}}, "rules.required_forms[0].form_key"},
		{"a form with no title", PackagingRules{RequiredForms: []RequiredForm{{FormKey: "a", Source: "deliverable:forms"}}}, "rules.required_forms[0].title"},
		{"a form title of 200 characters", PackagingRules{RequiredForms: []RequiredForm{{FormKey: "a", Title: strings.Repeat("ب", 200), Source: "deliverable:forms"}}}, ""},
		{"a form title of 201 characters", PackagingRules{RequiredForms: []RequiredForm{{FormKey: "a", Title: strings.Repeat("t", 201), Source: "deliverable:forms"}}}, "rules.required_forms[0].title"},
		{"a form key of 65 characters", PackagingRules{RequiredForms: []RequiredForm{{FormKey: strings.Repeat("a", 65), Title: "t", Source: "deliverable:forms"}}}, "rules.required_forms[0].form_key"},
		{"a form of an unknown source", PackagingRules{RequiredForms: []RequiredForm{{FormKey: "a", Title: "t", Source: "document_role:x"}}}, "rules.required_forms[0].source"},
		{"over 200 entries", PackagingRules{Entries: make([]RuleEntry, 201)}, "rules.entries"},
		{"over 50 forms", PackagingRules{RequiredForms: make([]RequiredForm, 51)}, "rules.required_forms"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.rules.Validate(pkgSources, platformMax)
			if c.path == "" {
				assert.NoError(t, err)
				return
			}
			assert.Equal(t, c.path, rulesPath(t, err))
		})
	}

	both := PackagingRules{MaxFileBytes: i64(1), MaxPackageBytes: i64(1)}
	for range 100 {
		require.Equal(t, "rules.max_file_bytes", rulesPath(t, both.Validate(pkgSources, platformMax)), "the field named does not vary")
	}
}

func TestParseRules(t *testing.T) {
	r, err := ParseRules([]byte(`{"entries":[{"source":"deliverable:forms","format":"pdf"}],"max_file_bytes":2097152}`))
	require.NoError(t, err)
	assert.Equal(t, FormatPDF, r.Entries[0].Format)
	assert.EqualValues(t, 2097152, *r.MaxFileBytes)

	_, err = ParseRules([]byte(`{"entries":[],"colour":"red"}`))
	assert.Equal(t, "rules", rulesPath(t, err), "a field outside the schema is refused")
	_, err = ParseRules([]byte(`[]`))
	assert.Equal(t, "rules", rulesPath(t, err))
}

func TestPackagingRulesCanonical(t *testing.T) {
	a := PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Format: FormatPDF}}}
	rawA, hashA := a.Canonical()
	back, err := ParseRules(rawA)
	require.NoError(t, err)
	_, hashBack := back.Canonical()
	assert.Equal(t, hashA, hashBack, "the canonical form reads back to the same hash")
	assert.Len(t, hashA, 64)
	_, other := PackagingRules{}.Canonical()
	assert.NotEqual(t, hashA, other)
}

func file(key, title, name string) File {
	return File{Kind: SourceNativeFile, ID: uuid.New(), DeliverableKey: key, DeliverableTitle: title, OriginalName: name, PDF: strings.HasSuffix(name, ".pdf")}
}

func TestPlace(t *testing.T) {
	v := NameValues{ClientReference: "C/9"}
	sealed := File{Kind: SourceArtifact, ID: uuid.New(), DeliverableKey: "technical_proposal", DeliverableTitle: "Technical Proposal", Role: "compiled_offer",
		OriginalName: "Technical Proposal.pdf", PDF: true, Sealed: true}
	cases := []struct {
		name    string
		rules   PackagingRules
		files   []File
		paths   []string
		convert []bool
		renamed []bool
	}{
		{"no entry goes to the Deliverable folder with its original name", PackagingRules{},
			[]File{file("forms", "Forms", "a.xlsx")}, []string{"Forms/a.xlsx"}, []bool{false}, []bool{false}},
		{"each token", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Folder: "Pack/Part 1", FileName: "{client_reference}_{source_title}_{original_name}_{n}"}}},
			[]File{file("forms", "Forms", "a.xlsx")}, []string{"Pack/Part 1/C_9_Forms_a_1.xlsx"}, []bool{false}, []bool{false}},
		{"two files that resolve to one path", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", FileName: "form"}}},
			[]File{file("forms", "Forms", "a.xlsx"), file("forms", "Forms", "b.xlsx"), file("forms", "Forms", "c.xlsx")},
			[]string{"Forms/form.xlsx", "Forms/form-2.xlsx", "Forms/form-3.xlsx"}, []bool{false, false, false}, []bool{false, true, true}},
		{"a pdf rule converts a spreadsheet and keeps a pdf", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:forms", Format: FormatPDF}}},
			[]File{file("forms", "Forms", "a.xlsx"), file("forms", "Forms", "b.pdf")}, []string{"Forms/a.pdf", "Forms/b.pdf"}, []bool{true, false}, []bool{false, false}},
		{"a pdf_a rule converts a sealed artifact, which is never PDF/A", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:technical_proposal", Format: FormatPDFA}}},
			[]File{sealed}, []string{"Technical Proposal/Technical Proposal.pdf"}, []bool{true}, []bool{false}},
		{"a pdf rule leaves a sealed artifact", PackagingRules{Entries: []RuleEntry{{Source: "deliverable:technical_proposal", Format: FormatPDF}}},
			[]File{sealed}, []string{"Technical Proposal/Technical Proposal.pdf"}, []bool{false}, []bool{false}},
		{"a document role entry", PackagingRules{Entries: []RuleEntry{{Source: "document_role:compiled_offer", Folder: "Offer"}}},
			[]File{sealed}, []string{"Offer/Technical Proposal.pdf"}, []bool{false}, []bool{false}},
		{"a name from a person is made safe", PackagingRules{},
			[]File{file("forms", "A/B:C", "../x?.xlsx")}, []string{"A_B_C/__x_.xlsx"}, []bool{false}, []bool{false}},
		{"names that differ only in case collide", PackagingRules{},
			[]File{file("forms", "Forms", "a.xlsx"), file("forms", "Forms", "A.xlsx")}, []string{"Forms/a.xlsx", "Forms/A-2.xlsx"}, []bool{false, false}, []bool{false, true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.rules.Place(c.files, v)
			require.Len(t, got, len(c.files))
			for i, p := range got {
				assert.Equal(t, c.paths[i], p.Path)
				assert.Equal(t, c.convert[i], p.Convert, "conversion of %s", p.Path)
				assert.Equal(t, c.renamed[i], p.Renamed, "rename of %s", p.Path)
			}
		})
	}
}

func TestFileAndFormChecks(t *testing.T) {
	rules := PackagingRules{
		Entries:       []RuleEntry{{Source: "deliverable:forms", Folder: "F", FileName: "x", Format: FormatPDF}},
		MaxFileBytes:  i64(MinPackageBytes),
		RequiredForms: []RequiredForm{{FormKey: "form_a", Title: "A", Source: "deliverable:forms"}, {FormKey: "form_b", Title: "B", Source: "deliverable:price_schedule"}},
	}
	placed := rules.Place([]File{file("forms", "Forms", "a.xlsx"), file("forms", "Forms", "b.xlsx")}, NameValues{})
	first := rules.FileChecks(placed[0], MinPackageBytes, FileOutcome{Included: true})
	assert.Equal(t, []Check{
		{RuleKind: RuleFileName, Path: "F/x.pdf", Passed: true},
		{RuleKind: RuleFolder, Path: "F/x.pdf", Passed: true},
		{RuleKind: RuleFormat, Path: "F/x.pdf", Passed: true},
		{RuleKind: RuleFileSize, Path: "F/x.pdf", Passed: true},
	}, first)

	second := rules.FileChecks(placed[1], MinPackageBytes+1, FileOutcome{Included: false, Reason: "the conversion failed"})
	assert.Equal(t, "renamed to avoid a name already in the package", second[0].Reason)
	assert.True(t, second[0].Passed, "a rename is recorded, not failed")
	assert.False(t, second[2].Passed)
	assert.Equal(t, "the conversion failed", second[2].Reason)
	assert.False(t, second[3].Passed, "a file over its limit fails its size check")
	assert.Equal(t, 2, FailedChecks(second))

	forms := rules.FormChecks(placed[:1])
	assert.Equal(t, []Check{
		{RuleKind: RuleRequiredForm, FormKey: "form_a", Path: "F/x.pdf", Passed: true},
		{RuleKind: RuleRequiredForm, FormKey: "form_b", Passed: false, Reason: "no file of the source deliverable:price_schedule is in the package"},
	}, forms)
	assert.Empty(t, PackagingRules{}.SizeCheck(1<<40), "no package limit, no result")
	over := PackagingRules{MaxPackageBytes: i64(MinPackageBytes)}.SizeCheck(MinPackageBytes + 1)
	assert.False(t, over[0].Passed)
	assert.True(t, PackagingRules{MaxPackageBytes: i64(MinPackageBytes)}.SizeCheck(MinPackageBytes)[0].Passed)
}

func TestSourcesAndTemplateHelpers(t *testing.T) {
	for source, want := range map[string]bool{
		"deliverable:forms": true, "document_role:compiled_offer": true, "document_role:nope": false, "plain": false, "other:forms": false,
	} {
		assert.Equal(t, want, pkgSources.Has(source), source)
	}
	for tmpl, want := range map[string]string{
		"{original_name}":        "",
		strings.Repeat("a", 151): "is longer than 150 characters",
		"{bogus}":                "holds the token {bogus}, which is not one of the four",
		"a{b":                    "holds an unmatched brace",
		"a/b":                    "holds a slash or ..",
		"a?b":                    "holds a character a file system refuses",
	} {
		assert.Equal(t, want, templateProblem(tmpl), tmpl)
	}
	assert.Equal(t, "a.pdf", joinPath("", "a", ".pdf"))
	assert.Equal(t, "f/a.pdf", joinPath("f", "a", ".pdf"))
	f := File{DeliverableTitle: "Title"}
	assert.Equal(t, "C-Title-base-3", expand("{client_reference}-{source_title}-{original_name}-{n}", f, "base", 3, NameValues{ClientReference: "C"}))
	assert.Equal(t, "file", safeName(".", ""))
	assert.Equal(t, "folder", safeName(" . ", "folder"))
	assert.Len(t, []rune(safeName(strings.Repeat("é", 300), "file")), 100)
}

func TestPDFDetection(t *testing.T) {
	assert.True(t, IsPDF([]byte("%PDF-1.7 ...")))
	assert.False(t, IsPDF([]byte("PK\x03\x04")))
	assert.True(t, IsPDFA([]byte("%PDF-1.7 <pdfaid:part>2</pdfaid:part>")))
	assert.False(t, IsPDFA([]byte("%PDF-1.7 plain")))
	assert.False(t, IsPDFA([]byte("pdfaid:part but no header")))
}

func TestPackageKeysAndFacts(t *testing.T) {
	tenant, id := uuid.New(), uuid.New()
	assert.Equal(t, "tenants/"+tenant.String()+"/packages/"+id.String()+"/package.zip", ArchiveKey(tenant, id))
	assert.Equal(t, "tenants/"+tenant.String()+"/packages/"+id.String()+"/converted/3", ConvertedKey(tenant, id, 3))

	archive := "k"
	p := SubmissionPackage{ID: id, Kind: "main_offer", RulesHash: "r", ObjectKey: &archive, Manifest: []ManifestEntry{{ConvertedKey: "c1"}, {}}}
	assert.Equal(t, []string{"k", "c1"}, p.ObjectKeys())
	facts := PackageFacts(p, "h", 2)
	assert.Nil(t, facts["envelope"])
	env := "technical"
	p.Envelope = &env
	assert.Equal(t, "technical", PackageFacts(p, "h", 0)["envelope"])
	raw, err := json.Marshal(RulesFacts(id, "x"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "rules_hash")
}

func TestPackagingEvidenceShapesHoldTheirDocumentedFields(t *testing.T) {
	for entryType, want := range map[string][]string{
		EntryPackagingRulesChanged:      {"tender_id", "rules_hash"},
		EntrySubmissionPackageAssembled: {"package_id", "kind", "envelope", "rules_hash", "package_hash", "failed_check_count"},
		EntryPricingHandoffMoved:        {"handoff_id", "from_state", "to_state"},
	} {
		got, ok := evidence.Shape(entryType)
		require.True(t, ok, entryType)
		assert.ElementsMatch(t, want, got, entryType)
	}
}
