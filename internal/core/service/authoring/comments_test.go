package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// authoringCommentEnv wires SetResolved over strict fakes: a call a case does not expect fails the test. The caller is
// the comment's author, so no step is read.
type authoringCommentEnv struct {
	svc            *Authoring
	store          *authoringmocks.MockStore
	reads          *authoringmocks.MockReadStore
	tenders        *lifecyclemocks.MockTenderAccess
	crypto         *mocks.MockEncrypter
	evidence       *mocks.MockEvidenceLog
	tenant, tender uuid.UUID
	section        authoring.Section
	deliverable    authoring.Deliverable
	caller         identity.Identity
	comment        authoring.Comment
}

func newAuthoringCommentEnv(t *testing.T) *authoringCommentEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &authoringCommentEnv{
		store:    authoringmocks.NewMockStore(ctrl),
		reads:    authoringmocks.NewMockReadStore(ctrl),
		tenders:  lifecyclemocks.NewMockTenderAccess(ctrl),
		crypto:   mocks.NewMockEncrypter(ctrl),
		evidence: mocks.NewMockEvidenceLog(ctrl),
		tenant:   uuid.New(),
		tender:   uuid.New(),
	}
	e.deliverable = authoring.Deliverable{ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New()}
	e.section = authoring.Section{ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, DeliverableID: e.deliverable.ID}
	e.caller = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-comment"}
	e.comment = authoring.Comment{
		ID: uuid.New(), TenantID: e.tenant, SectionID: e.section.ID, ContentVersionID: uuid.New(), AuthorID: e.caller.UserID,
		Protected: "sealed", RecordVersion: 3,
	}
	e.svc = New(Deps{Tx: tx, Store: e.store, Reads: e.reads, Tenders: e.tenders, Crypto: e.crypto, Evidence: e.evidence})
	return e
}

func (e *authoringCommentEnv) loadsTender() {
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}, nil)
}

func (e *authoringCommentEnv) readsTarget() {
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(e.section, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
}

func (e *authoringCommentEnv) readsComment() {
	e.store.EXPECT().Comment(gomock.Any(), e.tenant, e.section.ID, e.comment.ID).Return(e.comment, nil)
}

// decrypts answers the batch decryption of the comment with plaintext.
func (e *authoringCommentEnv) decrypts(plaintext []byte, err error) {
	e.crypto.EXPECT().Decrypt(gomock.Any(), e.tenant, []port.Protected{{Table: tableComment, RowID: e.comment.ID, Ciphertext: e.comment.Protected}}).
		Return([][]byte{plaintext}, err)
}

func (e *authoringCommentEnv) setResolved(resolved bool) (CommentView, error) {
	return e.svc.SetResolved(context.Background(), e.caller, e.tender, e.section.ID, e.comment.ID, resolved, 3)
}

func TestSetResolved_FlagAlreadyHeld_AnswersCommentStateConflictAndWritesNothing(t *testing.T) {
	t.Parallel()
	resolvedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name       string
		resolvedAt *time.Time
		resolved   bool
	}{
		{name: "reopening an unresolved comment", resolved: false},
		{name: "resolving an already resolved comment", resolvedAt: &resolvedAt, resolved: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCommentEnv(t)
			e.comment.ResolvedAt = tc.resolvedAt
			e.loadsTender()
			e.readsTarget()
			e.readsComment()
			e.decrypts([]byte(`{"body":"b"}`), nil)

			_, err := e.setResolved(tc.resolved)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.CommentStateConflict, got.Code, "no Store write and no evidence entry follow")
		})
	}
}

// locks answers the locked Tender row of a comment write.
func (e *authoringCommentEnv) locks(terminal *time.Time) {
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender).Return(lifecycle.Tender{ID: e.tender, TerminalAt: terminal}, nil)
}

func TestSetResolved_TenderClosedUnderTheLock_AnswersTenderClosedAndWritesNothing(t *testing.T) {
	t.Parallel()
	e := newAuthoringCommentEnv(t)
	e.loadsTender()
	e.readsTarget()
	e.readsComment()
	e.decrypts([]byte(`{"body":"b"}`), nil)
	e.locks(&time.Time{})

	_, err := e.setResolved(true)

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.TenderClosed, got.Code)
}

func TestAddComment_TenderClosedUnderTheLock_AnswersTenderClosedAndWritesNothing(t *testing.T) {
	t.Parallel()
	e := newAuthoringAddCommentEnv(t)
	version := uuid.New()
	e.section.CurrentContentVersionID = &version
	dept := uuid.New()
	e.deliverable.OwningDepartmentID = dept
	e.caller.Departments = map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, e.key.Value).Return(nil, nil)
	e.keys.EXPECT().Claim(gomock.Any(), e.tenant, e.key.Value, e.key.Fingerprint, gomock.Any()).Return(nil, nil)
	e.loadsTender()
	e.readsTarget()
	e.crypto.EXPECT().Encrypt(gomock.Any(), e.tenant, tableComment, gomock.Any(), gomock.Any()).Return("sealed", nil)
	e.locks(&time.Time{})

	_, err := e.add()

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.TenderClosed, got.Code)
}

func TestSetResolved_CallerNeitherAuthorNorStepHolderOnAComment_AnswersRoleInsufficientBeforeTheStateConflict(t *testing.T) {
	t.Parallel()
	resolvedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e := newAuthoringCommentEnv(t)
	e.comment.AuthorID = uuid.New()
	e.comment.ResolvedAt = &resolvedAt
	e.loadsTender()
	e.readsTarget()
	e.readsComment()
	e.decrypts([]byte(`{"body":"b"}`), nil)
	e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, nil)

	_, err := e.setResolved(true)

	got, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.RoleInsufficient, got.Code, "the comment already holds the flag, yet the role check answers first")
}

func TestSetResolved_SectionNotInTheTender_AnswersSectionNotFoundAndReadsNoComment(t *testing.T) {
	t.Parallel()
	e := newAuthoringCommentEnv(t)
	e.loadsTender()
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(authoring.Section{}, authoring.ErrNotFound)

	_, err := e.setResolved(true)

	got, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.SectionNotFound, got.Code, "the comment is never read")
}

func TestSetResolved_CommentCannotBeRead_ReturnsTheErrorAndWritesNothing(t *testing.T) {
	t.Parallel()
	unavailable := errcode.New(errcode.EncryptionUnavailable, "")
	cases := []struct {
		name      string
		plaintext []byte
		decrypt   error
		check     func(t *testing.T, err error)
	}{
		{name: "the decryption fails", decrypt: unavailable, check: func(t *testing.T, err error) {
			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.EncryptionUnavailable, got.Code)
		}},
		{name: "the decrypted payload is not JSON", plaintext: []byte(`not json`), check: func(t *testing.T, err error) {
			var syntax *json.SyntaxError
			assert.True(t, errors.As(err, &syntax), "%v", err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCommentEnv(t)
			e.loadsTender()
			e.readsTarget()
			e.readsComment()
			e.decrypts(tc.plaintext, tc.decrypt)

			_, err := e.setResolved(true)

			require.Error(t, err)
			tc.check(t, err)
		})
	}
}

func TestSetResolved_StoredPassagePosition_IsKeptWhenSetAndAbsentWhenNot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		payload      string
		wantPosition json.RawMessage
	}{
		{name: "a stored position", payload: `{"body":"b","passage_position":{"start":4,"end":9}}`, wantPosition: json.RawMessage(`{"start":4,"end":9}`)},
		{name: "no stored position", payload: `{"body":"b"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCommentEnv(t)
			e.loadsTender()
			e.readsTarget()
			e.readsComment()
			e.decrypts([]byte(tc.payload), nil)
			e.locks(nil)
			resolved := e.comment
			now := time.Now()
			resolved.ResolvedAt, resolved.ResolvedBy = &now, &e.caller.UserID
			e.store.EXPECT().ResolveComment(gomock.Any(), gomock.Any(), e.caller.UserID).Return(resolved, nil)
			e.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)

			view, err := e.setResolved(true)

			require.NoError(t, err)
			assert.Equal(t, "b", view.Body)
			assert.Equal(t, tc.wantPosition, view.Position)
		})
	}
}

// authoringAddCommentEnv adds the idempotency runner AddComment needs to the SetResolved wiring.
type authoringAddCommentEnv struct {
	*authoringCommentEnv
	keys *mocks.MockIdempotencyStore
	key  *write.Key
}

func newAuthoringAddCommentEnv(t *testing.T) *authoringAddCommentEnv {
	t.Helper()
	base := newAuthoringCommentEnv(t)
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	base.svc = New(Deps{Tx: tx, Store: base.store, Reads: base.reads, Tenders: base.tenders, Crypto: base.crypto,
		Evidence: base.evidence, Writes: write.NewRunner(tx, keys)})
	return &authoringAddCommentEnv{authoringCommentEnv: base, keys: keys, key: &write.Key{Value: "add-comment-key", Fingerprint: "fp"}}
}

func (e *authoringAddCommentEnv) add() (CommentView, error) {
	return e.svc.AddComment(context.Background(), e.caller, e.key, e.tender, e.section.ID, NewComment{CommentInput: CommentInput{Body: "b"}})
}

// seesTender answers the view-level Tender read of a replay.
func (e *authoringAddCommentEnv) seesTender() {
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}, nil)
}

// completedKey answers the key lookup with a finished first request that created the comment.
func (e *authoringAddCommentEnv) completedKey() {
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, e.key.Value).Return(&idempotency.Record{
		Fingerprint: e.key.Fingerprint, Result: &idempotency.Result{Status: 201, Type: resultComment, ID: e.comment.ID},
	}, nil)
}

func TestAddComment_TargetRefused_AnswersTheCodeAndWritesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(e *authoringAddCommentEnv)
		want  errcode.Code
	}{
		{name: "the caller holds less than edit access on a restricted Tender", want: errcode.GrantLevelInsufficient,
			setup: func(e *authoringAddCommentEnv) {
				e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
			}},
		{name: "the Tender is not visible to the caller", want: errcode.TenderNotFound,
			setup: func(e *authoringAddCommentEnv) {
				e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			}},
		{name: "the Section is not in the Tender", want: errcode.SectionNotFound,
			setup: func(e *authoringAddCommentEnv) {
				e.loadsTender()
				e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(authoring.Section{}, authoring.ErrNotFound)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringAddCommentEnv(t)
			e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, e.key.Value).Return(nil, nil)
			tc.setup(e)

			_, err := e.add()

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.want, got.Code, "no comment, key claim or evidence entry follows")
		})
	}
}

func TestAddComment_ReplayAfterAccessWasLost_AnswersTenderNotFoundAndReadsNothingStored(t *testing.T) {
	t.Parallel()
	e := newAuthoringAddCommentEnv(t)
	e.completedKey()
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

	view, err := e.add()

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.TenderNotFound, got.Code, "the strict store and encrypter fakes fail the test if the comment is read")
	assert.Equal(t, CommentView{}, view)
}

func TestAddComment_ReplayWithViewAccess_AnswersTheStoredCommentWithoutTheWriteChecks(t *testing.T) {
	t.Parallel()
	e := newAuthoringAddCommentEnv(t)
	e.completedKey()
	e.seesTender()
	e.readsComment()
	e.decrypts([]byte(`{"body":"stored body"}`), nil)

	view, err := e.add()

	require.NoError(t, err)
	assert.Equal(t, e.comment.ID, view.ID)
	assert.Equal(t, "stored body", view.Body)
}

func TestAddComment_ReplayOfAStoredCommentThatCannotBeRead_ReturnsTheErrorUnchanged(t *testing.T) {
	t.Parallel()
	unavailable := errcode.New(errcode.EncryptionUnavailable, "")
	cases := []struct {
		name  string
		setup func(e *authoringAddCommentEnv)
		check func(t *testing.T, err error)
	}{
		{name: "the stored row is gone", setup: func(e *authoringAddCommentEnv) {
			e.store.EXPECT().Comment(gomock.Any(), e.tenant, e.section.ID, e.comment.ID).Return(authoring.Comment{}, authoring.ErrNotFound)
		}, check: func(t *testing.T, err error) {
			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.CommentNotFound, got.Code)
		}},
		{name: "the decryption fails", setup: func(e *authoringAddCommentEnv) {
			e.readsComment()
			e.decrypts(nil, unavailable)
		}, check: func(t *testing.T, err error) {
			assert.Same(t, unavailable, err)
		}},
		{name: "the decrypted payload is not JSON", setup: func(e *authoringAddCommentEnv) {
			e.readsComment()
			e.decrypts([]byte(`not json`), nil)
		}, check: func(t *testing.T, err error) {
			var syntax *json.SyntaxError
			assert.True(t, errors.As(err, &syntax), "%v", err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringAddCommentEnv(t)
			e.completedKey()
			e.seesTender()
			tc.setup(e)

			_, err := e.add()

			require.Error(t, err)
			tc.check(t, err)
		})
	}
}
