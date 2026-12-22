//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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
	stale, ok := errcode.As(err)
	require.True(t, ok)
	assert.EqualValues(t, resolved.RecordVersion, stale.Extensions["current_record_version"], "the refusal names the version to retry with (§7.3.1 rule 15)")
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

	var keys int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'c1'`,
		e.id.TenantID).Scan(&keys))
	assert.Equal(t, 1, keys)
	assert.Equal(t, 2, count(types, "CommentAdded"), "one entry for each comment taken, none for a refused one")

	_, err = admin(t).Exec(context.Background(), `UPDATE section SET state = 'abandoned' WHERE id = $1`, scope)
	require.NoError(t, err)
	_, err = e.svc.AddComment(e.ctx, e.reviewer, &write.Key{Value: "c5", Fingerprint: "c5"}, e.tender, scope,
		svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Too late."}})
	assert.Equal(t, "SECTION_STATE_CONFLICT", codeName(t, err), "an abandoned Section takes no comment (§7.3.15 step 2)")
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

// authoringReplayCrypto holds the first encryption of a table by each of two requests until both have made it, so that
// two requests of one key both pass the replay check before either writes.
type authoringReplayCrypto struct {
	port.Encrypter
	table string
	mu    sync.Mutex
	calls int
	both  chan struct{}
}

func newAuthoringReplayCrypto(table string) *authoringReplayCrypto {
	return &authoringReplayCrypto{Encrypter: openCrypto{}, table: table, both: make(chan struct{})}
}

func (c *authoringReplayCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plain []byte) (string, error) {
	if table == c.table {
		c.mu.Lock()
		c.calls++
		if c.calls == 2 {
			close(c.both)
		}
		c.mu.Unlock()
		select {
		case <-c.both:
		case <-time.After(30 * time.Second):
			return "", errors.New("the other request never reached the encryption")
		}
	}
	return c.Encrypter.Encrypt(ctx, tenantID, table, rowID, plain)
}

func (c *authoringReplayCrypto) reached() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestAddComment_SameKeyRaced_LoserAnswersTheFirstComment(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	_, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	barrier := newAuthoringReplayCrypto("comment")
	d := e.deps
	d.Crypto = barrier
	svc := svcauth.New(d)
	key := &write.Key{Value: "raced-comment", Fingerprint: "raced-comment"}

	answers := make([]svcauth.CommentView, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			answers[i], errs[i] = svc.AddComment(e.ctx, e.reviewer, key, e.tender, scope, svcauth.NewComment{CommentInput: svcauth.CommentInput{Body: "Name the bridge."}})
		})
	}
	wg.Wait()

	require.GreaterOrEqual(t, barrier.reached(), 2, "both requests passed the replay check before either wrote")
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.NotEqual(t, uuid.Nil, answers[0].ID)
	assert.Equal(t, answers[0].ID, answers[1].ID, "the loser answers the comment the winner wrote")
	assert.Equal(t, "Name the bridge.", answers[1].Body)
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM comment WHERE section_id = $1`, scope).Scan(&n))
	assert.Equal(t, 1, n, "the key wrote once")
}

func TestAddCommentRoute_ReplayAfterTheCallerLostAccessToTheTender_Returns404AndNamesNoComment(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	e.submitOver(t, scope, "Scope.")
	body := map[string]any{"body": "Confirm the bridge name."}
	key := uuid.NewString()
	e.api.do(e.preparator, http.MethodPost, e.authoringCommentsPath(scope), body, "Idempotency-Key", key).ok(t, http.StatusCreated)
	api := authoringResolveRestrictedAPI(t, e, e.preparator, access.Grant{})

	resp := api.do(e.preparator, http.MethodPost, e.authoringCommentsPath(scope), body, "Idempotency-Key", key)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), "bridge", "a refused replay names no comment text")
}
