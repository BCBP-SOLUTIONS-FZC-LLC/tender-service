package authoring

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

// GenerationRequest asks for an Assistance draft of a Section, or a regeneration of an earlier one.
type GenerationRequest struct {
	Prompt     string
	Regenerate *Regenerate
}

type Regenerate struct {
	BaseGenerationID   string
	BaseSectionVersion string
	OutcomeID          *uuid.UUID
}

// reviewCommentPage is how many comments of the returned version one read takes.
const reviewCommentPage = 200

// ReviewComment is one comment of a regeneration's review context. A top-level comment's thread holds its replies
// at any depth, oldest first.
type ReviewComment struct {
	ID         uuid.UUID       `json:"id"`
	Body       string          `json:"body"`
	Quote      *string         `json:"quoted_passage"`
	Resolved   bool            `json:"resolved"`
	AuthorKind string          `json:"author_kind"`
	Thread     []ReviewComment `json:"thread"`
}

// RequestGeneration opens an Assistance draft and returns its frames to relay unchanged. The verdict frame's
// generation keeps a citation row for 24 hours. No evidence entry is written (§7.3.16).
func (a *Authoring) RequestGeneration(ctx context.Context, id identity.Identity, key string, tenderID, sectionID uuid.UUID, in GenerationRequest) (io.ReadCloser, error) {
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return nil, err
	}
	d := tg.deliverable
	if d.NativeFile || (d.Eligibility != authoring.Generatable && d.Eligibility != authoring.PartiallyGeneratable) {
		return nil, errcode.New(errcode.DeliverableNotGeneratable, "")
	}
	if err := open(tg.tender); err != nil {
		return nil, err
	}
	if tg.section.State == authoring.SectionAbandoned || tg.section.EntryKey == nil {
		return nil, errcode.New(errcode.SectionStateConflict, "")
	}
	if err := a.active(ctx, id.TenantID); err != nil {
		return nil, err
	}
	if err := a.d.Limiter.Allow(ctx, id.TenantID, id.UserID, limiterName, a.d.GenerationLimit); err != nil {
		return nil, err
	}
	steps, err := a.steps(ctx, id, d)
	if err != nil {
		return nil, err
	}
	call := portauth.DraftCall{
		TenderID: tenderID, SectionRef: *tg.section.EntryKey, ProfileVersion: d.ProfileVersion, Prompt: in.Prompt, Key: key,
		Recipients: recipientsOf(a.recipients(ctx, id, tg.tender, d, steps)),
	}
	if tg.section.Type != nil {
		call.SectionType = string(*tg.section.Type)
	}
	if tg.tender.Regime != nil {
		call.Regime = *tg.tender.Regime
	}
	if tg.tender.Structure != nil {
		call.Structure = *tg.tender.Structure
	}
	if in.Regenerate != nil {
		if call.Regenerate, err = a.regeneration(ctx, id.TenantID, d, tg.section, *in.Regenerate); err != nil {
			return nil, err
		}
	}
	body, err := a.d.Generation.Draft(ctx, id.TenantID, portauth.CallerOf(id), call)
	if err != nil {
		return nil, err
	}
	return &relay{body: body, verdict: func(v verdict) {
		if v.GenerationID == "" || v.ArtefactID == "" {
			return
		}
		err := a.d.Store.UpsertCitation(ctx, authoring.Citation{
			TenantID: id.TenantID, GenerationID: v.GenerationID, SectionID: sectionID, ArtefactID: v.ArtefactID, VersionNo: v.VersionNo,
			Cited: v.cited(),
		})
		if err == nil {
			return
		}
		a.d.Metrics.CitationStoreFailure()
		if a.d.Log != nil {
			a.d.Log.Error("the citation of an Assistance draft was not stored", map[string]any{
				"trace_id": id.RequestID, "generation_id": v.GenerationID, "section_id": sectionID.String(), "error": err.Error(),
			})
		}
	}}, nil
}

// regeneration names the base artefact of a regeneration and the review context of the outcome that returned it
// (§7.3.15 step 9).
func (a *Authoring) regeneration(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable, sec authoring.Section, in Regenerate) (*portauth.Regeneration, error) {
	notFound := errcode.New(errcode.GenerationNotFound, "")
	var artefact string
	if r, err := a.d.Store.RunByGeneration(ctx, tenantID, in.BaseGenerationID); err == nil && r.DeliverableID == d.ID && r.ArtefactID != nil {
		artefact = *r.ArtefactID
	} else if c, err := a.d.Store.Citation(ctx, tenantID, in.BaseGenerationID); err == nil && c.SectionID == sec.ID {
		artefact = c.ArtefactID
	} else if err != nil && !errors.Is(err, authoring.ErrNotFound) {
		return nil, err
	} else {
		return nil, notFound
	}
	review := map[string]any{"section_id": sec.ID}
	if in.OutcomeID != nil {
		o, err := a.d.Store.OutcomeRow(ctx, tenantID, *in.OutcomeID)
		if errors.Is(err, authoring.ErrNotFound) || err == nil && (o.SectionID != sec.ID || o.Approved) {
			return nil, errcode.New(errcode.ReviewOutcomeNotFound, "")
		}
		if err != nil {
			return nil, err
		}
		comments, err := a.reviewComments(ctx, tenantID, sec.ID, o.ContentVersionID)
		if err != nil {
			return nil, err
		}
		review["review_outcome_id"], review["tier"], review["comments"] = o.ID, o.Tier, comments
	}
	return &portauth.Regeneration{ArtefactID: artefact, BaseVersionID: in.BaseSectionVersion, ReviewContext: review}, nil
}

// reviewComments reads every comment of the returned version and puts each reply in the thread of the top-level
// comment it answers, at any depth.
func (a *Authoring) reviewComments(ctx context.Context, tenantID, sectionID, version uuid.UUID) ([]ReviewComment, error) {
	var rows []authoring.Comment
	f := portauth.CommentFilter{ContentVersionID: &version, Limit: reviewCommentPage}
	for {
		page, err := a.d.Store.Comments(ctx, tenantID, sectionID, f)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if len(page) < f.Limit {
			break
		}
		f.After = page[len(page)-1].ID
	}
	views, err := a.commentViews(ctx, tenantID, rows)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(views, func(x, y CommentView) int { return x.CreatedAt.Compare(y.CreatedAt) })
	parent := make(map[uuid.UUID]uuid.UUID, len(views))
	for _, v := range views {
		if v.ParentID != nil {
			parent[v.ID] = *v.ParentID
		}
	}
	root := func(id uuid.UUID) uuid.UUID {
		for range len(parent) {
			p, ok := parent[id]
			if !ok {
				break
			}
			id = p
		}
		return id
	}
	out := []ReviewComment{}
	at := map[uuid.UUID]int{}
	for _, v := range views {
		if v.ParentID == nil {
			at[v.ID] = len(out)
			out = append(out, reviewComment(v))
		}
	}
	for _, v := range views {
		if i, ok := at[root(v.ID)]; ok && v.ParentID != nil {
			out[i].Thread = append(out[i].Thread, reviewComment(v))
		}
	}
	return out, nil
}

func reviewComment(v CommentView) ReviewComment {
	kind := "person"
	if v.SystemAuthored {
		kind = "system"
	}
	return ReviewComment{ID: v.ID, Body: v.Body, Quote: v.Quote, Resolved: v.ResolvedAt != nil, AuthorKind: kind, Thread: []ReviewComment{}}
}

func recipientsOf(in []map[string]any) []authoring.Recipient {
	out := make([]authoring.Recipient, 0, len(in))
	for _, r := range in {
		kind, _ := r["kind"].(string)
		raw, _ := r["id"].(string)
		if id, err := uuid.Parse(raw); err == nil {
			out = append(out, authoring.Recipient{Kind: kind, ID: id})
		}
	}
	return out
}

// verdict is the part of the verdict frame the relay keeps.
type verdict struct {
	GenerationID string      `json:"generation_id"`
	ArtefactID   string      `json:"artefact_id"`
	VersionNo    int         `json:"version_no"`
	CitedIDs     []uuid.UUID `json:"cited_document_version_ids"`
	Citations    []struct {
		DocumentVersionID *uuid.UUID `json:"document_version_id"`
	} `json:"citations"`
}

func (v verdict) cited() []uuid.UUID {
	out := append([]uuid.UUID{}, v.CitedIDs...)
	for _, c := range v.Citations {
		if c.DocumentVersionID != nil {
			out = append(out, *c.DocumentVersionID)
		}
	}
	return out
}

// relay passes the stream through unchanged and reads each event as its lines pass.
type relay struct {
	body    io.ReadCloser
	verdict func(verdict)
	line    []byte
	event   string
	data    []byte
}

func (r *relay) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.scan(p[:n])
	return n, err
}

func (r *relay) Close() error { return r.body.Close() }

func (r *relay) scan(b []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			r.line = append(r.line, b...)
			return
		}
		r.take(bytes.TrimSuffix(append(r.line, b[:i]...), []byte("\r")))
		r.line, b = r.line[:0], b[i+1:]
	}
}

func (r *relay) take(line []byte) {
	switch {
	case len(line) == 0:
		if r.event == "verdict" {
			var v verdict
			if json.Unmarshal(r.data, &v) == nil {
				r.verdict(v)
			}
		}
		r.event, r.data = "", r.data[:0]
	case bytes.HasPrefix(line, []byte("event:")):
		r.event = string(bytes.TrimSpace(line[len("event:"):]))
	case bytes.HasPrefix(line, []byte("data:")):
		r.data = append(r.data, bytes.TrimPrefix(line[len("data:"):], []byte(" "))...)
	}
}
