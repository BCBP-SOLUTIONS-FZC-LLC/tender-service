package lifecycle

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	libkeys "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

type sarRig struct {
	// src issues a new data key for each export object (a key seals one content per part number, LLD §7.2.19).
	src     *datakey.Source
	job     *SubjectAccess
	store   *lifecyclemocks.MockSubjectAccessStore
	tenant  uuid.UUID
	req     lifecycle.PrivacyRequest
	tables  map[string][]lifecycle.AuthoredRow
	entries []portlc.EvidenceRef
	// ranges are the partition ranges the evidence read asked for, in call order.
	ranges  []evidenceRange
	uploads []portlc.UploadedVersion
	prefs   []portlc.Preference
	// restricted names the restricted Tenders; granted the Tenders the requester may view.
	restricted []uuid.UUID
	granted    map[uuid.UUID]bool
	objects    map[string][]byte
	deleted    []string
	expired    []portlc.PrivacyClaim
	expireErr  error
	deleteErr  error
	putErr     error
	log        []evidence.Draft
	completed  int
	days       []int
	grantCalls int
	// noClaims makes the pending claim answer none.
	noClaims bool
	// shortGrants makes the grant check answer fewer grants than it was asked.
	shortGrants bool
	// fail names a port call that fails with the error.
	fail map[string]error
}

func newSarRig(t *testing.T) *sarRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	user, requester := uuid.New(), uuid.New()
	r := &sarRig{
		store: lifecyclemocks.NewMockSubjectAccessStore(ctrl), tenant: uuid.New(), tables: map[string][]lifecycle.AuthoredRow{},
		granted: map[uuid.UUID]bool{}, objects: map[string][]byte{}, src: datakey.NewSource(t),
	}
	r.req = lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: r.tenant, Kind: lifecycle.PrivacyKindSubjectAccess, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectUser, SubjectUserID: &user, RequestedBy: requester}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			if err := r.fail["decrypt"]; err != nil {
				return nil, err
			}
			out := make([][]byte, len(items))
			for i, it := range items {
				out[i] = []byte(strings.TrimPrefix(it.Ciphertext, "enc:"))
			}
			return out, nil
		}).AnyTimes()
	keys := mocks.NewMockRecordKeys(ctrl)
	keys.EXPECT().RecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID) (*libenv.DataKey, error) {
			if err := r.fail["datakey"]; err != nil {
				return nil, err
			}
			return r.src.Key(r.req.ID), nil
		}).AnyTimes()
	keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, wrapped string) (*libenv.DataKey, error) {
			return r.src.Unwrap(r.req.ID, libkeys.WrappedKey(wrapped)), nil
		}).AnyTimes()
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string, _ map[string]string) (string, error) {
		return "up-" + key, errors.Join(r.putErr, r.fail["start"])
	}).AnyTimes()
	objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), gomock.Any(), int32(1), gomock.Any()).DoAndReturn(
		func(_ context.Context, key, _ string, _ int32, body []byte) error {
			r.objects[key] = body
			return r.fail["part"]
		}).AnyTimes()
	objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, string, string) (string, error) { return "v1", r.fail["complete_upload"] }).AnyTimes()
	objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").DoAndReturn(func(_ context.Context, key, _ string) (io.ReadCloser, error) {
		b, ok := r.objects[key]
		if !ok {
			return nil, port.ErrObjectMissing
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	}).AnyTimes()
	removal := mocks.NewMockRetentionObjects(ctrl)
	removal.EXPECT().DeleteDocumentObject(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string) error {
		r.deleted = append(r.deleted, key)
		return r.deleteErr
	}).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
		r.grantCalls++
		if len(pairs) > 50 {
			return nil, errors.New("more than 50 pairs")
		}
		if err := r.fail["grants"]; err != nil {
			return nil, err
		}
		if r.shortGrants {
			return nil, nil
		}
		out := make([]access.Grant, len(pairs))
		for i, p := range pairs {
			assert.Equal(t, r.req.RequestedBy, p.UserID, "the grant is the requester's")
			if r.granted[p.TenderID] {
				out[i] = access.Grant{Level: access.LevelView}
			}
		}
		return out, nil
	}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.log = append(r.log, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()

	r.store.EXPECT().ClaimPrivacyRequests(gomock.Any(), lifecycle.PrivacyKindSubjectAccess, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, string, int, time.Duration) ([]portlc.PrivacyClaim, error) {
			if err := r.fail["claim"]; err != nil {
				return nil, err
			}
			if r.noClaims {
				return nil, nil
			}
			return []portlc.PrivacyClaim{{TenantID: r.tenant, RequestID: r.req.ID}}, nil
		}).AnyTimes()
	// One run claims at most 100 expired exports (LLD §19.5 step 9).
	r.store.EXPECT().ClaimExpiredExports(gomock.Any(), 100).DoAndReturn(
		func(context.Context, int) ([]portlc.PrivacyClaim, error) { return r.expired, r.fail["claim_expired"] }).AnyTimes()
	r.store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.PrivacyRequest, error) {
			return r.req, r.fail["request"]
		}).AnyTimes()
	r.store.EXPECT().AuthoredPage(gomock.Any(), gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, table string, _, _, after uuid.UUID, limit int) ([]lifecycle.AuthoredRow, error) {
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
	r.store.EXPECT().FirstEvidenceAt(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (time.Time, bool, error) {
			if err := r.fail["first"]; err != nil {
				return time.Time{}, false, err
			}
			var first time.Time
			for _, e := range r.entries {
				if first.IsZero() || e.OccurredAt.Before(first) {
					first = e.OccurredAt
				}
			}
			return first, !first.IsZero(), nil
		}).AnyTimes()
	r.store.EXPECT().EvidenceByActor(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, from, until, afterAt time.Time, afterID uuid.UUID, limit int) ([]portlc.EvidenceRef, error) {
			if err := r.fail["entries"]; err != nil {
				return nil, err
			}
			r.ranges = append(r.ranges, evidenceRange{from, until})
			var out []portlc.EvidenceRef
			for _, e := range r.entries {
				inRange := !e.OccurredAt.Before(from) && e.OccurredAt.Before(until)
				past := e.OccurredAt.After(afterAt) || (e.OccurredAt.Equal(afterAt) && strings.Compare(e.ID.String(), afterID.String()) > 0)
				if inRange && past && len(out) < limit {
					out = append(out, e)
				}
			}
			return out, nil
		}).AnyTimes()
	r.store.EXPECT().UploadedVersions(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, _ time.Time, afterID uuid.UUID, limit int) ([]portlc.UploadedVersion, error) {
			if err := r.fail["versions"]; err != nil {
				return nil, err
			}
			var out []portlc.UploadedVersion
			for _, v := range r.uploads {
				if strings.Compare(v.EntryID.String(), afterID.String()) > 0 && len(out) < limit {
					out = append(out, v)
				}
			}
			return out, nil
		}).AnyTimes()
	r.store.EXPECT().Preferences(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) ([]portlc.Preference, error) {
			return r.prefs, r.fail["prefs"]
		}).AnyTimes()
	r.store.EXPECT().Restricted(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
			if err := r.fail["restricted"]; err != nil {
				return nil, err
			}
			var out []uuid.UUID
			for _, id := range ids {
				for _, x := range r.restricted {
					if x == id {
						out = append(out, id)
					}
				}
			}
			return out, nil
		}).AnyTimes()
	r.store.EXPECT().CompleteExport(gomock.Any(), r.tenant, r.req.ID, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, key string, size int64, hash string, days int) (lifecycle.PrivacyRequest, bool, error) {
			if err := r.fail["complete"]; err != nil {
				return lifecycle.PrivacyRequest{}, false, err
			}
			r.completed++
			r.days = append(r.days, days)
			// The request row the download reads keeps the size and hash the job recorded.
			r.req.ExportPlainSize, r.req.ExportPlainHash = &size, &hash
			done := r.req
			at := time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC)
			done.ExportObjectKey, done.ExportExpiresAt, done.State = &key, &at, lifecycle.PrivacyCompleted
			return done, true, nil
		}).AnyTimes()
	r.store.EXPECT().ExpireExport(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return true, r.expireErr }).AnyTimes()

	r.job = NewSubjectAccess(SubjectAccessDeps{Tx: tx, Store: r.store, Grants: grants, Crypto: crypto, RecordKeys: keys, Objects: objects, Removal: removal,
		Evidence: log, Log: logger, Days: 30})
	r.job.now = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }
	return r
}

// export reads back the document the job put in the bucket.
func (r *sarRig) export(t *testing.T) map[string]any {
	t.Helper()
	body := r.objects[lifecycle.ExportObjectKeyOf(r.tenant, r.req.ID)]
	require.NotEmpty(t, body, "the job put the export")
	n := int(uint32(body[0])<<24 | uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3]))
	wrapped := string(body[4 : 4+n])
	plain, err := r.job.d.RecordKeys.UnwrapRecordsDataKey(context.Background(), r.tenant, exportKeyTable, r.req.ID, wrapped)
	require.NoError(t, err)
	got, err := io.ReadAll(envelope.NewDecryptReader(plain, envelope.PlainSize(int64(len(body[4+n:]))), bytes.NewReader(body[4+n:])))
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(got, &doc))
	return doc
}

func TestSubjectAccessBuildsTheExport(t *testing.T) {
	r := newSarRig(t)
	open, hidden, shown := uuid.New(), uuid.New(), uuid.New()
	ids := ersIDs(4)
	tomb := "enc:" + string(lifecycle.Tombstone(time.Now(), uuid.New()))
	r.tables[lifecycle.TableComment] = []lifecycle.AuthoredRow{
		{ID: ids[0], TenderID: &open, Protected: `enc:{"body":"open comment"}`},
		{ID: ids[1], TenderID: &hidden, Protected: `enc:{"body":"secret one"}`},
		{ID: ids[2], TenderID: &hidden, Protected: `enc:{"body":"secret two"}`},
		{ID: ids[3], TenderID: &open, Protected: tomb},
	}
	r.tables[lifecycle.TablePostBidItem] = []lifecycle.AuthoredRow{{ID: uuid.New(), TenderID: &shown, Protected: "enc:123"}}
	r.tables[lifecycle.TableDecision] = []lifecycle.AuthoredRow{
		{ID: uuid.New(), TenderID: &open, Protected: lifecycle.Redacted},
		{ID: uuid.New(), TenderID: &open, Protected: `enc:{"rationale":"go"}`},
	}
	r.tables[lifecycle.TableWaiver] = []lifecycle.AuthoredRow{{ID: uuid.New(), Protected: ""}}
	r.tables[lifecycle.TableClarification] = []lifecycle.AuthoredRow{
		{ID: uuid.New(), TenderID: &open, Protected: `enc:{"question":"open question"}`},
		{ID: uuid.New(), TenderID: &hidden, Protected: `enc:{"question":"secret question"}`},
		{ID: uuid.New(), TenderID: &open, Protected: tomb},
	}
	r.entries = []portlc.EvidenceRef{{ID: uuid.New(), OccurredAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), ChainKey: open, Seq: 4, EntryType: "CommentPosted"}}
	name := "bid.pdf"
	r.uploads = []portlc.UploadedVersion{
		{EntryID: uuid.New(), OccurredAt: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), VersionID: uuid.New(), Name: &name, TenderID: &hidden},
		{EntryID: uuid.New(), OccurredAt: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), VersionID: uuid.New(), Name: &name, TenderID: &shown, Recorded: true},
		// A file of a held handover has no entry and no Tender.
		{EntryID: uuid.New(), OccurredAt: time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), VersionID: uuid.New(), Name: &name},
	}
	r.prefs = []portlc.Preference{{Capability: "summarise", Automation: true}}
	r.restricted = []uuid.UUID{hidden, shown}
	r.granted[shown] = true

	n, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	doc := r.export(t)
	assert.Equal(t, r.req.SubjectUserID.String(), doc["subject_id"])
	assert.Len(t, doc["evidence_entries"], 1)
	require.Len(t, doc["uploaded_versions"], 2, "the version of the restricted Tender without a grant is withheld")
	uploaded := doc["uploaded_versions"].([]any)
	assert.Contains(t, uploaded[0], "entry_id")
	assert.NotContains(t, uploaded[1], "entry_id", "no entry records the held file")
	assert.Len(t, doc["drafting_preferences"], 1)
	var kinds []string
	for _, x := range doc["texts"].([]any) {
		kinds = append(kinds, x.(map[string]any)["kind"].(string))
	}
	assert.ElementsMatch(t, []string{lifecycle.TableComment, lifecycle.TablePostBidItem, lifecycle.TableClarification, lifecycle.TableDecision}, kinds,
		"a tombstone, the redaction marker and an empty value are left out, and the withheld comments are not listed")
	assert.Equal(t, []any{
		map[string]any{"tender_id": hidden.String(), "kind": "clarification_item", "count": float64(1), "withheld": true},
		map[string]any{"tender_id": hidden.String(), "kind": "comment", "count": float64(2), "withheld": true},
		map[string]any{"tender_id": hidden.String(), "kind": "document_version", "count": float64(1), "withheld": true},
	}, doc["withheld"])
	for _, x := range doc["texts"].([]any) {
		if x.(map[string]any)["kind"] == lifecycle.TablePostBidItem {
			assert.Equal(t, "123", x.(map[string]any)["text"], "a post-bid text stays a string")
		}
	}
	require.Len(t, r.log, 1)
	assert.Equal(t, lifecycle.EntrySubjectAccessCompleted, r.log[0].EntryType)
	assert.Equal(t, evidence.JobActor("subject_access"), r.log[0].Actor)
	assert.Equal(t, []int{30}, r.days)
	assert.Equal(t, 1, r.grantCalls, "one batch call for the restricted Tenders")
}

func TestSubjectAccessWithholdsTheEntriesOfARestrictedTender(t *testing.T) {
	r := newSarRig(t)
	hidden, shown := uuid.New(), uuid.New()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	r.entries = []portlc.EvidenceRef{
		{ID: uuid.New(), OccurredAt: at, ChainKey: hidden, Seq: 1, EntryType: "CommentPosted"},
		{ID: uuid.New(), OccurredAt: at.Add(time.Second), ChainKey: hidden, Seq: 2, EntryType: "CommentPosted"},
		{ID: uuid.New(), OccurredAt: at.Add(2 * time.Second), ChainKey: shown, Seq: 1, EntryType: "CommentPosted"},
		{ID: uuid.New(), OccurredAt: at.Add(3 * time.Second), ChainKey: r.tenant, Seq: 1, EntryType: "UserSignedIn"},
	}
	r.restricted = []uuid.UUID{hidden, shown, r.tenant}
	r.granted[shown] = true

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	doc := r.export(t)
	var chains []any
	for _, x := range doc["evidence_entries"].([]any) {
		chains = append(chains, x.(map[string]any)["chain_key"])
	}
	assert.ElementsMatch(t, []any{shown.String(), r.tenant.String()}, chains, "the tenant chain is never withheld")
	assert.Equal(t, []any{
		map[string]any{"tender_id": hidden.String(), "kind": "evidence_entry", "count": float64(2), "withheld": true},
	}, doc["withheld"])
}

func TestSubjectAccessAsksForTheGrantsOfManyRestrictedTendersInBatchesOfFifty(t *testing.T) {
	r := newSarRig(t)
	for i, id := range ersIDs(120) {
		r.entries = append(r.entries, portlc.EvidenceRef{ID: uuid.New(), OccurredAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), ChainKey: id, Seq: 1, EntryType: "CommentPosted"})
		r.restricted = append(r.restricted, id)
		r.granted[id] = i == 110
	}

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 3, r.grantCalls)
	doc := r.export(t)
	assert.Len(t, doc["evidence_entries"], 1, "the grant of the third batch is read")
	assert.Len(t, doc["withheld"], 119)
}

func TestSubjectAccessWithholdsNothingWhenNoTenderIsRestricted(t *testing.T) {
	r := newSarRig(t)
	tender := uuid.New()
	r.tables[lifecycle.TableGap] = []lifecycle.AuthoredRow{{ID: uuid.New(), TenderID: &tender, Protected: `enc:{"description":"d"}`}}

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	doc := r.export(t)
	assert.Empty(t, doc["withheld"])
	assert.Len(t, doc["texts"], 1)
	assert.Zero(t, r.grantCalls, "no grant call without a restricted Tender")
}

func TestSubjectAccessPagesLongLists(t *testing.T) {
	r := newSarRig(t)
	for _, id := range ersIDs(subjectAccessEvidence + 5) {
		r.entries = append(r.entries, portlc.EvidenceRef{ID: id, OccurredAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), ChainKey: uuid.New(), EntryType: "E"})
	}
	for _, id := range ersIDs(subjectAccessPage * 2) {
		r.tables[lifecycle.TableGap] = append(r.tables[lifecycle.TableGap], lifecycle.AuthoredRow{ID: id, Protected: `enc:{"d":"x"}`})
		r.uploads = append(r.uploads, portlc.UploadedVersion{EntryID: id, OccurredAt: time.Now(), VersionID: uuid.New()})
	}

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	doc := r.export(t)
	assert.Len(t, doc["evidence_entries"], subjectAccessEvidence+5)
	assert.Len(t, doc["texts"], subjectAccessPage*2)
	assert.Len(t, doc["uploaded_versions"], subjectAccessPage*2)
}

func TestSubjectAccessIgnoresARequestThatIsNotPending(t *testing.T) {
	r := newSarRig(t)
	r.req.State = lifecycle.PrivacyCompleted

	n, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Empty(t, r.objects)
	assert.Empty(t, r.log)
}

func TestSubjectAccessFailureLeavesTheRequestPending(t *testing.T) {
	r := newSarRig(t)
	r.putErr = errors.New("bucket down")

	n, err := r.job.RunOnce(context.Background())

	require.ErrorContains(t, err, "bucket down")
	assert.Zero(t, n)
	assert.Zero(t, r.completed)
	assert.Empty(t, r.log)
}

func TestSubjectAccessRemovesExpiredExports(t *testing.T) {
	cases := []struct {
		name      string
		deleteErr error
		expireErr error
		want      int
		wantErr   string
	}{
		{name: "an expired export", want: 1},
		{name: "an object that cannot be deleted stays for the next run", deleteErr: errors.New("bucket down"), wantErr: "bucket down"},
		{name: "a request that cannot be marked expired", expireErr: errors.New("database down"), wantErr: "database down"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newSarRig(t)
			r.noClaims = true
			expired := portlc.PrivacyClaim{TenantID: r.tenant, RequestID: uuid.New()}
			r.expired = []portlc.PrivacyClaim{expired}
			r.deleteErr, r.expireErr = c.deleteErr, c.expireErr

			n, err := r.job.RunOnce(context.Background())

			assert.Equal(t, c.want, n)
			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, []string{lifecycle.ExportObjectKeyOf(r.tenant, expired.RequestID)}, r.deleted)
		})
	}
}

func TestSubjectExportDownload(t *testing.T) {
	admin := func(r *sarRig) identity.Identity {
		return identity.Identity{TenantID: r.tenant, UserID: r.req.RequestedBy, Roles: []string{identity.RoleTenantAdmin}}
	}
	cases := []struct {
		name  string
		setup func(*sarRig)
		id    func(*sarRig) identity.Identity
		want  errcode.Code
	}{
		{name: "a completed export"},
		{name: "an admin other than the requester", id: func(r *sarRig) identity.Identity {
			return identity.Identity{TenantID: r.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
		}, want: errcode.RoleInsufficient},
		{name: "an export past its expiry", setup: func(r *sarRig) {
			at := r.job.now().Add(-time.Minute)
			r.req.ExportExpiresAt = &at
		}, want: errcode.PrivacyRequestNotFound},
		{name: "an export at the instant it expires", setup: func(r *sarRig) {
			at := r.job.now()
			r.req.ExportExpiresAt = &at
		}, want: errcode.PrivacyRequestNotFound},
		{name: "an export with no expiry", setup: func(r *sarRig) { r.req.ExportExpiresAt = nil }},
		{name: "a completed request with no export key", setup: func(r *sarRig) { r.req.ExportObjectKey = nil }, want: errcode.PrivacyRequestNotFound},
		{name: "a request still pending", setup: func(r *sarRig) { r.req.State = lifecycle.PrivacyPending }, want: errcode.PrivacyRequestNotFound},
		{name: "an expired request", setup: func(r *sarRig) { r.req.State = lifecycle.PrivacyExpired }, want: errcode.PrivacyRequestNotFound},
		{name: "an erasure request", setup: func(r *sarRig) { r.req.Kind = lifecycle.PrivacyKindErasure }, want: errcode.PrivacyRequestNotFound},
		{name: "an export object that is gone", setup: func(r *sarRig) { clear(r.objects) }, want: errcode.PrivacyRequestNotFound},
		{name: "a caller who is no Tenant Admin", id: func(r *sarRig) identity.Identity {
			return identity.Identity{TenantID: r.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		}, want: errcode.RoleInsufficient},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newSarRig(t)
			_, err := r.job.RunOnce(context.Background())
			require.NoError(t, err)
			key := lifecycle.ExportObjectKeyOf(r.tenant, r.req.ID)
			r.req.State, r.req.ExportObjectKey = lifecycle.PrivacyCompleted, &key
			until := r.job.now().Add(24 * time.Hour)
			r.req.ExportExpiresAt = &until
			if c.setup != nil {
				c.setup(r)
			}
			store := lifecyclemocks.NewMockPrivacyStore(gomock.NewController(t))
			store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(r.req, nil).AnyTimes()
			svc := NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: store, RecordKeys: r.job.d.RecordKeys, Objects: r.job.d.Objects, Now: r.job.now})
			id := admin(r)
			if c.id != nil {
				id = c.id(r)
			}

			got, err := svc.Download(context.Background(), id, r.req.ID)

			if c.want != (errcode.Code{}) {
				e, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, c.want, e.Code)
				return
			}
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, json.Unmarshal(got, &doc))
			assert.Equal(t, r.req.ID.String(), doc["request_id"])
		})
	}
}

func TestSubjectExportDownloadRefusals(t *testing.T) {
	r := newSarRig(t)
	_, err := r.job.RunOnce(context.Background())
	require.NoError(t, err)
	key := lifecycle.ExportObjectKeyOf(r.tenant, r.req.ID)
	header := r.objects[key]
	wrappedKey := string(header[4 : 4+int(binary.BigEndian.Uint32(header))])
	r.req.State, r.req.ExportObjectKey = lifecycle.PrivacyCompleted, &key
	id := identity.Identity{TenantID: r.tenant, UserID: r.req.RequestedBy, Roles: []string{identity.RoleTenantOwner}}
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockPrivacyStore(ctrl)
	store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(r.req, nil).AnyTimes()
	store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, gomock.Any()).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound).AnyTimes()
	tx := r.job.d.Tx

	cases := []struct {
		name    string
		keys    func() port.RecordKeys
		objects func() port.ObjectStore
		reqID   uuid.UUID
		want    errcode.Code
		plain   string
		// tenant, when set, is the caller's tenant in place of the request's own.
		tenant uuid.UUID
		// storeErr, when set, is what the store answers for the request read.
		storeErr error
		// cause, when set, stays in the answered error.
		cause error
	}{
		{name: "an unknown request", reqID: uuid.New(), want: errcode.PrivacyRequestNotFound},
		{name: "another tenant's request", reqID: r.req.ID, tenant: uuid.New(), want: errcode.PrivacyRequestNotFound, objects: func() port.ObjectStore {
			return mocks.NewMockObjectStore(ctrl)
		}},
		{name: "a request row the store cannot read", reqID: r.req.ID, storeErr: errors.New("store down"), plain: "store down", objects: func() port.ObjectStore {
			return mocks.NewMockObjectStore(ctrl)
		}},
		{name: "a bucket that fails", reqID: r.req.ID, want: errcode.ObjectStoreUnavailable, objects: func() port.ObjectStore {
			o := mocks.NewMockObjectStore(ctrl)
			o.EXPECT().Get(gomock.Any(), key, "").Return(nil, errors.New("bucket down"))
			return o
		}},
		{name: "a body that breaks off", reqID: r.req.ID, want: errcode.ObjectStoreUnavailable, objects: func() port.ObjectStore {
			o := mocks.NewMockObjectStore(ctrl)
			o.EXPECT().Get(gomock.Any(), key, "").Return(io.NopCloser(&brokenReader{}), nil)
			return o
		}},
		{name: "an object that is no export", reqID: r.req.ID, want: errcode.EncryptionUnavailable, cause: envelope.ErrTampered, objects: func() port.ObjectStore {
			o := mocks.NewMockObjectStore(ctrl)
			o.EXPECT().Get(gomock.Any(), key, "").Return(io.NopCloser(strings.NewReader("ab")), nil)
			return o
		}},
		{name: "a key the key service cannot unwrap", reqID: r.req.ID, want: errcode.EncryptionUnavailable, cause: errKeysDown, keys: func() port.RecordKeys {
			k := mocks.NewMockRecordKeys(ctrl)
			k.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID, wrappedKey).Return(nil, errKeysDown)
			return k
		}},
		{name: "an unwrap the key service refuses as a service defect", reqID: r.req.ID, want: errcode.InternalError, cause: errKeysDown, keys: func() port.RecordKeys {
			k := mocks.NewMockRecordKeys(ctrl)
			k.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID, wrappedKey).Return(nil, errcode.Wrap(errcode.InternalError, "", errKeysDown))
			return k
		}},
		{name: "a key that does not open the document", reqID: r.req.ID, want: errcode.EncryptionUnavailable, cause: envelope.ErrTampered, keys: func() port.RecordKeys {
			k := mocks.NewMockRecordKeys(ctrl)
			k.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID, wrappedKey).Return(r.src.Key(uuid.New()), nil)
			return k
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			keys, objects := r.job.d.RecordKeys, r.job.d.Objects
			if c.keys != nil {
				keys = c.keys()
			}
			if c.objects != nil {
				objects = c.objects()
			}

			var st portlc.PrivacyStore = store
			caller, tx := id, tx
			if c.tenant != uuid.Nil {
				caller.TenantID = c.tenant
				other := mocks.NewMockTransactor(ctrl)
				other.EXPECT().RunInTenantTx(gomock.Any(), c.tenant, gomock.Any()).DoAndReturn(
					func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
				tx = other
				elsewhere := lifecyclemocks.NewMockPrivacyStore(ctrl)
				elsewhere.EXPECT().PrivacyRequest(gomock.Any(), c.tenant, c.reqID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)
				st = elsewhere
			}
			if c.storeErr != nil {
				failing := lifecyclemocks.NewMockPrivacyStore(ctrl)
				failing.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, c.reqID).Return(lifecycle.PrivacyRequest{}, c.storeErr)
				st = failing
			}

			_, err := NewSubjectExports(SubjectExportDeps{Tx: tx, Store: st, RecordKeys: keys, Objects: objects}).Download(context.Background(), caller, c.reqID)

			require.Error(t, err)
			if c.storeErr != nil {
				assert.ErrorIs(t, err, c.storeErr, "the store error is returned unchanged")
				_, isCode := errcode.As(err)
				assert.False(t, isCode)
				return
			}
			if c.want != (errcode.Code{}) {
				e, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, c.want, e.Code)
				if c.cause != nil {
					assert.ErrorIs(t, err, c.cause, "the cause stays in the error")
				}
				return
			}
			assert.ErrorContains(t, err, c.plain)
		})
	}
}

var errKeysDown = errors.New("keys down")

type brokenReader struct{}

func (*brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestSubjectExportDownloadCountsATamperedObjectOnce(t *testing.T) {
	r := newSarRig(t)
	_, err := r.job.RunOnce(context.Background())
	require.NoError(t, err)
	key := lifecycle.ExportObjectKeyOf(r.tenant, r.req.ID)
	header := r.objects[key]
	wrappedKey := string(header[4 : 4+int(binary.BigEndian.Uint32(header))])
	r.req.State, r.req.ExportObjectKey = lifecycle.PrivacyCompleted, &key
	id := identity.Identity{TenantID: r.tenant, UserID: r.req.RequestedBy, Roles: []string{identity.RoleTenantOwner}}
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockPrivacyStore(ctrl)
	store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(r.req, nil).AnyTimes()

	t.Run("a tampered export is counted once", func(t *testing.T) {
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		keys := mocks.NewMockRecordKeys(ctrl)
		keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID, wrappedKey).Return(r.src.Key(uuid.New()), nil)
		_, err := NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: store, RecordKeys: keys, Objects: r.job.d.Objects, Metrics: m}).Download(context.Background(), id, r.req.ID)
		require.ErrorIs(t, err, envelope.ErrTampered)
	})
	t.Run("an export that lost its trailing parts is counted once", func(t *testing.T) {
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		cut := *r.req.ExportPlainSize + envelope.PartSize
		row := r.req
		row.ExportPlainSize = &cut
		st := lifecyclemocks.NewMockPrivacyStore(ctrl)
		st.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(row, nil)
		_, err := NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: st, RecordKeys: r.job.d.RecordKeys, Objects: r.job.d.Objects, Metrics: m}).Download(context.Background(), id, r.req.ID)
		require.ErrorIs(t, err, envelope.ErrTampered, "the row records more plain bytes than the object holds (LLD §7.2.19)")
	})
	t.Run("an export that differs from the hash of its row is counted once", func(t *testing.T) {
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		other := strings.Repeat("0", 64)
		row := r.req
		row.ExportPlainHash = &other
		st := lifecyclemocks.NewMockPrivacyStore(ctrl)
		st.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(row, nil)
		_, err := NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: st, RecordKeys: r.job.d.RecordKeys, Objects: r.job.d.Objects, Metrics: m}).Download(context.Background(), id, r.req.ID)
		require.ErrorIs(t, err, envelope.ErrTampered)
	})
	t.Run("an export too short to hold its wrapped key is counted once", func(t *testing.T) {
		for _, body := range []string{"ab", "\x00\x00\x01\x00short"} {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			m.EXPECT().DecryptFailure("tampered").Times(1)
			objects := mocks.NewMockObjectStore(ctrl)
			objects.EXPECT().Get(gomock.Any(), key, "").Return(io.NopCloser(strings.NewReader(body)), nil)
			_, err := NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: store, RecordKeys: r.job.d.RecordKeys, Objects: objects, Metrics: m}).Download(context.Background(), id, r.req.ID)
			require.ErrorIs(t, err, errcode.New(errcode.EncryptionUnavailable, ""))
		}
	})
	t.Run("a clean export is not counted", func(t *testing.T) {
		m := mocks.NewMockMetrics(gomock.NewController(t))
		_, err := NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: store, RecordKeys: r.job.d.RecordKeys, Objects: r.job.d.Objects, Metrics: m}).Download(context.Background(), id, r.req.ID)
		require.NoError(t, err)
	})
}

func TestSubjectExportDownloadClosesTheDataKey(t *testing.T) {
	r := newSarRig(t)
	_, err := r.job.RunOnce(context.Background())
	require.NoError(t, err)
	key := lifecycle.ExportObjectKeyOf(r.tenant, r.req.ID)
	header := r.objects[key]
	wrappedKey := string(header[4 : 4+int(binary.BigEndian.Uint32(header))])
	completed := r.req
	completed.State, completed.ExportObjectKey = lifecycle.PrivacyCompleted, &key
	id := identity.Identity{TenantID: r.tenant, UserID: r.req.RequestedBy, Roles: []string{identity.RoleTenantOwner}}
	noHash := completed
	noHash.ExportPlainHash = nil

	for name, row := range map[string]lifecycle.PrivacyRequest{"a served export": completed, "a row with no hash": noHash} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store := lifecyclemocks.NewMockPrivacyStore(ctrl)
			store.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(row, nil)
			opened := r.src.Unwrap(r.req.ID, libkeys.WrappedKey(wrappedKey))
			keys := mocks.NewMockRecordKeys(ctrl)
			keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, exportKeyTable, r.req.ID, wrappedKey).Return(opened, nil)

			_, _ = NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: store, RecordKeys: keys, Objects: r.job.d.Objects}).Download(context.Background(), id, r.req.ID)

			assert.True(t, datakey.Closed(opened))
		})
	}
}

func TestSubjectExportDownloadRefusesARowWithoutSizeAndHash(t *testing.T) {
	r := newSarRig(t)
	_, err := r.job.RunOnce(context.Background())
	require.NoError(t, err)
	key := lifecycle.ExportObjectKeyOf(r.tenant, r.req.ID)
	row := r.req
	row.State, row.ExportObjectKey, row.ExportPlainSize, row.ExportPlainHash = lifecycle.PrivacyCompleted, &key, nil, nil
	st := lifecyclemocks.NewMockPrivacyStore(gomock.NewController(t))
	st.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, r.req.ID).Return(row, nil)
	id := identity.Identity{TenantID: r.tenant, UserID: r.req.RequestedBy, Roles: []string{identity.RoleTenantOwner}}
	_, err = NewSubjectExports(SubjectExportDeps{Tx: r.job.d.Tx, Store: st, RecordKeys: r.job.d.RecordKeys, Objects: r.job.d.Objects}).Download(context.Background(), id, r.req.ID)
	assert.ErrorContains(t, err, "keeps no size or hash")
	_, isCode := errcode.As(err)
	assert.False(t, isCode, "a damaged row is a 500")
}

func TestTextJSONKeepsStoredJSONAndQuotesPlainText(t *testing.T) {
	cases := []struct {
		table, plain, want string
	}{
		{lifecycle.TableComment, `{"a":1}`, `{"a":1}`},
		{lifecycle.TableEntryText, `"quoted"`, `"quoted"`},
		{lifecycle.TableEntryText, `plain words`, `"plain words"`},
		{lifecycle.TableClarification, `{"question":"q"}`, `{"question":"q"}`},
		{lifecycle.TablePostBidItem, `42`, `"42"`},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, string(textJSON(c.table, []byte(c.plain))), c.table+" "+c.plain)
	}
}

func TestSubjectAccessFailureOfAPortLeavesTheRequestPending(t *testing.T) {
	down := errors.New("peer down")
	tender := uuid.New()
	for _, call := range []string{"request", "first", "entries", "page", "decrypt", "versions", "prefs", "restricted", "grants", "datakey", "start", "part", "complete_upload", "complete"} {
		t.Run(call, func(t *testing.T) {
			r := newSarRig(t)
			r.tables[lifecycle.TableGap] = []lifecycle.AuthoredRow{{ID: uuid.New(), TenderID: &tender, Protected: `enc:{"d":"x"}`}}
			r.uploads = []portlc.UploadedVersion{{EntryID: uuid.New(), OccurredAt: time.Now(), VersionID: uuid.New(), TenderID: &tender}}
			r.entries = []portlc.EvidenceRef{{ID: uuid.New(), OccurredAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), EntryType: "E"}}
			r.restricted = []uuid.UUID{tender}
			r.fail = map[string]error{call: down}

			n, err := r.job.RunOnce(context.Background())

			require.ErrorContains(t, err, "peer down")
			assert.Zero(t, n)
			assert.Empty(t, r.log, "no completion entry")
		})
	}
	t.Run("a claim", func(t *testing.T) {
		r := newSarRig(t)
		r.fail = map[string]error{"claim": down}
		_, err := r.job.RunOnce(context.Background())
		require.ErrorContains(t, err, "peer down")
	})
	t.Run("an expiry claim", func(t *testing.T) {
		r := newSarRig(t)
		r.fail = map[string]error{"claim_expired": down}
		_, err := r.job.RunOnce(context.Background())
		require.ErrorContains(t, err, "peer down")
	})
	t.Run("a grant check that answers fewer grants than Tenders", func(t *testing.T) {
		r := newSarRig(t)
		r.tables[lifecycle.TableGap] = []lifecycle.AuthoredRow{{ID: uuid.New(), TenderID: &tender, Protected: `enc:{"d":"x"}`}}
		r.restricted, r.shortGrants = []uuid.UUID{tender}, true
		_, err := r.job.RunOnce(context.Background())
		require.ErrorContains(t, err, "answered 0 of 1")
	})
}

func TestEvidenceMonthsSpanTheMonthOfTheFirstEntryToTheMonthAfterNow(t *testing.T) {
	utc := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	tests := []struct {
		name       string
		first, now time.Time
		want       []evidenceRange
	}{
		{"one month and the next", utc(2026, 12, 3, 4), utc(2026, 12, 15, 10), []evidenceRange{
			{utc(2026, 12, 1, 0), utc(2027, 1, 1, 0)}, {utc(2027, 1, 1, 0), utc(2027, 2, 1, 0)}}},
		{"across a year end", utc(2026, 11, 30, 23), utc(2027, 1, 1, 0), []evidenceRange{
			{utc(2026, 11, 1, 0), utc(2026, 12, 1, 0)}, {utc(2026, 12, 1, 0), utc(2027, 1, 1, 0)},
			{utc(2027, 1, 1, 0), utc(2027, 2, 1, 0)}, {utc(2027, 2, 1, 0), utc(2027, 3, 1, 0)}}},
		{"a first entry in another zone is read in UTC", time.Date(2026, 3, 1, 1, 0, 0, 0, time.FixedZone("p", 2*3600)), utc(2026, 3, 5, 0),
			[]evidenceRange{{utc(2026, 2, 1, 0), utc(2026, 3, 1, 0)}, {utc(2026, 3, 1, 0), utc(2026, 4, 1, 0)}, {utc(2026, 4, 1, 0), utc(2026, 5, 1, 0)}}},
		{"a first entry after now ends at its own month", utc(2027, 2, 20, 0), utc(2026, 12, 15, 0), []evidenceRange{{utc(2027, 2, 1, 0), utc(2027, 3, 1, 0)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, evidenceMonths(tc.first, tc.now))
		})
	}
}

func TestSubjectAccessReadsEvidenceOnePartitionRangeAtATime(t *testing.T) {
	r := newSarRig(t)
	utc := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }
	ids := ersIDs(4)
	r.entries = []portlc.EvidenceRef{
		{ID: ids[0], OccurredAt: utc(2026, 11, 30), EntryType: "A"}, {ID: ids[1], OccurredAt: utc(2026, 10, 2), EntryType: "B"},
		{ID: ids[2], OccurredAt: utc(2026, 12, 1), EntryType: "C"}, {ID: ids[3], OccurredAt: utc(2026, 10, 2), EntryType: "D"},
	}

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	month := func(m time.Month) evidenceRange {
		return evidenceRange{time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, m+1, 1, 0, 0, 0, 0, time.UTC)}
	}
	assert.Equal(t, []evidenceRange{month(10), month(11), month(12), month(13)}, r.ranges, "one bounded read per month from the oldest entry to the month after now, no month skipped")
	var types []string
	for _, e := range r.export(t)["evidence_entries"].([]any) {
		types = append(types, e.(map[string]any)["entry_type"].(string))
	}
	require.Len(t, types, 4)
	assert.ElementsMatch(t, []string{"B", "D"}, types[:2], "the oldest month comes first")
	assert.Equal(t, []string{"A", "C"}, types[2:], "months follow in order")
}

func TestSubjectAccessReadsNoEvidenceRangeForAnActorWithoutEntries(t *testing.T) {
	r := newSarRig(t)

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Empty(t, r.ranges)
	assert.Empty(t, r.export(t)["evidence_entries"])
}

func TestSubjectAccessPagesEvidenceInsideARange(t *testing.T) {
	r := newSarRig(t)
	for _, id := range ersIDs(subjectAccessEvidence + 5) {
		r.entries = append(r.entries, portlc.EvidenceRef{ID: id, OccurredAt: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), EntryType: "E"})
	}
	r.entries = append(r.entries, portlc.EvidenceRef{ID: uuid.New(), OccurredAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), EntryType: "F"})

	_, err := r.job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Len(t, r.export(t)["evidence_entries"], subjectAccessEvidence+6)
	assert.Len(t, r.ranges, 4, "two reads for the full month, one for December, one for the month after")
}
