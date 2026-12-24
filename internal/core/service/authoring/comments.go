package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultComment = "comment"

// CommentView is a comment with its decrypted body, quoted passage and position.
type CommentView struct {
	authoring.Comment
	CommentInput
}

type CommentPage struct {
	Items []CommentView
	Next  *uuid.UUID
}

func (a *Authoring) Comments(ctx context.Context, id identity.Identity, tenderID, sectionID uuid.UUID, f portauth.CommentFilter) (CommentPage, error) {
	if _, err := a.target(ctx, id, tenderID, sectionID, access.LevelView); err != nil {
		return CommentPage{}, err
	}
	limit := f.Limit
	f.Limit++
	rows, err := a.d.Store.Comments(ctx, id.TenantID, sectionID, f)
	if err != nil {
		return CommentPage{}, err
	}
	var page CommentPage
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = &rows[limit-1].ID
	}
	page.Items, err = a.commentViews(ctx, id.TenantID, rows)
	return page, err
}

// commentViews decrypts a page of comments in one batch call (§7.3.5 step 2).
func (a *Authoring) commentViews(ctx context.Context, tenantID uuid.UUID, rows []authoring.Comment) ([]CommentView, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	items := make([]port.Protected, len(rows))
	for i, c := range rows {
		items[i] = port.Protected{Table: tableComment, RowID: c.ID, Ciphertext: c.Protected}
	}
	plain, err := a.d.Crypto.Decrypt(ctx, tenantID, items)
	if err != nil {
		return nil, err
	}
	out := make([]CommentView, len(rows))
	for i, c := range rows {
		out[i] = CommentView{Comment: c}
		if err := json.Unmarshal(plain[i], &out[i].CommentInput); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type NewComment struct {
	CommentInput
	ContentVersionID *uuid.UUID
	ParentID         *uuid.UUID
}

// AddComment writes a person's comment against the named version or the current one (§7.3.15 steps 1 to 4).
func (a *Authoring) AddComment(ctx context.Context, id identity.Identity, key *write.Key, tenderID, sectionID uuid.UUID, in NewComment) (CommentView, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		if err != nil {
			return CommentView{}, err
		}
		return a.comment(ctx, id.TenantID, sectionID, res.ID)
	}
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return CommentView{}, err
	}
	if err := open(tg.tender); err != nil {
		return CommentView{}, err
	}
	if !slices.ContainsFunc(tg.deliverable.Departments(), func(d uuid.UUID) bool { return id.LevelIn(d) != identity.LevelNone }) {
		return CommentView{}, errcode.New(errcode.RoleInsufficient, "")
	}
	if tg.section.State == authoring.SectionAbandoned || tg.section.CurrentContentVersionID == nil {
		return CommentView{}, errcode.New(errcode.SectionStateConflict, "")
	}
	version := *tg.section.CurrentContentVersionID
	if in.ContentVersionID != nil {
		if _, err := a.d.Reads.ContentVersion(ctx, id.TenantID, sectionID, *in.ContentVersionID); errors.Is(err, authoring.ErrNotFound) {
			return CommentView{}, errcode.New(errcode.ContentVersionNotFound, "")
		} else if err != nil {
			return CommentView{}, err
		}
		version = *in.ContentVersionID
	}
	if in.ParentID != nil {
		if _, err := a.d.Store.Comment(ctx, id.TenantID, sectionID, *in.ParentID); errors.Is(err, authoring.ErrNotFound) {
			return CommentView{}, errcode.New(errcode.CommentNotFound, "")
		} else if err != nil {
			return CommentView{}, err
		}
	}
	sealed, err := a.sealComments(ctx, id.TenantID, []CommentInput{in.CommentInput})
	if err != nil {
		return CommentView{}, err
	}
	var out authoring.Comment
	res, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		if err = a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		out, err = a.d.Store.InsertComment(ctx, authoring.Comment{
			ID: sealed[0].id, TenantID: id.TenantID, SectionID: sectionID, ContentVersionID: version, ParentID: in.ParentID,
			AuthorID: id.UserID, Protected: sealed[0].protected,
		})
		if err == nil {
			_, err = a.append(ctx, id, tenderID, authoring.EntryCommentAdded, authoring.CommentFacts(out))
		}
		return idempotency.Result{Status: 201, Type: resultComment, ID: sealed[0].id}, err
	})
	if err == nil && replayed {
		return a.comment(ctx, id.TenantID, sectionID, res.ID)
	}
	return CommentView{Comment: out, CommentInput: in.CommentInput}, err
}

func (a *Authoring) comment(ctx context.Context, tenantID, sectionID, commentID uuid.UUID) (CommentView, error) {
	c, err := a.d.Store.Comment(ctx, tenantID, sectionID, commentID)
	if errors.Is(err, authoring.ErrNotFound) {
		return CommentView{}, errcode.New(errcode.CommentNotFound, "")
	}
	if err != nil {
		return CommentView{}, err
	}
	views, err := a.commentViews(ctx, tenantID, []authoring.Comment{c})
	if err != nil {
		return CommentView{}, err
	}
	return views[0], nil
}

// SetResolved resolves or reopens a comment. Its author or the holder of the Deliverable's current step may do so
// (§7.3.15 steps 5 and 6).
func (a *Authoring) SetResolved(ctx context.Context, id identity.Identity, tenderID, sectionID, commentID uuid.UUID, resolved bool, recordVersion int64) (CommentView, error) {
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return CommentView{}, err
	}
	if err := open(tg.tender); err != nil {
		return CommentView{}, err
	}
	cur, err := a.comment(ctx, id.TenantID, sectionID, commentID)
	if err != nil {
		return CommentView{}, err
	}
	if cur.AuthorID != id.UserID {
		steps, err := a.steps(ctx, id, tg.deliverable)
		if err != nil {
			return CommentView{}, err
		}
		if !slices.ContainsFunc(steps, func(s portlc.Step) bool { return slices.Contains(s.Holders, id.UserID) }) {
			return CommentView{}, errcode.New(errcode.RoleInsufficient, "")
		}
	}
	if (cur.ResolvedAt != nil) == resolved {
		return CommentView{}, errcode.New(errcode.CommentStateConflict, "")
	}
	cur.RecordVersion = recordVersion
	var out authoring.Comment
	err = a.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return err
		}
		var err error
		if resolved {
			if out, err = a.d.Store.ResolveComment(ctx, cur.Comment, id.UserID); err == nil {
				_, err = a.append(ctx, id, tenderID, authoring.EntryCommentResolved, map[string]any{
					"comment_id": out.ID, "section_id": sectionID, "resolved_by": id.UserID, "resolved_at": out.ResolvedAt.UTC().Format(time.RFC3339Nano),
				})
			}
		} else if out, err = a.d.Store.ReopenComment(ctx, cur.Comment); err == nil {
			_, err = a.append(ctx, id, tenderID, authoring.EntryCommentReopened, map[string]any{
				"comment_id": out.ID, "section_id": sectionID, "reopened_by": id.UserID, "earlier_resolved_by": optID(cur.ResolvedBy),
				"earlier_resolved_at": cur.ResolvedAt.UTC().Format(time.RFC3339Nano),
			})
		}
		if errors.Is(err, authoring.ErrNotFound) {
			now, err := a.d.Store.Comment(ctx, id.TenantID, sectionID, commentID)
			if err != nil {
				return err
			}
			return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", now.RecordVersion)
		}
		return err
	})
	return CommentView{Comment: out, CommentInput: cur.CommentInput}, err
}
