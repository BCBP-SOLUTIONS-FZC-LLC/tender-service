package authoring

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// GradeNotComputed is the evidence grade of content with no grade (§2.9.6).
const GradeNotComputed = "NOT_COMPUTED"

const (
	outcomeReadLimit = 50
	workListLimit    = 200
	sectionReadLimit = 500
	tableContent     = "content_version"
	// fileLinkTTL is how long a file version's download link lives (§7.3.5 step 6).
	fileLinkTTL = 15 * time.Minute
)

type ReadsDeps struct {
	Store    portauth.ReadStore
	Tenders  portlc.TenderAccess
	Engine   portlc.WorkflowEngine
	Grants   port.Grants
	Profiles port.ProfileSource
	Objects  port.ObjectStore
	Crypto   port.Encrypter
	// Artifacts reads the rendered artifact the approve items of the work list carry (§7.3.11 step 5).
	Artifacts portauth.Artifacts
}

// Reads serves the module's reads and projections (§7.3.5, §7.3.11).
type Reads struct {
	d   ReadsDeps
	now func() time.Time
}

func NewReads(d ReadsDeps) *Reads { return &Reads{d: d, now: time.Now} }

type DeliverableView struct {
	authoring.Deliverable
	Counts map[authoring.SectionState]int
}

// CurrentStep is the open engine task at one of a Deliverable's nodes.
type CurrentStep struct {
	Tier      authoring.Tier
	NodeKey   string
	TaskID    uuid.UUID
	Assignees []uuid.UUID
	DueAt     *time.Time
}

type DeliverableDetail struct {
	DeliverableView
	Step                *CurrentStep
	StepKnown           bool
	LiveRunID           *uuid.UUID
	Artifact            *authoring.ArtifactSummary
	NewerProfileVersion *string
	Grade               string
	NotComputedPresent  bool
	StaleSections       int
}

type DeliverablePage struct {
	Items []DeliverableView
	Next  *uuid.UUID
}

func (r *Reads) Deliverables(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portauth.DeliverableFilter) (DeliverablePage, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return DeliverablePage{}, err
	}
	limit := f.Limit
	f.Limit++
	rows, err := r.d.Store.Deliverables(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return DeliverablePage{}, err
	}
	var page DeliverablePage
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = &rows[limit-1].ID
	}
	page.Items, err = r.withCounts(ctx, id.TenantID, tenderID, rows)
	return page, err
}

func (r *Reads) withCounts(ctx context.Context, tenantID, tenderID uuid.UUID, rows []authoring.Deliverable) ([]DeliverableView, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, d := range rows {
		ids[i] = d.ID
	}
	counts, err := r.d.Store.SectionCounts(ctx, tenantID, tenderID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]DeliverableView, len(rows))
	for i, d := range rows {
		out[i] = DeliverableView{Deliverable: d, Counts: counts[d.ID]}
	}
	return out, nil
}

func (r *Reads) Deliverable(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID) (DeliverableDetail, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return DeliverableDetail{}, err
	}
	d, err := r.d.Store.Deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return DeliverableDetail{}, errcode.New(errcode.DeliverableNotFound, "")
	}
	if err != nil {
		return DeliverableDetail{}, err
	}
	views, err := r.withCounts(ctx, id.TenantID, tenderID, []authoring.Deliverable{d})
	if err != nil {
		return DeliverableDetail{}, err
	}
	out := DeliverableDetail{DeliverableView: views[0], Grade: GradeNotComputed, NotComputedPresent: true}
	out.Step, out.StepKnown = r.currentStep(ctx, id, d)
	if out.LiveRunID, err = r.d.Store.LiveRunID(ctx, id.TenantID, d.ID); err != nil {
		return out, err
	}
	if out.Artifact, err = r.d.Store.LiveArtifact(ctx, id.TenantID, d.ID); err != nil {
		return out, err
	}
	if latest, err := r.d.Profiles.Latest(ctx, id.TenantID); err == nil && newerVersion(latest.Version, d.ProfileVersion) > 0 {
		out.NewerProfileVersion = &latest.Version
	}
	kti, err := r.d.Store.LatestKTI(ctx, id.TenantID, tenderID)
	if err != nil || kti == nil {
		return out, err
	}
	stale, err := r.d.Store.StaleSections(ctx, id.TenantID, tenderID, *kti)
	out.StaleSections = stale[d.ID]
	return out, err
}

// currentStep reads the open task at one of the Deliverable's nodes with the caller's identity. A failed
// read sets step_known false and fails nothing else (§7.3.5 step 3).
func (r *Reads) currentStep(ctx context.Context, id identity.Identity, d authoring.Deliverable) (*CurrentStep, bool) {
	instance, err := r.d.Store.StageInstance(ctx, id.TenantID, d.StageID)
	if err != nil {
		return nil, false
	}
	if instance == nil {
		return nil, true
	}
	steps, err := r.d.Engine.OpenSteps(ctx, id, instance, nil)
	if err != nil {
		return nil, false
	}
	for _, s := range steps {
		if t := d.Nodes.TierOf(s.NodeKey); t != 0 {
			return &CurrentStep{Tier: t, NodeKey: s.NodeKey, TaskID: s.ID, Assignees: s.Holders, DueAt: s.DueAt}, true
		}
	}
	return nil, true
}

type SectionView struct {
	authoring.Section
	Current      *authoring.ContentVersion
	Superseded   bool
	OpenComments int
	OpenGaps     int
	HasDraft     bool
	Grade        string
}

type SectionPage struct {
	Items []SectionView
	Next  *int
}

func (r *Reads) Sections(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, afterPosition, limit int) (SectionPage, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return SectionPage{}, err
	}
	if _, err := r.d.Store.Deliverable(ctx, id.TenantID, tenderID, deliverableID); errors.Is(err, authoring.ErrNotFound) {
		return SectionPage{}, errcode.New(errcode.DeliverableNotFound, "")
	} else if err != nil {
		return SectionPage{}, err
	}
	rows, err := r.d.Store.Sections(ctx, id.TenantID, deliverableID, afterPosition, limit+1)
	if err != nil {
		return SectionPage{}, err
	}
	var page SectionPage
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = &rows[limit-1].Position
	}
	page.Items, err = r.sectionViews(ctx, id.TenantID, tenderID, rows)
	return page, err
}

func (r *Reads) sectionViews(ctx context.Context, tenantID, tenderID uuid.UUID, rows []authoring.Section) ([]SectionView, error) {
	ids := make([]uuid.UUID, 0, len(rows))
	var current []uuid.UUID
	for _, s := range rows {
		ids = append(ids, s.ID)
		if s.CurrentContentVersionID != nil {
			current = append(current, *s.CurrentContentVersionID)
		}
	}
	versions, err := r.d.Store.ContentVersionsByID(ctx, tenantID, current)
	if err != nil {
		return nil, err
	}
	comments, err := r.d.Store.OpenCommentCounts(ctx, tenantID, ids)
	if err != nil {
		return nil, err
	}
	gaps, err := r.d.Store.OpenGapCounts(ctx, tenantID, tenderID)
	if err != nil {
		return nil, err
	}
	drafts, err := r.d.Store.SectionsWithDraft(ctx, tenantID, ids)
	if err != nil {
		return nil, err
	}
	kti, err := r.d.Store.LatestKTI(ctx, tenantID, tenderID)
	if err != nil {
		return nil, err
	}
	out := make([]SectionView, len(rows))
	for i, s := range rows {
		v := SectionView{Section: s, OpenComments: comments[s.ID], OpenGaps: gaps[s.ID], HasDraft: drafts[s.ID], Grade: GradeNotComputed}
		if s.CurrentContentVersionID != nil {
			if cv, ok := versions[*s.CurrentContentVersionID]; ok {
				v.Current = &cv
				v.Superseded = cv.SupersededTerms(kti)
			}
		}
		out[i] = v
	}
	return out, nil
}

type SectionDetail struct {
	SectionView
	Outcomes       []authoring.ReviewOutcome
	TwoPersonRule  bool
	CallerExcluded bool
	LatestKTI      *uuid.UUID
	RemovedSources []authoring.RemovedSource
}

func (r *Reads) Section(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID) (SectionDetail, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return SectionDetail{}, err
	}
	s, err := r.section(ctx, id.TenantID, tenderID, sectionID)
	if err != nil {
		return SectionDetail{}, err
	}
	views, err := r.sectionViews(ctx, id.TenantID, tenderID, []authoring.Section{s})
	if err != nil {
		return SectionDetail{}, err
	}
	out := SectionDetail{SectionView: views[0]}
	if out.Outcomes, err = r.d.Store.Outcomes(ctx, id.TenantID, s.ID, outcomeReadLimit); err != nil {
		return out, err
	}
	if out.Outcomes, err = withWaiverReasons(ctx, r.d.Store, r.d.Crypto, id.TenantID, out.Outcomes); err != nil {
		return out, err
	}
	if out.TwoPersonRule, err = r.d.Store.TwoPersonRule(ctx, id.TenantID); err != nil {
		return out, err
	}
	if next := nextTier(s); out.TwoPersonRule && next != 0 {
		earlier, err := r.d.Store.EarlierActors(ctx, id.TenantID, s.ID, next)
		if err != nil {
			return out, err
		}
		out.CallerExcluded = slices.Contains(earlier, id.UserID)
	}
	if out.Current != nil && len(out.Current.CitedDocumentVersions) > 0 {
		if out.RemovedSources, err = r.d.Store.RemovedSources(ctx, id.TenantID, out.Current.CitedDocumentVersions); err != nil {
			return out, err
		}
	}
	out.LatestKTI, err = r.d.Store.LatestKTI(ctx, id.TenantID, tenderID)
	return out, err
}

// nextTier is the declared tier above the tier reached at which the next outcome is recorded, or 0.
func nextTier(s authoring.Section) authoring.Tier {
	for _, t := range s.Tiers {
		if t > s.TierReached && t > authoring.TierPrepare {
			return t
		}
	}
	return 0
}

func (r *Reads) section(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Section, error) {
	s, err := r.d.Store.Section(ctx, tenantID, tenderID, sectionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return s, errcode.New(errcode.SectionNotFound, "")
	}
	return s, err
}

type VersionView struct {
	authoring.ContentVersion
	Superseded       bool
	SectionState     authoring.SectionState
	DeliverableState authoring.DeliverableState
}

type VersionPage struct {
	Items []VersionView
	Next  *int
}

func (r *Reads) Versions(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID, beforeNo, limit int) (VersionPage, error) {
	s, d, kti, err := r.versionContext(ctx, id, tenderID, sectionID)
	if err != nil {
		return VersionPage{}, err
	}
	rows, err := r.d.Store.ContentVersions(ctx, id.TenantID, sectionID, beforeNo, limit+1)
	if err != nil {
		return VersionPage{}, err
	}
	var page VersionPage
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = &rows[limit-1].VersionNo
	}
	for _, v := range rows {
		page.Items = append(page.Items, VersionView{ContentVersion: v, Superseded: v.SupersededTerms(kti), SectionState: s.State, DeliverableState: d.State})
	}
	return page, nil
}

type VersionContent struct {
	VersionView
	Content     *string
	DownloadURL *string
	ExpiresAt   *time.Time
	Grade       string
}

// Version returns a text version inline and a file version as a presigned link that is never logged (§7.3.5 step 6).
func (r *Reads) Version(ctx context.Context, id identity.Identity, tenderID, sectionID, versionID uuid.UUID) (VersionContent, error) {
	s, d, kti, err := r.versionContext(ctx, id, tenderID, sectionID)
	if err != nil {
		return VersionContent{}, err
	}
	v, err := r.d.Store.ContentVersion(ctx, id.TenantID, sectionID, versionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return VersionContent{}, errcode.New(errcode.ContentVersionNotFound, "")
	}
	if err != nil {
		return VersionContent{}, err
	}
	out := VersionContent{
		VersionView: VersionView{ContentVersion: v, Superseded: v.SupersededTerms(kti), SectionState: s.State, DeliverableState: d.State},
		Grade:       GradeNotComputed,
	}
	if v.IsFile() {
		url, err := r.d.Objects.PresignGet(ctx, v.ObjectKey, "", fileLinkTTL)
		if err != nil {
			return out, err
		}
		exp := r.now().Add(fileLinkTTL)
		out.DownloadURL, out.ExpiresAt = &url, &exp
		return out, nil
	}
	text, err := r.text(ctx, id.TenantID, v)
	out.Content = &text
	return out, err
}

func (r *Reads) text(ctx context.Context, tenantID uuid.UUID, v authoring.ContentVersion) (string, error) {
	body, err := r.d.Objects.Get(ctx, v.ObjectKey, "")
	if err != nil {
		return "", errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	defer func() { _ = body.Close() }()
	ciphertext, err := io.ReadAll(body)
	if err != nil {
		return "", errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	plain, err := r.d.Crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: tableContent, RowID: v.ID, Ciphertext: string(ciphertext)}})
	if err != nil {
		return "", err
	}
	return string(plain[0]), nil
}

func (r *Reads) versionContext(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID) (authoring.Section, authoring.Deliverable, *uuid.UUID, error) {
	if _, err := r.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return authoring.Section{}, authoring.Deliverable{}, nil, err
	}
	s, err := r.section(ctx, id.TenantID, tenderID, sectionID)
	if err != nil {
		return s, authoring.Deliverable{}, nil, err
	}
	d, err := r.d.Store.Deliverable(ctx, id.TenantID, tenderID, s.DeliverableID)
	if err != nil {
		return s, d, nil, err
	}
	kti, err := r.d.Store.LatestKTI(ctx, id.TenantID, tenderID)
	return s, d, kti, err
}
