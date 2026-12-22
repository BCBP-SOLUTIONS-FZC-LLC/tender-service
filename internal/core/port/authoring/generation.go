package authoring

import (
	"context"
	"errors"
	"io"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// ErrRefused marks a generation refusal that is definitive for a run's start (§7.3.17 step 9).
var ErrRefused = errors.New("generation: refused")

// ErrRunUnknown marks the generation subsystem's own answer that it has no such run, on the run read and on cancel.
var ErrRunUnknown = errors.New("generation: no such run")

// ErrRunEnded marks a cancel refused because the generation subsystem's run has already ended (§7.3.26 item 6).
var ErrRunEnded = errors.New("generation: the run has ended")

// Caller is the identity a generation call carries: the acting person's own, the starter's stored on an Automation
// run, or the tenant's automation principal (§7.3.17 step 12, §16.10 rule 2).
type Caller struct {
	UserID       uuid.UUID
	Roles        []string
	Departments  map[uuid.UUID]identity.Level
	Plan         string
	FeatureFlags []string
	Residency    string
}

// CallerOf is a person's own identity headers.
func CallerOf(id identity.Identity) Caller {
	return Caller{
		UserID: id.UserID, Roles: id.Roles, Departments: id.Departments, Plan: id.Plan, FeatureFlags: id.FeatureFlags,
		Residency: id.ResidencyMode,
	}
}

type Recipient = authoring.Recipient

// DraftCall opens an Assistance draft, or a regeneration when Regenerate is set (§7.3.16 step 5).
type DraftCall struct {
	TenderID       uuid.UUID
	SectionRef     string
	SectionType    string
	ProfileVersion string
	Prompt         string
	Regime         string
	Structure      string
	Key            string
	Recipients     []Recipient
	Regenerate     *Regeneration
}

type Regeneration struct {
	ArtefactID    string
	BaseVersionID string
	ReviewContext map[string]any
}

// RunCall starts an Automation run with the run id as its key (§7.3.17 step 7).
type RunCall struct {
	RunID          uuid.UUID
	TenderID       uuid.UUID
	DeliverableID  uuid.UUID
	Capability     string
	ProfileVersion string
	Regime         string
	Structure      string
	Recipients     []Recipient
}

type RunStarted struct {
	GenerationID string
	ArtefactID   string
}

// RunState is the generation subsystem's read of a run (§16.10, GET /generations/{id}).
type RunState struct {
	GenerationID     string
	ArtefactID       string
	Status           string
	OutlineState     string
	OutlineVersion   *int
	OutlineSections  []OutlineEntry
	Stage            *string
	SectionsComplete int
	SectionsTotal    int
	Reason           *string
}

type OutlineEntry struct {
	Ref  string `json:"ref"`
	Type string `json:"type"`
}

// SectionVersion is a generated Section version's text, its count of unsupported claims and the document versions
// it cites (§7.3.6 steps 6 and 7).
type SectionVersion struct {
	Text        string
	Unsupported int
	Cited       []uuid.UUID
}

// Generation is the LLM Retrieval and Generation service as Authoring calls it (§16.10).
type Generation interface {
	// Draft opens the draft stream; the caller relays its frames and closes it.
	Draft(ctx context.Context, tenantID uuid.UUID, who Caller, call DraftCall) (io.ReadCloser, error)
	StartRun(ctx context.Context, tenantID uuid.UUID, who Caller, call RunCall) (RunStarted, error)
	Run(ctx context.Context, tenantID uuid.UUID, generationID string) (RunState, error)
	ApproveOutline(ctx context.Context, tenantID uuid.UUID, who Caller, generationID string, version int, key string) error
	CancelRun(ctx context.Context, tenantID uuid.UUID, who Caller, generationID, key string) error
	SectionVersion(ctx context.Context, tenantID uuid.UUID, artefactID, sectionRef, versionNo string) (SectionVersion, error)
}

// Principal is a tenant's automation principal (§11.9).
type Principal struct {
	ID     uuid.UUID
	Status string
}

// Principals resolves a tenant's automation principal, answering 409 AUTOMATION_PRINCIPAL_REVOKED for a missing or
// revoked one and 503 AUTOMATION_PRINCIPAL_UNAVAILABLE when it cannot be read (§16.6).
type Principals interface {
	Principal(ctx context.Context, tenantID uuid.UUID) (Principal, error)
}
