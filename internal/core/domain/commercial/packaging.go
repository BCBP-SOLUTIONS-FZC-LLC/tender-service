package commercial

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// Evidence entries of Client Packaging (§2.13.9 item 14).
const (
	EntryPackagingRulesChanged      = "PackagingRulesChanged"
	EntrySubmissionPackageAssembled = "SubmissionPackageAssembled"
)

func init() {
	evidence.RegisterShape(EntryPackagingRulesChanged, "tender_id", "rules_hash")
	evidence.RegisterShape(EntrySubmissionPackageAssembled, "package_id", "kind", "envelope", "rules_hash", "package_hash", "failed_check_count")
}

// Where the rule set in force came from (§7.4.24 item 6).
const (
	RulesFromTender = "tender"
	RulesFromClient = "client"
	RulesFromNone   = "none"
)

// A package's states (§2.13.9) and the formats a rule requires.
const (
	PackageAssembling  = "assembling"
	PackageAssembled   = "assembled"
	PackageFailed      = "failed"
	PackageSuperseded  = "superseded"
	FormatOriginal     = "original"
	FormatPDF          = "pdf"
	FormatPDFA         = "pdf_a"
	SourceArtifact     = "artifact"
	SourceNativeFile   = "native_file"
	FailConverter      = "converter_unavailable"
	FailObjectStore    = "object_store_unavailable"
	FailLimitExceeded  = "limit_exceeded"
	FailSourceUnread   = "source_unreadable"
	RuleFileName       = "file_name"
	RuleFolder         = "folder"
	RuleFileSize       = "file_size"
	RulePackageSize    = "package_size"
	RuleFormat         = "format"
	RuleRequiredForm   = "required_form"
	MinPackageBytes    = 1 << 20
	maxRuleEntries     = 200
	maxRequiredForms   = 50
	maxFolderLevels    = 8
	maxFolderLevelRune = 100
	maxFolderRunes     = 800
	maxTemplateRunes   = 150
)

// TableArtifact names a sealed artifact's data key in the key service's context, as the Sealing module wrapped it.
const TableArtifact = "artifact"

// ErrPackageNotFound is a package no row names for the Tender.
var ErrPackageNotFound = errors.New("commercial: submission package not found")

// RuleEntry is the rule of one source: its file-name template, folder path and format (§2.13.9).
type RuleEntry struct {
	Source   string `json:"source"`
	Folder   string `json:"folder,omitempty"`
	FileName string `json:"file_name,omitempty"`
	Format   string `json:"format,omitempty"`
}

// RequiredForm is one of the client's own forms and the source that must supply it.
type RequiredForm struct {
	FormKey string `json:"form_key"`
	Title   string `json:"title"`
	Source  string `json:"source"`
}

// PackagingRules is a rule set. Its JSON is the spec's PackagingRules schema, which the Company Records Service's client
// rule set shares.
type PackagingRules struct {
	Entries         []RuleEntry    `json:"entries,omitempty"`
	MaxFileBytes    *int64         `json:"max_file_bytes,omitempty"`
	MaxPackageBytes *int64         `json:"max_package_bytes,omitempty"`
	RequiredForms   []RequiredForm `json:"required_forms,omitempty"`
}

// ParseRules reads a rule set and refuses a field the schema does not name.
func ParseRules(raw []byte) (PackagingRules, error) {
	var r PackagingRules
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, invalidRules("rules", err.Error())
	}
	return r, nil
}

// Canonical is the rule set as stored and its SHA-256 (§7.4.24 item 4). The JSON field order is fixed by the type.
func (r PackagingRules) Canonical() (json.RawMessage, string) {
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

// Sources are the sources the Domain Profile names: Deliverable keys and document roles (§7.4.24 item 3).
type Sources struct {
	DeliverableKeys map[string]bool
	DocumentRoles   map[string]bool
}

// Has reports whether the source, written deliverable:<key> or document_role:<role>, is one of them.
func (s Sources) Has(source string) bool {
	kind, name, ok := strings.Cut(source, ":")
	if !ok {
		return false
	}
	switch kind {
	case "deliverable":
		return s.DeliverableKeys[name]
	case "document_role":
		return s.DocumentRoles[name]
	}
	return false
}

var (
	sourceShape  = regexp.MustCompile(`^(deliverable|document_role):[a-z0-9_]{1,64}$`)
	formKeyShape = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	tokenShape   = regexp.MustCompile(`\{[^{}]*\}`)
	tokens       = []string{"{tender_reference}", "{client_reference}", "{source_title}", "{original_name}", "{n}"}
)

const forbiddenNameChars = "\\:*?\"<>|"

func invalidRules(path, why string) error {
	return errcode.New(errcode.PackagingRulesInvalid, why).With("path", path)
}

// Validate applies §7.4.24 item 3. The error names the offending path.
func (r PackagingRules) Validate(known Sources, platformMax int64) error {
	if len(r.Entries) > maxRuleEntries {
		return invalidRules("rules.entries", "holds more than 200 entries")
	}
	if len(r.RequiredForms) > maxRequiredForms {
		return invalidRules("rules.required_forms", "holds more than 50 forms")
	}
	for i, e := range r.Entries {
		at := fmt.Sprintf("rules.entries[%d]", i)
		if err := checkSource(at+".source", e.Source, known); err != nil {
			return err
		}
		if e.Folder != "" {
			if why := folderProblem(e.Folder); why != "" {
				return invalidRules(at+".folder", why)
			}
		}
		if e.FileName != "" {
			if why := templateProblem(e.FileName); why != "" {
				return invalidRules(at+".file_name", why)
			}
		}
		if !slices.Contains([]string{"", FormatOriginal, FormatPDF, FormatPDFA}, e.Format) {
			return invalidRules(at+".format", "is not original, pdf or pdf_a")
		}
	}
	for _, limit := range []struct {
		path  string
		value *int64
	}{{"rules.max_file_bytes", r.MaxFileBytes}, {"rules.max_package_bytes", r.MaxPackageBytes}} {
		if v := limit.value; v != nil && (*v < MinPackageBytes || *v > platformMax) {
			return invalidRules(limit.path, "is not between 1 MiB and the platform ceiling")
		}
	}
	for i, f := range r.RequiredForms {
		at := fmt.Sprintf("rules.required_forms[%d]", i)
		switch {
		case !formKeyShape.MatchString(f.FormKey):
			return invalidRules(at+".form_key", "is not 1 to 64 lower-case letters, digits or underscores")
		case f.Title == "" || utf8.RuneCountInString(f.Title) > 200:
			return invalidRules(at+".title", "is not 1 to 200 characters")
		}
		if err := checkSource(at+".source", f.Source, known); err != nil {
			return err
		}
	}
	return nil
}

func checkSource(at, source string, known Sources) error {
	if !sourceShape.MatchString(source) || !known.Has(source) {
		return invalidRules(at, "is not a Deliverable key or document role of the profile")
	}
	return nil
}

func hasForbidden(s string) bool {
	return strings.ContainsAny(s, forbiddenNameChars) || strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

func folderProblem(folder string) string {
	if utf8.RuneCountInString(folder) > maxFolderRunes {
		return "is longer than 800 characters"
	}
	if strings.HasPrefix(folder, "/") {
		return "starts with a slash"
	}
	levels := strings.Split(folder, "/")
	if len(levels) > maxFolderLevels {
		return "holds more than 8 levels"
	}
	for _, l := range levels {
		switch {
		case l == "" || utf8.RuneCountInString(l) > maxFolderLevelRune:
			return "holds a level that is not 1 to 100 characters"
		case strings.Contains(l, ".."):
			return "holds .."
		case hasForbidden(l):
			return "holds a character a file system refuses"
		}
	}
	return ""
}

func templateProblem(t string) string {
	if utf8.RuneCountInString(t) > maxTemplateRunes {
		return "is longer than 150 characters"
	}
	for _, tok := range tokenShape.FindAllString(t, -1) {
		if !slices.Contains(tokens, tok) {
			return "holds the token " + tok + ", which is not one of the five"
		}
	}
	literal := tokenShape.ReplaceAllString(t, "")
	switch {
	case strings.ContainsAny(literal, "{}"):
		return "holds an unmatched brace"
	case strings.Contains(literal, "/") || strings.Contains(literal, ".."):
		return "holds a slash or .."
	case hasForbidden(literal):
		return "holds a character a file system refuses"
	}
	return ""
}

// File is one source file a package may hold, read from its row before the job fetches its bytes (§7.4.26 step 1).
type File struct {
	Kind             string
	ID               uuid.UUID
	DeliverableKey   string
	DeliverableTitle string
	Role             string
	OriginalName     string
	Hash             string
	Size             int64
	PDF              bool
	PDFA             bool
	Sealed           bool
}

// NameValues are the tender-wide tokens of a name template.
type NameValues struct{ TenderReference, ClientReference string }

// Placed is a file at its place in the package (§7.4.26 step 2). Convert is true when the rule needs a format the bytes
// are not in. A sealed artifact is never PDF/A, because its signature would not survive a conversion.
type Placed struct {
	File    File
	Entry   *RuleEntry
	Format  string
	Convert bool
	Path    string
	Renamed bool
}

// Place resolves every file's path, in the order given. A source with no entry goes to a folder named after its
// Deliverable and keeps its original name; two files that resolve to one path take -2, -3 and onwards before the
// extension.
func (r PackagingRules) Place(files []File, v NameValues) []Placed {
	out := make([]Placed, 0, len(files))
	used := map[string]bool{}
	counts := map[string]int{}
	for _, f := range files {
		p := Placed{File: f, Format: FormatOriginal}
		p.Entry = r.entryFor(f)
		sourceKey := "-"
		if p.Entry != nil {
			sourceKey = p.Entry.Source
			if p.Entry.Format != "" {
				p.Format = p.Entry.Format
			}
		}
		counts[sourceKey]++
		p.Convert = needsConversion(f, p.Format)
		ext := path.Ext(f.OriginalName)
		if p.Convert {
			ext = ".pdf"
		}
		base := strings.TrimSuffix(f.OriginalName, path.Ext(f.OriginalName))
		folder, name := safeName(f.DeliverableTitle, f.DeliverableKey), safeName(base, "file")
		if p.Entry != nil {
			if p.Entry.Folder != "" {
				folder = safePath(p.Entry.Folder)
			}
			if p.Entry.FileName != "" {
				name = safeName(expand(p.Entry.FileName, f, base, counts[sourceKey], v), name)
			}
		}
		p.Path = joinPath(folder, name, ext)
		for n := 2; used[strings.ToLower(p.Path)]; n++ {
			p.Path, p.Renamed = joinPath(folder, name+"-"+strconv.Itoa(n), ext), true
		}
		used[strings.ToLower(p.Path)] = true
		out = append(out, p)
	}
	return out
}

func joinPath(folder, name, ext string) string {
	if folder == "" {
		return name + ext
	}
	return folder + "/" + name + ext
}

func needsConversion(f File, format string) bool {
	switch format {
	case FormatPDF:
		return !f.PDF
	case FormatPDFA:
		return !f.PDFA
	}
	return false
}

func (r PackagingRules) entryFor(f File) *RuleEntry {
	for _, source := range []string{"deliverable:" + f.DeliverableKey, "document_role:" + f.Role} {
		if f.Role == "" && strings.HasPrefix(source, "document_role:") {
			continue
		}
		for i := range r.Entries {
			if r.Entries[i].Source == source {
				return &r.Entries[i]
			}
		}
	}
	return nil
}

func expand(template string, f File, base string, n int, v NameValues) string {
	return tokenShape.ReplaceAllStringFunc(template, func(tok string) string {
		switch tok {
		case "{tender_reference}":
			return v.TenderReference
		case "{client_reference}":
			return v.ClientReference
		case "{source_title}":
			return f.DeliverableTitle
		case "{original_name}":
			return base
		case "{n}":
			return strconv.Itoa(n)
		}
		return ""
	})
}

// safeName makes one path component from text that came from a person: a forbidden character becomes an underscore, and
// a name that is empty or only dots takes the fallback.
func safeName(s, fallback string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || strings.ContainsRune(forbiddenNameChars, r) {
			return '_'
		}
		return r
	}, s)
	s = strings.TrimSpace(strings.ReplaceAll(s, "..", "_"))
	s = strings.Trim(s, ". ")
	if runes := []rune(s); len(runes) > 100 {
		s = string(runes[:100])
	}
	if s == "" {
		if fallback == "file" || fallback == "" {
			return "file"
		}
		return safeName(fallback, "file")
	}
	return s
}

func safePath(folder string) string {
	levels := strings.Split(folder, "/")
	for i, l := range levels {
		levels[i] = safeName(l, "folder")
	}
	return strings.Join(levels, "/")
}

// FileOutcome is what the job learned about one placed file: whether it is in the package, and why not.
type FileOutcome struct {
	Included bool
	Reason   string
}

// ManifestEntry is one file of the package (§5.2.4.6.5). ConvertedKey and ConvertedHash are set when the converted copy
// is what the package carries, beside the sealed original's hash.
type ManifestEntry struct {
	Path          string    `json:"path"`
	SourceKind    string    `json:"source_kind"`
	SourceID      uuid.UUID `json:"source_id"`
	SourceHash    string    `json:"source_hash"`
	Format        string    `json:"format"`
	Converted     bool      `json:"converted"`
	ConvertedKey  string    `json:"converted_key,omitempty"`
	ConvertedHash string    `json:"converted_hash,omitempty"`
	SizeBytes     int64     `json:"size_bytes"`
}

// Check is one result of a rule on a file (§2.13.9 item 6).
type Check struct {
	RuleKind string `json:"rule_kind"`
	Path     string `json:"path,omitempty"`
	FormKey  string `json:"form_key,omitempty"`
	Passed   bool   `json:"passed"`
	Reason   string `json:"reason,omitempty"`
}

// FailedChecks counts the checks that did not pass.
func FailedChecks(cs []Check) int {
	n := 0
	for _, c := range cs {
		if !c.Passed {
			n++
		}
	}
	return n
}

// FileChecks gives the rule results of one placed file after its bytes are known: one result per rule the file has, in
// the order name, folder, format, size (§7.4.26 steps 2 to 6). A file with a reason in the outcome is left out.
func (r PackagingRules) FileChecks(p Placed, size int64, o FileOutcome) []Check {
	var cs []Check
	if e := p.Entry; e != nil {
		if e.FileName != "" {
			c := Check{RuleKind: RuleFileName, Path: p.Path, Passed: true}
			if p.Renamed {
				c.Reason = "renamed to avoid a name already in the package"
			}
			cs = append(cs, c)
		}
		if e.Folder != "" {
			cs = append(cs, Check{RuleKind: RuleFolder, Path: p.Path, Passed: true})
		}
		if e.Format != "" {
			cs = append(cs, Check{RuleKind: RuleFormat, Path: p.Path, Passed: o.Included, Reason: o.Reason})
		}
	}
	if r.MaxFileBytes != nil {
		c := Check{RuleKind: RuleFileSize, Path: p.Path, Passed: size <= *r.MaxFileBytes}
		if !c.Passed {
			c.Reason = "the file is larger than the largest file the client accepts"
		}
		cs = append(cs, c)
	}
	return cs
}

// FormChecks gives one result per required client form: it passes when a file of its source is in the package.
func (r PackagingRules) FormChecks(included []Placed) []Check {
	cs := make([]Check, 0, len(r.RequiredForms))
	for _, f := range r.RequiredForms {
		c := Check{RuleKind: RuleRequiredForm, FormKey: f.FormKey}
		for _, p := range included {
			if sourceOf(p.File, f.Source) {
				c.Passed, c.Path = true, p.Path
				break
			}
		}
		if !c.Passed {
			c.Reason = "no file of the source " + f.Source + " is in the package"
		}
		cs = append(cs, c)
	}
	return cs
}

func sourceOf(f File, source string) bool {
	return source == "deliverable:"+f.DeliverableKey || (f.Role != "" && source == "document_role:"+f.Role)
}

// SizeCheck is the package-size result for an archive of the given size.
func (r PackagingRules) SizeCheck(archive int64) []Check {
	if r.MaxPackageBytes == nil {
		return nil
	}
	c := Check{RuleKind: RulePackageSize, Passed: archive <= *r.MaxPackageBytes}
	if !c.Passed {
		c.Reason = "the package is larger than the largest package the client accepts"
	}
	return []Check{c}
}

// IsPDF reports whether the bytes start as a PDF.
func IsPDF(b []byte) bool { return bytes.HasPrefix(b, []byte("%PDF-")) }

// IsPDFA reports whether a PDF carries a PDF/A identification in its metadata.
func IsPDFA(b []byte) bool { return IsPDF(b) && bytes.Contains(b, []byte("pdfaid:part")) }

// SubmissionPackage is one assembly of a Tender's files (§2.13.9, §3.6).
type SubmissionPackage struct {
	ID                   uuid.UUID
	TenantID             uuid.UUID
	TenderID             uuid.UUID
	Kind                 string
	Envelope             *string
	State                string
	RequestedBy          uuid.UUID
	ArtifactIDs          []uuid.UUID
	NativeFileVersionIDs []uuid.UUID
	Rules                json.RawMessage
	RulesSource          string
	RulesHash            string
	Manifest             []ManifestEntry
	Checks               []Check
	FailedCheckCount     *int
	ObjectKey            *string
	PackageHash          *string
	SizeBytes            *int64
	Attempts             int
	NextAttemptAt        time.Time
	FailureReason        *string
	AssembledAt          *time.Time
	RecordVersion        int64
	CreatedAt            time.Time
}

// ObjectKeys are the objects of an assembled package: the archive and every converted copy.
func (p SubmissionPackage) ObjectKeys() []string {
	var keys []string
	if p.ObjectKey != nil {
		keys = append(keys, *p.ObjectKey)
	}
	for _, m := range p.Manifest {
		if m.ConvertedKey != "" {
			keys = append(keys, m.ConvertedKey)
		}
	}
	return keys
}

// ArchiveKey is where a package's archive is stored; ConvertedKey is its n-th converted copy (§7.4.26 steps 5 and 7).
func ArchiveKey(tenantID, packageID uuid.UUID) string {
	return "tenants/" + tenantID.String() + "/packages/" + packageID.String() + "/package.zip"
}

func ConvertedKey(tenantID, packageID uuid.UUID, n int) string {
	return "tenants/" + tenantID.String() + "/packages/" + packageID.String() + "/converted/" + strconv.Itoa(n)
}

// PackageFacts is the payload of SubmissionPackageAssembled (§7.4.26 step 8).
func PackageFacts(p SubmissionPackage, packageHash string, failed int) map[string]any {
	out := map[string]any{
		"package_id": p.ID, "kind": p.Kind, "rules_hash": p.RulesHash, "package_hash": packageHash, "failed_check_count": failed,
		"envelope": nil,
	}
	if p.Envelope != nil {
		out["envelope"] = *p.Envelope
	}
	return out
}

// RulesFacts is the payload of PackagingRulesChanged (§7.4.24 item 4).
func RulesFacts(tenderID uuid.UUID, rulesHash string) map[string]any {
	return map[string]any{"tender_id": tenderID, "rules_hash": rulesHash}
}
