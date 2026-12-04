//go:build integration

package postgres_test

import (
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
	f := newFaults(t)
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
