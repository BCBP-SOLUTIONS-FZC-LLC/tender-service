package authoring

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

// Ref is a row a job claimed across tenants.
type Ref struct {
	TenantID uuid.UUID
	ID       uuid.UUID
}

type CommentFilter struct {
	ContentVersionID *uuid.UUID
	Resolved         *bool
	After            uuid.UUID
	Limit            int
}

// Store holds the rows of the module. A write that names a record version and matches no row
// answers authoring.ErrNotFound.
type Store interface {
	InsertDeliverable(ctx context.Context, d authoring.Deliverable) (authoring.Deliverable, error)
	InsertSection(ctx context.Context, s authoring.Section) (authoring.Section, error)
	InsertQuestion(ctx context.Context, q authoring.Question) error
	LockOpenDeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error)
	ApprovedDeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error)
	DeliverableByID(ctx context.Context, tenantID, deliverableID uuid.UUID) (authoring.Deliverable, error)
	// ClaimAlignment claims Deliverables In review, Awaiting approval or Approved across tenants (§7.3.26 item 7).
	ClaimAlignment(ctx context.Context, batch int, lease time.Duration) ([]Ref, error)
	LockSections(ctx context.Context, tenantID, deliverableID uuid.UUID) ([]authoring.Section, error)
	MoveDeliverable(ctx context.Context, d authoring.Deliverable, to authoring.DeliverableState) (authoring.Deliverable, error)
	// StartRound moves an Approved Deliverable into the Stage with the node keys and back to In preparation (§7.3.30).
	StartRound(ctx context.Context, d authoring.Deliverable, stageID uuid.UUID, nodes authoring.NodeKeys) (authoring.Deliverable, error)
	MoveSection(ctx context.Context, s authoring.Section, to authoring.SectionState, tierReached authoring.Tier) (authoring.Section, error)
	DeleteDrafts(ctx context.Context, tenantID, deliverableID uuid.UUID) error
	SetProfileVersion(ctx context.Context, d authoring.Deliverable, version string, eligibility authoring.Eligibility) (authoring.Deliverable, error)
	// Assign writes the Deliverable's owner and due date.
	Assign(ctx context.Context, d authoring.Deliverable) (authoring.Deliverable, error)
	// OpenTendersOwnedIn are the Tenders that are not closed and hold a Deliverable the person owns, in id order.
	OpenTendersOwnedIn(ctx context.Context, tenantID, ownerID uuid.UUID) ([]uuid.UUID, error)
	// ClearOwner takes the person off every Deliverable of the Tender they own and answers those Deliverables.
	ClearOwner(ctx context.Context, tenantID, tenderID, ownerID uuid.UUID) ([]authoring.Deliverable, error)
	// UpdateSectionFromProfile writes the title, type, tiers, mandatory flag, state and tier reached of a locked Section.
	UpdateSectionFromProfile(ctx context.Context, s authoring.Section, current int64) (authoring.Section, error)
	// StageWorkflow is the workflow, published version and instance a Stage runs.
	StageWorkflow(ctx context.Context, tenantID, stageID uuid.UUID) (workflowID, versionID uuid.UUID, instanceID *uuid.UUID, err error)

	Draft(ctx context.Context, tenantID, sectionID uuid.UUID) (authoring.Draft, error)
	// InsertDraft reports false when a draft already exists.
	InsertDraft(ctx context.Context, d authoring.Draft) (authoring.Draft, bool, error)
	UpdateDraft(ctx context.Context, d authoring.Draft) (authoring.Draft, error)
	// DeleteDraft deletes the draft, where its record version matches when one is given, and reports whether it did.
	DeleteDraft(ctx context.Context, tenantID, sectionID uuid.UUID, recordVersion *int64) (bool, error)
	LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error)
	LockSection(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Section, error)
	NextVersionNo(ctx context.Context, tenantID, sectionID uuid.UUID) (int, error)
	KTIVersionOfTender(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error)
	// SetUploadRecord stores a file upload's protected record on the idempotency row of its key.
	SetUploadRecord(ctx context.Context, tenantID uuid.UUID, key, protected string) error
	UploadRecord(ctx context.Context, tenantID, uploadID uuid.UUID) (string, error)
	InsertContentVersion(ctx context.Context, v authoring.ContentVersion) (authoring.ContentVersion, error)
	// LockUploadVersion locks the latest version that records one upload, or answers ErrNotFound.
	LockUploadVersion(ctx context.Context, tenantID, sectionID uuid.UUID, objectKey string) (authoring.ContentVersion, error)
	RecordContent(ctx context.Context, s authoring.Section, versionID uuid.UUID, to authoring.SectionState, tier authoring.Tier) (authoring.Section, error)

	InsertOutcome(ctx context.Context, o authoring.ReviewOutcome) (authoring.ReviewOutcome, error)
	HasApprove(ctx context.Context, tenantID, versionID uuid.UUID, tier authoring.Tier) (bool, error)
	InsertComment(ctx context.Context, c authoring.Comment) (authoring.Comment, error)
	Comments(ctx context.Context, tenantID, sectionID uuid.UUID, f CommentFilter) ([]authoring.Comment, error)
	Comment(ctx context.Context, tenantID, sectionID, commentID uuid.UUID) (authoring.Comment, error)
	ResolveComment(ctx context.Context, c authoring.Comment, by uuid.UUID) (authoring.Comment, error)
	ReopenComment(ctx context.Context, c authoring.Comment) (authoring.Comment, error)
	// PendingReview counts the Deliverable's Sections that declare tier 2 and have not reached it, but one.
	PendingReview(ctx context.Context, tenantID, deliverableID, except uuid.UUID) (int, error)

	OpenGap(ctx context.Context, tenantID, tenderID uuid.UUID, source authoring.GapSource, subject *string, sectionID *uuid.UUID) (authoring.Gap, error)
	InsertGap(ctx context.Context, g authoring.Gap) (authoring.Gap, error)
	CloseGap(ctx context.Context, g authoring.Gap, resolution authoring.GapResolution, by *uuid.UUID, protected *string) (authoring.Gap, error)
	OpenGapsOfSection(ctx context.Context, tenantID, sectionID uuid.UUID, source authoring.GapSource) ([]authoring.Gap, error)
	Gaps(ctx context.Context, tenantID, tenderID uuid.UUID, f GapFilter) ([]authoring.Gap, error)
	Gap(ctx context.Context, tenantID, tenderID, gapID uuid.UUID) (authoring.Gap, error)
	// SubmissionGaps reads the gaps open at a Submission, leaving out those of an abandoned Deliverable.
	SubmissionGaps(ctx context.Context, tenantID, tenderID uuid.UUID) ([]OpenGap, error)
	// SubmissionItems reads the unresolved Register items at a Submission, leaving out those of an abandoned Package.
	SubmissionItems(ctx context.Context, tenantID, tenderID uuid.UUID) ([]RegisterItem, error)
	AwaitGap(ctx context.Context, g authoring.Gap, itemID *uuid.UUID) (authoring.Gap, error)
	ReopenGap(ctx context.Context, g authoring.Gap) (authoring.Gap, error)
	AwaitingGapsOfItem(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.Gap, error)
	// ClearGapLinks returns the gaps that waited on the item to Open and answers them, and unlinks the closed ones.
	ClearGapLinks(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.Gap, error)

	Clarifications(ctx context.Context, tenantID, tenderID uuid.UUID, f ClarificationFilter) ([]authoring.Clarification, error)
	Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error)
	ClarificationChain(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.ChainLink, error)
	InsertClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error)
	EditClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error)
	AssessClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error)
	DeleteClarification(ctx context.Context, c authoring.Clarification) (bool, error)
	IssueClarification(ctx context.Context, c authoring.Clarification, submissionID uuid.UUID, at time.Time, late bool) (authoring.Clarification, error)
	RespondClarification(ctx context.Context, c authoring.Clarification, at time.Time) (authoring.Clarification, error)
	AcceptClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error)
	FollowUpClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error)
	MaxClarificationRound(ctx context.Context, tenantID, tenderID uuid.UUID, packageID *uuid.UUID) (int, error)
	SubmissionRecord(ctx context.Context, tenantID, submissionID uuid.UUID) (authoring.SubmissionRecord, error)
	VendorExists(ctx context.Context, tenantID, vendorID uuid.UUID) (bool, error)
	PackageOfTender(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (bool, error)
	StageOfTender(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (bool, error)
	DocumentVersionOfTender(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error)

	// InsertRun answers authoring.ErrRunLive when the Deliverable holds a live run.
	InsertRun(ctx context.Context, r authoring.Run) (authoring.Run, error)
	Run(ctx context.Context, tenantID, runID uuid.UUID) (authoring.Run, error)
	LiveRun(ctx context.Context, tenantID, deliverableID uuid.UUID) (authoring.Run, error)
	RunByGeneration(ctx context.Context, tenantID uuid.UUID, generationID string) (authoring.Run, error)
	Runs(ctx context.Context, tenantID, deliverableID, after uuid.UUID, limit int) ([]authoring.Run, error)
	SetRunGeneration(ctx context.Context, r authoring.Run, generationID, artefactID string) (authoring.Run, error)
	ReleaseOutline(ctx context.Context, r authoring.Run, version int, by uuid.UUID, automatic bool) (authoring.Run, error)
	EndRun(ctx context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error)
	RemoveRunRecipient(ctx context.Context, tenantID, userID uuid.UUID) error
	// EndStartingRun ends a run only while it holds no generation identity, and answers authoring.ErrNotFound for a run
	// that has one or has ended.
	EndStartingRun(ctx context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error)
	EndStartingRuns(ctx context.Context, tenantID, tenderID uuid.UUID) ([]authoring.Run, error)
	StartingRunOfTender(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
	ClaimStartingRuns(ctx context.Context, older, lease time.Duration, batch int) ([]Ref, error)
	ClaimStartedRuns(ctx context.Context, older, lease time.Duration, batch int) ([]Ref, error)
	ClaimRunsToCancel(ctx context.Context, lease time.Duration, batch int) ([]Ref, error)
	ClaimUnappliedSteps(ctx context.Context, lease time.Duration, batch int) ([]Ref, error)
	UpsertCitation(ctx context.Context, c authoring.Citation) error
	Citation(ctx context.Context, tenantID uuid.UUID, generationID string) (authoring.Citation, error)
	GenerationRecorded(ctx context.Context, tenantID, sectionID uuid.UUID, generationID string, sectionVersion *string) (bool, error)

	Questions(ctx context.Context, tenantID, tenderID uuid.UUID, f QuestionFilter) ([]authoring.Question, error)
	Question(ctx context.Context, tenantID, questionID uuid.UUID) (authoring.Question, error)
	LockQuestion(ctx context.Context, tenantID, tenderID, questionID uuid.UUID) (authoring.Question, error)
	AnswerQuestion(ctx context.Context, q authoring.Question, state authoring.QuestionState, by uuid.UUID, deliverableID *uuid.UUID) (authoring.Question, error)
	SetQuestionStepCompleted(ctx context.Context, tenantID, questionID uuid.UUID) error
	ClaimParticipationSteps(ctx context.Context, lease time.Duration, batch int) ([]Ref, error)

	Preferences(ctx context.Context, tenantID, userID uuid.UUID, capability *string, after uuid.UUID, limit int) ([]authoring.Preference, error)
	UpsertPreference(ctx context.Context, p authoring.Preference) (authoring.Preference, error)
	DeletePreference(ctx context.Context, tenantID, userID uuid.UUID, capability string) (bool, error)
	DeletePreferencesOfUser(ctx context.Context, tenantID, userID uuid.UUID) error

	// ClaimProjectionChains pages the Tender chains changed since since, or every chain when since is nil; a Ref's ID
	// is the chain key.
	ClaimProjectionChains(ctx context.Context, since *time.Time, after *Ref, batch int) ([]Ref, error)
	ProjectionEntries(ctx context.Context, tenantID, chain uuid.UUID, afterSeq int64, limit int) ([]authoring.LogEntry, error)
	ContentVersionRow(ctx context.Context, tenantID, versionID uuid.UUID) (authoring.ContentVersion, error)
	OutcomeRow(ctx context.Context, tenantID, outcomeID uuid.UUID) (authoring.ReviewOutcome, error)

	SectionsWrittenAgainst(ctx context.Context, tenantID, tenderID, ktiVersionID uuid.UUID) (bool, error)
	LiveDocumentRoles(ctx context.Context, tenantID, tenderID uuid.UUID) ([]string, error)
	ChainSeq(ctx context.Context, tenantID, chain uuid.UUID) (int64, error)
	CitingVersions(ctx context.Context, tenantID, documentVersionID uuid.UUID) ([]Citing, error)

	AddendumQueue(ctx context.Context, tenantID uuid.UUID, tenderID *uuid.UUID, afterAt time.Time, after uuid.UUID, limit int) ([]authoring.AddendumItem, error)
}

// Citing is a Section content version whose cited document versions include a given one.
type Citing struct {
	ContentVersionID uuid.UUID
	SectionID        uuid.UUID
	DeliverableID    uuid.UUID
}

type QuestionFilter struct {
	StageID *uuid.UUID
	State   *authoring.QuestionState
	After   uuid.UUID
	Limit   int
}

type GapFilter struct {
	State     *authoring.GapState
	Source    *authoring.GapSource
	SectionID *uuid.UUID
	OpenOnly  bool
	After     uuid.UUID
	Limit     int
}

type ClarificationFilter struct {
	State            *authoring.ClarificationState
	Round            *int
	PackageID        *uuid.UUID
	VendorID         *uuid.UUID
	FromCounterparty *bool
	OpenOnly         bool
	HideConfidential bool
	After            uuid.UUID
	Limit            int
}
