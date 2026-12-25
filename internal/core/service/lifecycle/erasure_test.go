package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// ersRig is the erasure job over in-memory ports. A value is "enc:" plus its plain text, so each case reads back what the
// job sealed and under which table and row.
type ersRig struct {
	handovers *lifecyclemocks.MockErasureHandovers

	job      *Erasure
	store    *lifecyclemocks.MockErasureStore
	partners *commercialmocks.MockPartnerStore
	versions *lifecyclemocks.MockVersionEraser
	tenant   uuid.UUID
	req      lifecycle.PrivacyRequest

	tables                   map[string][]lifecycle.AuthoredRow
	pages                    int
	txs                      int
	redactors                map[string]int64
	drafts                   int64
	prefs                    int64
	held                     *string
	moved                    int
	swaps                    int
	locked                   int
	tenderGone               bool
	versionOK                bool
	versionErr               error
	entries                  []evidence.Draft
	events                   []port.Event
	completed                []map[string]int64
	notPending               bool
	sealedAs                 map[string][]string
	failDecrypt, failEncrypt error
	// fail names a port call that fails with the error.
	fail map[string]error
	// beforeReplace is another writer committing between a page's read and its write.
	beforeReplace func(table string)
	deadlock      bool
}

func ersPlain(s string) string { return "enc:" + s }

func newErsRig(t *testing.T, req lifecycle.PrivacyRequest) *ersRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &ersRig{
		store: lifecyclemocks.NewMockErasureStore(ctrl), partners: commercialmocks.NewMockPartnerStore(ctrl), versions: lifecyclemocks.NewMockVersionEraser(ctrl),
		tenant: req.TenantID, req: req, tables: map[string][]lifecycle.AuthoredRow{}, redactors: map[string]int64{}, sealedAs: map[string][]string{},
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
		r.txs++
		if r.deadlock {
			// A deadlock rolls the first run back and runs the function again.
			held := map[string][]lifecycle.AuthoredRow{}
			for table, rows := range r.tables {
				held[table] = slices.Clone(rows)
			}
			if err := fn(ctx); err != nil {
				return err
			}
			r.tables = held
		}
		return fn(ctx)
	}).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, table string, row uuid.UUID, plain []byte) (string, error) {
			if r.failEncrypt != nil {
				return "", r.failEncrypt
			}
			r.sealedAs[table] = append(r.sealedAs[table], row.String())
			return ersPlain(string(plain)), nil
		}).AnyTimes()
	crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			if r.failDecrypt != nil {
				return nil, r.failDecrypt
			}
			out := make([][]byte, len(items))
			for i, it := range items {
				out[i] = []byte(strings.TrimPrefix(it.Ciphertext, "enc:"))
			}
			return out, nil
		}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		return nil
	}).AnyTimes()
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Info(gomock.Any(), gomock.Any()).AnyTimes()

	r.store.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindErasure, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, string, int, time.Duration) ([]portlc.PrivacyClaim, error) {
			return []portlc.PrivacyClaim{{TenantID: r.tenant, RequestID: req.ID}}, nil
		}).AnyTimes()
	r.store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.PrivacyRequest, error) { return r.req, nil }).AnyTimes()
	r.store.EXPECT().AuthoredPage(gomock.Any(), gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, table string, _, _, after uuid.UUID, limit int) ([]lifecycle.AuthoredRow, error) {
			r.pages++
			if err := r.fail["page"]; err != nil {
				return nil, err
			}
			var out []lifecycle.AuthoredRow
			for _, row := range r.tables[table] {
				if strings.Compare(row.ID.String(), after.String()) > 0 && len(out) < limit {
					out = append(out, row)
				}
			}
			return out, nil
		}).AnyTimes()
	r.store.EXPECT().ReplaceProtected(gomock.Any(), gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, table string, _ uuid.UUID, changes []lifecycle.RowChange) (int64, error) {
			assert.LessOrEqual(t, len(changes), erasureRows, "a transaction changes at most 100 rows")
			if err := r.fail["replace"]; err != nil {
				return 0, err
			}
			if r.beforeReplace != nil {
				r.beforeReplace(table)
			}
			var n int64
			for _, c := range changes {
				for i, row := range r.tables[table] {
					if row.ID == c.ID && row.Protected == c.Old {
						r.tables[table][i].Protected = c.New
						n++
					}
				}
			}
			return n, nil
		}).AnyTimes()
	r.store.EXPECT().Redact(gomock.Any(), gomock.Any(), r.tenant, gomock.Any(), erasureRows).DoAndReturn(
		func(_ context.Context, table string, _, _ uuid.UUID, limit int) (int64, error) {
			if err := r.fail["redact"]; err != nil {
				return 0, err
			}
			n := min(r.redactors[table], int64(limit))
			r.redactors[table] -= n
			return n, nil
		}).AnyTimes()
	r.store.EXPECT().DeletePreferences(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (int64, error) { return r.prefs, r.fail["prefs"] }).AnyTimes()
	r.store.EXPECT().DeleteDrafts(gomock.Any(), r.tenant, gomock.Any(), erasureRows).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, limit int) (int64, error) {
			if err := r.fail["drafts"]; err != nil {
				return 0, err
			}
			n := min(r.drafts, int64(limit))
			r.drafts -= n
			return n, nil
		}).AnyTimes()
	r.store.EXPECT().LockTender(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) error {
		r.locked++
		if err := r.fail["lock"]; err != nil {
			return err
		}
		if r.tenderGone {
			return lifecycle.ErrNotFound
		}
		return nil
	}).AnyTimes()
	r.store.EXPECT().Complete(gomock.Any(), r.tenant, req.ID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, counts map[string]int64) (lifecycle.PrivacyRequest, bool, error) {
			if err := r.fail["complete"]; err != nil {
				return lifecycle.PrivacyRequest{}, false, err
			}
			if r.notPending {
				return lifecycle.PrivacyRequest{}, false, nil
			}
			r.completed = append(r.completed, counts)
			return r.req, true, nil
		}).AnyTimes()
	r.partners.EXPECT().Protected(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (*string, error) {
			if r.tenderGone {
				return nil, commercial.ErrNotFound
			}
			return r.held, r.fail["protected"]
		}).AnyTimes()
	r.partners.EXPECT().Replace(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, prev *string, next string) error {
			r.swaps++
			if err := r.fail["swap"]; err != nil {
				return err
			}
			if r.moved > 0 {
				r.moved--
				return commercial.ErrNotFound
			}
			require.Equal(t, r.held, prev, "the swap names the list the job read")
			r.held = &next
			return nil
		}).AnyTimes()
	r.versions.EXPECT().EraseVersion(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return r.versionOK, r.versionErr }).AnyTimes()

	r.handovers = lifecyclemocks.NewMockErasureHandovers(ctrl)
	r.job = NewErasure(ErasureDeps{Tx: tx, Store: r.store, Partners: r.partners, Handovers: r.handovers, Versions: r.versions, Crypto: crypto,
		Evidence: log, Outbox: outbox, Log: logger})
	r.job.now = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }
	return r
}

func ersUserRequest() lifecycle.PrivacyRequest {
	user := uuid.New()
	return lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: uuid.New(), Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectUser, SubjectUserID: &user}
}

func ersIDs(n int) []uuid.UUID {
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.Must(uuid.NewV7())
	}
	sort.Slice(ids, func(a, b int) bool { return ids[a].String() < ids[b].String() })
	return ids
}

func TestErasureTombstonesTheTextsAPersonAuthored(t *testing.T) {
	r := newErsRig(t, ersUserRequest())
	comments, gaps := ersIDs(250), ersIDs(1)
	for _, id := range comments {
		r.tables[lifecycle.TableComment] = append(r.tables[lifecycle.TableComment], lifecycle.AuthoredRow{ID: id, Protected: ersPlain(`{"body":"mine"}`)})
	}
	already := ersPlain(string(lifecycle.Tombstone(time.Now(), uuid.New())))
	r.tables[lifecycle.TableGap] = []lifecycle.AuthoredRow{{ID: gaps[0], Protected: already}}
	r.tables[lifecycle.TableWaiver] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ""}}
	items := ersIDs(2)
	for _, id := range items {
		r.tables[lifecycle.TableClarification] = append(r.tables[lifecycle.TableClarification], lifecycle.AuthoredRow{ID: id, Protected: ersPlain(`{"question":"mine"}`)})
	}
	r.redactors[lifecycle.TableDecision], r.redactors[lifecycle.TableResponse] = 150, 3
	r.prefs, r.drafts = 4, 230

	done, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, done)
	for _, row := range r.tables[lifecycle.TableComment] {
		plain := strings.TrimPrefix(row.Protected, "enc:")
		require.True(t, lifecycle.IsTombstone([]byte(plain)), "every comment is a tombstone")
	}
	assert.ElementsMatch(t, idStrings(comments), r.sealedAs[lifecycle.TableComment], "each is sealed under its own table and row")
	for _, row := range r.tables[lifecycle.TableClarification] {
		require.True(t, lifecycle.IsTombstone([]byte(strings.TrimPrefix(row.Protected, "enc:"))), "every Register item of the person is a tombstone")
	}
	assert.ElementsMatch(t, idStrings(items), r.sealedAs[lifecycle.TableClarification], "each is sealed under the register table and its row")
	assert.Equal(t, already, r.tables[lifecycle.TableGap][0].Protected, "a value that is already a tombstone is skipped")
	assert.Empty(t, r.sealedAs[lifecycle.TableGap])
	require.Len(t, r.completed, 1)
	assert.Equal(t, map[string]int64{
		lifecycle.TableComment: 250, lifecycle.TableGap: 0, lifecycle.TablePostBidItem: 0, lifecycle.TableWaiver: 0, lifecycle.TableEntryText: 0, lifecycle.TableClarification: 2,
		lifecycle.TableCompliance: 0, lifecycle.TableDecision: 150, lifecycle.TableResponse: 3, lifecycle.TablePreference: 4, lifecycle.TableDraft: 230,
	}, r.completed[0])
	require.Len(t, r.entries, 1)
	assert.Equal(t, lifecycle.EntryErasureApplied, r.entries[0].EntryType)
	assert.Equal(t, r.tenant, r.entries[0].ChainKey)
	assert.Equal(t, evidence.JobActor("erasure"), r.entries[0].Actor)
	require.Len(t, r.events, 1)
	assert.Equal(t, lifecycle.EventErasureApplied, r.events[0].Type)
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func TestErasureRerunChangesNothing(t *testing.T) {
	r := newErsRig(t, ersUserRequest())
	for _, id := range ersIDs(3) {
		r.tables[lifecycle.TableEntryText] = append(r.tables[lifecycle.TableEntryText], lifecycle.AuthoredRow{ID: id, Protected: ersPlain(`"text"`)})
	}
	_, err := r.job.RunOnce(context.Background())
	require.NoError(t, err)
	first := append([]lifecycle.AuthoredRow(nil), r.tables[lifecycle.TableEntryText]...)
	sealed := len(r.sealedAs[lifecycle.TableEntryText])

	_, err = r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, first, r.tables[lifecycle.TableEntryText])
	assert.Len(t, r.sealedAs[lifecycle.TableEntryText], sealed, "a second run seals nothing")
	assert.Equal(t, int64(0), r.completed[1][lifecycle.TableEntryText])
}

func TestErasureFailuresLeaveTheRequestPending(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*ersRig)
		want  string
	}{
		{name: "the key service cannot decrypt", setup: func(r *ersRig) { r.failDecrypt = errors.New("keys down") }, want: "keys down"},
		{name: "the key service cannot encrypt", setup: func(r *ersRig) { r.failEncrypt = errors.New("keys down") }, want: "keys down"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsRig(t, ersUserRequest())
			r.tables[lifecycle.TableComment] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ersPlain(`{"body":"x"}`)}}
			c.setup(r)

			done, err := r.job.RunOnce(context.Background())

			require.ErrorContains(t, err, c.want)
			assert.Zero(t, done)
			assert.Empty(t, r.completed)
			assert.Empty(t, r.entries)
			assert.Empty(t, r.events)
		})
	}
}

func TestErasureTombstonesARowChangedBetweenItsReadAndItsWrite(t *testing.T) {
	r := newErsRig(t, ersUserRequest())
	r.tables[lifecycle.TableComment] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ersPlain(`{"body":"mine"}`)}}
	writes := 0
	r.beforeReplace = func(table string) {
		if writes++; writes == 1 {
			r.tables[table][0].Protected = ersPlain(`{"body":"edited"}`)
		}
	}

	done, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.True(t, lifecycle.IsTombstone([]byte(strings.TrimPrefix(r.tables[lifecycle.TableComment][0].Protected, "enc:"))))
	assert.Equal(t, int64(1), r.completed[0][lifecycle.TableComment])
}

func TestErasureStaysPendingWhileARowKeepsChanging(t *testing.T) {
	r := newErsRig(t, ersUserRequest())
	r.tables[lifecycle.TableComment] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ersPlain(`{"body":"mine"}`)}}
	writes := 0
	r.beforeReplace = func(table string) {
		writes++
		r.tables[table][0].Protected = ersPlain(fmt.Sprintf(`{"body":"edit %d"}`, writes))
	}

	done, err := r.job.RunOnce(context.Background())

	require.Error(t, err)
	assert.Zero(t, done)
	assert.Empty(t, r.completed)
	assert.Equal(t, erasureRowAttempts, writes, "the page is read again a bounded number of times")
}

func TestErasureCountsARowOnceWhenItsTransactionRunsAgain(t *testing.T) {
	r := newErsRig(t, ersUserRequest())
	r.tables[lifecycle.TableComment] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ersPlain(`{"body":"mine"}`)}}
	r.prefs = 2
	r.deadlock = true

	done, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, done)
	require.NotEmpty(t, r.completed)
	counts := r.completed[len(r.completed)-1]
	assert.Equal(t, int64(1), counts[lifecycle.TableComment])
	assert.Equal(t, int64(2), counts[lifecycle.TablePreference])
}

func TestErasureRequestAnotherRunCompletedFirstChangesNothing(t *testing.T) {
	r := newErsRig(t, ersUserRequest())
	r.notPending = true

	done, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Zero(t, done)
	assert.Empty(t, r.entries)
	assert.Empty(t, r.events)
}

func ersContactRequest() (lifecycle.PrivacyRequest, uuid.UUID, uuid.UUID) {
	tender, entry := uuid.New(), uuid.New()
	kind := lifecycle.OwnerTenderPartner
	return lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: uuid.New(), Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectContact, ContactOwnerKind: &kind, ContactOwnerID: &tender, ContactEntryID: &entry}, tender, entry
}

func ersPartners(t *testing.T, entry uuid.UUID, contact *string) *string {
	t.Helper()
	list := commercial.Partners{
		{ID: uuid.New(), Organisation: "Other", SharePct: "10", ContactName: prvPtr("Keep Me"), Contributions: []commercial.Contribution{}, EntryVersion: 1},
		{ID: entry, Organisation: "Acme", SharePct: "30", Lead: true, ContactName: contact, Contributions: []commercial.Contribution{}, EntryVersion: 2},
	}
	b, err := json.Marshal(list)
	require.NoError(t, err)
	s := ersPlain(string(b))
	return &s
}

func TestErasureRemovesTheSenderOfAHandover(t *testing.T) {
	sealed := func(content lifecycle.HandoverContent) *string {
		b, err := content.Encode()
		require.NoError(t, err)
		s := ersPlain(string(b))
		return &s
	}
	withSender := sealed(lifecycle.HandoverContent{Subject: "Enquiry", Sender: prvPtr("jane@example.com"), Text: "Please bid"})
	cases := []struct {
		name    string
		stored  lifecycle.Handover
		missing error
		written bool
	}{
		{name: "the sender is removed and the mail stays", stored: lifecycle.Handover{Protected: withSender}, written: true},
		{name: "no sender is left", stored: lifecycle.Handover{Protected: sealed(lifecycle.HandoverContent{Subject: "Enquiry"})}},
		{name: "the text is cleared"},
		{name: "the handover is gone", missing: lifecycle.ErrNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, handover, _ := ersContactRequest()
			kind := lifecycle.OwnerHandoverSender
			req.ContactOwnerKind = &kind
			r := newErsRig(t, req)
			c.stored.ID = handover
			r.handovers.EXPECT().GetHandover(gomock.Any(), r.tenant, handover).Return(c.stored, c.missing)
			var written string
			if c.written {
				r.handovers.EXPECT().Protected(gomock.Any(), r.tenant, handover, gomock.Any()).DoAndReturn(
					func(_ context.Context, _, _ uuid.UUID, ciphertext string) error {
						written = ciphertext
						return nil
					})
			}

			done, err := r.job.RunOnce(context.Background())

			require.NoError(t, err)
			assert.Equal(t, 1, done)
			if !c.written {
				assert.Empty(t, r.completed[0])
				return
			}
			got, err := lifecycle.DecodeHandoverContent([]byte(strings.TrimPrefix(written, "enc:")))
			require.NoError(t, err)
			assert.Nil(t, got.Sender)
			assert.Equal(t, "Please bid", got.Text)
			assert.Equal(t, []string{handover.String()}, r.sealedAs["handover"])
			assert.Equal(t, int64(1), r.completed[0]["handover"])
		})
	}
}

func TestErasureOfAHandoverSenderStaysPendingWhenItFails(t *testing.T) {
	req, _, _ := ersContactRequest()
	kind := lifecycle.OwnerHandoverSender
	req.ContactOwnerKind = &kind
	r := newErsRig(t, req)
	r.handovers.EXPECT().GetHandover(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Handover{}, assert.AnError)

	done, err := r.job.RunOnce(context.Background())

	require.ErrorIs(t, err, assert.AnError)
	assert.Zero(t, done)
}

func TestErasureBlanksThePartnerContactAndKeepsTheEntry(t *testing.T) {
	req, _, entry := ersContactRequest()
	r := newErsRig(t, req)
	r.held = ersPartners(t, entry, prvPtr("Jane Doe"))
	r.moved = 2

	done, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, 3, r.swaps, "the list is read again after each swap that finds it changed")
	var got commercial.Partners
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(*r.held, "enc:")), &got))
	require.Len(t, got, 2)
	assert.Equal(t, entry, got[1].ID, "the entry id stays")
	assert.Nil(t, got[1].ContactName)
	assert.Equal(t, "Acme", got[1].Organisation)
	assert.Equal(t, "Keep Me", *got[0].ContactName, "another entry is untouched")
	assert.Equal(t, int64(1), r.completed[0]["tender_partner"])
	assert.Equal(t, 3, r.locked, "each swap holds the Tender lock")
}

func TestErasureOfAContactThatIsGoneChangesNothing(t *testing.T) {
	req, _, entry := ersContactRequest()
	cases := []struct {
		name  string
		setup func(*ersRig)
	}{
		{name: "the Tender has no partner", setup: func(*ersRig) {}},
		{name: "the entry is not in the list", setup: func(r *ersRig) { r.held = ersPartners(t, uuid.New(), prvPtr("x")) }},
		{name: "the contact is already erased", setup: func(r *ersRig) { r.held = ersPartners(t, entry, nil) }},
		{name: "the Tender is gone", setup: func(r *ersRig) { r.tenderGone = true }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsRig(t, req)
			c.setup(r)

			done, err := r.job.RunOnce(context.Background())

			require.NoError(t, err)
			assert.Equal(t, 1, done)
			assert.Zero(t, r.swaps)
			assert.Empty(t, r.completed[0])
		})
	}
}

func TestErasureOfAContactGivesUpWhenTheListKeepsMoving(t *testing.T) {
	req, _, entry := ersContactRequest()
	r := newErsRig(t, req)
	r.held = ersPartners(t, entry, prvPtr("Jane"))
	r.moved = 10

	done, err := r.job.RunOnce(context.Background())

	require.ErrorIs(t, err, errPartnerListMoved)
	assert.Zero(t, done)
	assert.Equal(t, partnerSwapAttempts, r.swaps)
}

func TestErasureOfAContactRefusesAListItCannotRead(t *testing.T) {
	req, _, _ := ersContactRequest()
	cases := []struct {
		name  string
		setup func(*ersRig)
	}{
		{name: "decrypt fails", setup: func(r *ersRig) { r.held = prvPtr(ersPlain("[]")); r.failDecrypt = errors.New("keys down") }},
		{name: "the list is not JSON", setup: func(r *ersRig) { r.held = prvPtr(ersPlain("not json")) }},
		{name: "encrypt fails", setup: func(r *ersRig) {
			r.held = ersPartners(t, *req.ContactEntryID, prvPtr("x"))
			r.failEncrypt = errors.New("keys down")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsRig(t, req)
			c.setup(r)

			_, err := r.job.RunOnce(context.Background())

			require.Error(t, err)
			assert.Empty(t, r.completed)
		})
	}
}

func TestErasureOfADocumentVersion(t *testing.T) {
	version := uuid.New()
	req := lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: uuid.New(), Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectDocumentVersion, DocumentVersionID: &version}
	cases := []struct {
		name   string
		purged bool
		err    error
		counts map[string]int64
	}{
		{name: "a version the purge removes", purged: true, counts: map[string]int64{"document_version": 1}},
		{name: "a version that is already purged", counts: map[string]int64{}},
		{name: "a version a record cites since the request", err: errors.New("cited")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newErsRig(t, req)
			r.versionOK, r.versionErr = c.purged, c.err

			done, err := r.job.RunOnce(context.Background())

			if c.err != nil {
				require.ErrorIs(t, err, c.err)
				assert.Zero(t, done)
				assert.Empty(t, r.completed, "the request stays pending")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.counts, r.completed[0])
		})
	}
}

func TestErasureCompletesAVersionRequestWhoseVersionTheRetentionPurgeRemoved(t *testing.T) {
	req := lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: uuid.New(), Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectDocumentVersion}
	r := newErsRig(t, req)
	r.versionErr = errors.New("the Documents module is not called for a version that is gone")

	done, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, map[string]int64{}, r.completed[0])
}

func TestErasureRefusesAnUnknownSubjectKind(t *testing.T) {
	req := ersUserRequest()
	req.SubjectKind = "robot"
	r := newErsRig(t, req)

	_, err := r.job.RunOnce(context.Background())

	require.ErrorContains(t, err, "unknown subject kind")
}

func TestErasureReportsAFailedClaimAndAFailedRequestRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockErasureStore(ctrl)
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Error(gomock.Any(), gomock.Any())
	tenant, id := uuid.New(), uuid.New()
	gomock.InOrder(
		store.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindErasure, erasureRequests, erasureLease).Return(nil, errors.New("claim failed")),
		store.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindErasure, erasureRequests, erasureLease).Return([]portlc.PrivacyClaim{{TenantID: tenant, RequestID: id}}, nil),
	)
	store.EXPECT().PrivacyRequest(gomock.Any(), tenant, id).Return(lifecycle.PrivacyRequest{}, errors.New("read failed"))
	job := NewErasure(ErasureDeps{Store: store, Log: logger})

	_, err := job.RunOnce(context.Background())
	require.ErrorContains(t, err, "claim failed")

	_, err = job.RunOnce(context.Background())
	require.ErrorContains(t, err, "read failed")

	// The strict store and gauge hold no expectation for the age: a failed claim ends the run before it.
	stuck := lifecyclemocks.NewMockErasureStore(ctrl)
	stuck.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindErasure, erasureRequests, erasureLease).Return(nil, errors.New("claim failed"))
	n, err := NewErasure(ErasureDeps{Store: stuck, Metrics: lifecyclemocks.NewMockErasureBacklogMetrics(ctrl)}).RunOnce(context.Background())
	require.Error(t, err)
	assert.Zero(t, n)
}

func TestErasureSetsTheOldestPendingAgeAfterTheRun(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockErasureStore(ctrl), lifecyclemocks.NewMockErasureBacklogMetrics(ctrl)
	gomock.InOrder(
		store.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindErasure, erasureRequests, erasureLease).Return(nil, nil),
		store.EXPECT().OldestPendingErasureAge(gomock.Any()).Return(26*time.Hour, nil),
		gauge.EXPECT().ErasureOldestPendingAge(26*time.Hour),
	)

	_, err := NewErasure(ErasureDeps{Store: store, Metrics: gauge}).RunOnce(context.Background())

	require.NoError(t, err)
}

func TestErasureKeepsTheGaugeWhenTheAgeReadFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockErasureStore(ctrl), lifecyclemocks.NewMockErasureBacklogMetrics(ctrl)
	down := errors.New("database down")
	store.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindErasure, erasureRequests, erasureLease).Return(nil, nil)
	store.EXPECT().OldestPendingErasureAge(gomock.Any()).Return(time.Duration(0), down)

	_, err := NewErasure(ErasureDeps{Store: store, Metrics: gauge}).RunOnce(context.Background())

	require.ErrorIs(t, err, down, "the gauge is not set, so gomock fails the test if it is")
}

func TestErasureFailureOfAPortLeavesTheRequestPending(t *testing.T) {
	down := errors.New("database down")
	user := []string{"page", "replace", "redact", "prefs", "drafts", "complete"}
	for _, call := range user {
		t.Run("a user and "+call, func(t *testing.T) {
			r := newErsRig(t, ersUserRequest())
			r.tables[lifecycle.TableComment] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ersPlain(`{"body":"x"}`)}}
			r.fail = map[string]error{call: down}

			done, err := r.job.RunOnce(context.Background())

			require.ErrorContains(t, err, "database down")
			assert.Zero(t, done)
			assert.Empty(t, r.events)
		})
	}
	for _, call := range []string{"protected", "swap", "lock"} {
		t.Run("a contact and "+call, func(t *testing.T) {
			req, _, entry := ersContactRequest()
			r := newErsRig(t, req)
			r.held = ersPartners(t, entry, prvPtr("Jane"))
			r.fail = map[string]error{call: down}

			done, err := r.job.RunOnce(context.Background())

			require.ErrorContains(t, err, "database down")
			assert.Zero(t, done)
			assert.Empty(t, r.completed)
		})
	}
}
