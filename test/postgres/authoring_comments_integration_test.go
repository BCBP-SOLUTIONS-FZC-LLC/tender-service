//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestCommentsThreadResolveAndReopen(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	_, err := e.svc.AddComment(e.ctx, e.reviewer, &write.Key{Value: "c0", Fingerprint: "c0"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Too early."}})
	assert.Equal(t, "SECTION_STATE_CONFLICT", codeName(t, err), "a Section with no content version takes no comment (§7.3.15 step 2)")

	_, _, err = e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	quote := "Scope"
	first, err := e.svc.AddComment(e.ctx, e.reviewer, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Name the bridge.", Quote: &quote}})
	require.NoError(t, err)
	reply, err := e.svc.AddComment(e.ctx, e.preparator, &write.Key{Value: "c2", Fingerprint: "c2"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Done."}, ParentID: &first.ID})
	require.NoError(t, err)
	assert.Equal(t, first.ID, *reply.ParentID, "a reply names the comment it answers (§2.10.4)")
	missing := uuid.New()
	_, err = e.svc.AddComment(e.ctx, e.reviewer, &write.Key{Value: "c3", Fingerprint: "c3"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "x"}, ParentID: &missing})
	assert.Equal(t, "COMMENT_NOT_FOUND", codeName(t, err))
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}}
	_, err = e.svc.AddComment(e.ctx, outsider, &write.Key{Value: "c4", Fingerprint: "c4"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "x"}})
	assert.Error(t, err, "a department that neither owns nor contributes may not comment (§7.3.15 step 1)")

	page, err := e.svc.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 50})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "Name the bridge.", page.Items[0].Body, "the body is decrypted for the list")
	assert.Equal(t, "Scope", *page.Items[0].Quote)

	_, err = e.svc.SetResolved(e.ctx, e.approver, e.tender, scope, first.ID, true, first.RecordVersion)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "the author or a step holder resolves (§7.3.15 step 5)")
	resolved, err := e.svc.SetResolved(e.ctx, e.reviewer, e.tender, scope, first.ID, true, first.RecordVersion)
	require.NoError(t, err)
	require.NotNil(t, resolved.ResolvedAt)
	_, err = e.svc.SetResolved(e.ctx, e.reviewer, e.tender, scope, first.ID, true, resolved.RecordVersion)
	assert.Equal(t, "COMMENT_STATE_CONFLICT", codeName(t, err))
	_, err = e.svc.SetResolved(e.ctx, e.reviewer, e.tender, scope, first.ID, false, first.RecordVersion)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	reopened, err := e.svc.SetResolved(e.ctx, e.reviewer, e.tender, scope, first.ID, false, resolved.RecordVersion)
	require.NoError(t, err)
	assert.Nil(t, reopened.ResolvedAt)

	types := entryTypes(t, e.tender)
	assert.Contains(t, types, "CommentResolved")
	assert.Contains(t, types, "CommentReopened")
	unresolved := false
	open, err := e.svc.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 50, Resolved: &unresolved})
	require.NoError(t, err)
	assert.Len(t, open.Items, 2)
}

func TestCommentWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	_, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	f := newArmedFaults(t)
	svc := e.failing(f)
	quote := "Scope"

	var first svcauth.CommentView
	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		var err error
		first, err = svc.AddComment(e.ctx, e.reviewer, &write.Key{Value: fmt.Sprintf("c1-%d", attempt), Fingerprint: "c1"}, e.tender, scope,
			svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Name the bridge.", Quote: &quote}})
		return err
	})
	assert.Contains(t, failed, "Crypto.Encrypt")
	assert.Contains(t, failed, "Evidence.Append")

	failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, err := svc.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 50})
		return err
	})
	failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, err := svc.SetResolved(e.ctx, e.reviewer, e.tender, scope, first.ID, true, first.RecordVersion)
		return err
	})
	page, err := e.svc.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 50})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.NotNil(t, page.Items[0].ResolvedAt, "the run no failure reached resolved the comment")
}

func TestCommentReadsRefusalsAndReplays(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	scope := e.section(t, "scope")
	_, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	f, fr := newArmedFaults(t), newArmedFaults(t)
	svc, svcR := e.failing(f), e.failing(fr)
	var version uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT current_content_version_id FROM section WHERE id = $1`, scope).Scan(&version))

	empty, err := e.svc.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, empty.Items, "a Section with no comment lists none")
	assert.Nil(t, empty.Next)

	first, err := e.svc.AddComment(e.ctx, e.reviewer, &write.Key{Value: "first", Fingerprint: "first"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Name the bridge."}})
	require.NoError(t, err)
	var reply svcauth.CommentView
	failed := sweepInSubtest(t, "reply", f, tenant, func(attempt int) error {
		var err error
		reply, err = svc.AddComment(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("reply-%d", attempt), Fingerprint: "reply"}, e.tender, scope,
			svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Done."}, ContentVersionID: &version, ParentID: &first.ID})
		return err
	})
	assert.Contains(t, failed, "Reads.ContentVersion")
	assert.Contains(t, failed, "Store.Comment", "the parent comment is read")
	assert.Contains(t, failed, "Store.InsertComment")
	assert.Equal(t, version, reply.ContentVersionID)
	assert.Equal(t, first.ID, *reply.ParentID)

	replayKey := fmt.Sprintf("reply-%d", len(failed)+1)
	var replayed svcauth.CommentView
	failed = sweepInSubtest(t, "replay", fr, tenant, func(int) error {
		var err error
		replayed, err = svcR.AddComment(e.ctx, e.preparator, &write.Key{Value: replayKey, Fingerprint: "reply"}, e.tender, scope,
			svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Done."}})
		return err
	})
	assert.Contains(t, failed, "Store.Comment")
	assert.Contains(t, failed, "Crypto.Decrypt")
	assert.Equal(t, reply.ID, replayed.ID, "the same key answers with the comment it wrote")
	assert.Equal(t, "Done.", replayed.Body)

	var page svcauth.CommentPage
	failed = sweepInSubtest(t, "list", fr, tenant, func(int) error {
		var err error
		page, err = svcR.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 1})
		return err
	})
	assert.Contains(t, failed, "Store.Comments")
	assert.Contains(t, failed, "Crypto.Decrypt")
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Next, "a second comment follows the first")

	// A holder of the current step who did not write the comment resolves it; the step is read for that.
	var resolved svcauth.CommentView
	failed = sweepInSubtest(t, "resolve", f, tenant, func(int) error {
		var err error
		resolved, err = svc.SetResolved(e.ctx, e.preparator, e.tender, scope, first.ID, true, first.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Engine.OpenSteps")
	assert.Contains(t, failed, "Store.ResolveComment")
	require.NotNil(t, resolved.ResolvedAt)
	failed = sweepInSubtest(t, "reopen", f, tenant, func(int) error {
		_, err := svc.SetResolved(e.ctx, e.preparator, e.tender, scope, first.ID, false, resolved.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Store.ReopenComment")

	missing := uuid.New()
	sweepRefusal(t, "unknown-comment", fr, tenant, "COMMENT_NOT_FOUND", func(int) error {
		_, err := svcR.SetResolved(e.ctx, e.preparator, e.tender, scope, missing, true, 1)
		return err
	})
	sweepRefusal(t, "unknown-version", fr, tenant, "CONTENT_VERSION_NOT_FOUND", func(attempt int) error {
		_, err := svcR.AddComment(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("unknown-version-%d", attempt), Fingerprint: "uv"}, e.tender, scope,
			svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "x"}, ContentVersionID: &missing})
		return err
	})
	sweepRefusal(t, "unknown-parent", fr, tenant, "COMMENT_NOT_FOUND", func(attempt int) error {
		_, err := svcR.AddComment(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("unknown-parent-%d", attempt), Fingerprint: "up"}, e.tender, scope,
			svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "x"}, ParentID: &missing})
		return err
	})
	_, err = e.svc.AddComment(e.ctx, e.id, &write.Key{Value: "no-department", Fingerprint: "nd"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "x"}})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a person who belongs to none of the Deliverable's departments does not comment")

	_, err = e.svc.AddComment(e.ctx, e.preparator, &write.Key{Value: replayKey, Fingerprint: "another body"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Other."}})
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err), "a key used with another body is refused before anything else")
	sealed, err := openCrypto{}.Encrypt(context.Background(), tenant, "comment", reply.ID, []byte("not json"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE comment SET protected = $2 WHERE id = $1`, reply.ID, sealed)
	require.NoError(t, err)
	_, err = e.svc.Comments(e.ctx, e.id, e.tender, scope, portauth.CommentFilter{Limit: 10})
	var syntax *json.SyntaxError
	assert.ErrorAs(t, err, &syntax, "an unreadable sealed comment is an error and not an empty comment")

	closeTender(t, e.tender)
	_, err = e.svc.AddComment(e.ctx, e.preparator, &write.Key{Value: "closed", Fingerprint: "c"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "x"}})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	_, err = e.svc.SetResolved(e.ctx, e.preparator, e.tender, scope, first.ID, true, 1)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no comment and no resolution")
}
