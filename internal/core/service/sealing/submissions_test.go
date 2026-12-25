package sealing_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	platformseal "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

type subDownloadRig struct {
	// key seals the one object a test builds (a key seals one content per part number, LLD §7.2.19).
	key     *libenv.DataKey
	svc     *svcseal.Submissions
	sealed  *mocks.MockSealedObjects
	keys    *mocks.MockRecordKeys
	metrics *mocks.MockMetrics
	log     *mocks.MockLogger
	id      identity.Identity
	rec     sealing.Submission
	plain   []byte
}

func newSubDownloadRig(t *testing.T) *subDownloadRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tenant, tender := uuid.New(), uuid.New()
	plain := []byte(`{"record":{"kind":"client_letter"}}`)
	sum := sha256.Sum256(plain)
	r := &subDownloadRig{
		sealed: mocks.NewMockSealedObjects(ctrl), keys: mocks.NewMockRecordKeys(ctrl), metrics: mocks.NewMockMetrics(ctrl), log: mocks.NewMockLogger(ctrl),
		id:    identity.Identity{TenantID: tenant, UserID: uuid.New()},
		rec:   sealing.Submission{ID: uuid.New(), TenantID: tenant, TenderID: tender, SealedObjectKey: "tenants/t/submissions/s/record.json", SealedHash: hex.EncodeToString(sum[:])},
		plain: plain, key: datakey.New(t),
	}
	store := sealingmocks.NewMockSubmissionStore(ctrl)
	store.EXPECT().Submission(gomock.Any(), tenant, r.rec.ID).Return(r.rec, nil)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, TenantID: tenant}, nil)
	r.svc = svcseal.NewSubmissions(svcseal.SubmissionDeps{Tenders: tenders, Store: store, Sealed: r.sealed, RecordKeys: r.keys, Metrics: r.metrics, Log: r.log})
	return r
}

func (r *subDownloadRig) ciphertext(t *testing.T, plain []byte) []byte {
	t.Helper()
	sealed, err := envelope.SealAll(r.key, plain)
	require.NoError(t, err)
	return sealed
}

// logged expects one error line that names the record.
func (r *subDownloadRig) logged(t *testing.T) {
	t.Helper()
	r.log.EXPECT().Error(gomock.Any(), gomock.Any()).Do(func(_ string, fields map[string]any) {
		assert.Equal(t, r.rec.ID, fields["record_id"])
	})
}

func (r *subDownloadRig) content(t *testing.T) error {
	t.Helper()
	got, err := r.svc.Content(context.Background(), r.id, r.rec.TenderID, r.rec.ID)
	if err == nil {
		_ = got.Body.Close()
	} else {
		assert.Nil(t, got.Body, "a refused download carries no bytes")
	}
	return err
}

func requireCode(t *testing.T, err error, want errcode.Code) {
	t.Helper()
	got, ok := errcode.As(err)
	require.True(t, ok, "want a coded error, got %v", err)
	assert.Equal(t, want.Name(), got.Code.Name())
}

func TestSubmissionsContent_SealedCopyFailsItsIntegrityCheck_AnswersEvidenceIntegrityFailedAndCounts(t *testing.T) {
	flipped := func(b []byte) []byte { c := bytes.Clone(b); c[len(c)-1] ^= 1; return c }
	cases := []struct {
		name   string
		reason string
		setup  func(t *testing.T, r *subDownloadRig)
	}{
		{"the sealed object is missing from the bucket", "missing", func(_ *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(nil, nil, port.ErrObjectMissing)
		}},
		{"the object carries no wrapped data key", "missing", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{}, nil)
		}},
		{"the ciphertext fails authentication", "mismatch", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(flipped(r.ciphertext(t, r.plain)), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(r.key, nil)
		}},
		{"the opened record differs from the hash the row keeps", "mismatch", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, []byte("another record")), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(r.key, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubDownloadRig(t)
			tc.setup(t, r)
			r.metrics.EXPECT().EvidenceIntegrityFailure("submission", tc.reason)
			if tc.name == "the ciphertext fails authentication" {
				r.metrics.EXPECT().DecryptFailure("tampered").Times(1)
			}
			r.logged(t)

			err := r.content(t)

			requireCode(t, err, errcode.EvidenceIntegrityFailed)
		})
	}
}

func TestSubmissionsContent_OutageOfAPeer_StaysUnavailableAndCountsNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, r *subDownloadRig)
		want  errcode.Code
	}{
		{"the object store read fails", func(_ *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(nil, nil, errors.New("store down"))
		}, errcode.ObjectStoreUnavailable},
		{"the key service cannot unwrap the data key", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
		}, errcode.EncryptionUnavailable},
		{"the key service answers no data key", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(nil, nil)
		}, errcode.EncryptionUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubDownloadRig(t) // no expectation on the metrics or the log: any call fails the test
			tc.setup(t, r)

			requireCode(t, r.content(t), tc.want)
		})
	}
}

type subReturnablesRig struct {
	svc     *svcseal.Submissions
	store   *sealingmocks.MockSubmissionStore
	reader  *documentsmocks.MockReturnableReader
	id      identity.Identity
	tender  lifecycle.Tender
	require func(kind sealing.SubmissionKind) error
}

func newSubReturnablesRig(t *testing.T) *subReturnablesRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &subReturnablesRig{
		store: sealingmocks.NewMockSubmissionStore(ctrl), reader: documentsmocks.NewMockReturnableReader(ctrl),
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New()},
	}
	r.tender = lifecycle.Tender{ID: uuid.New(), TenantID: r.id.TenantID}
	r.svc = svcseal.NewSubmissions(svcseal.SubmissionDeps{Store: r.store, Returnables: r.reader})
	r.require = func(kind sealing.SubmissionKind) error {
		return r.svc.CheckReturnables(context.Background(), r.id, r.tender, kind)
	}
	return r
}

// outcome is the code the check answers, empty when it lets the record through.
func (r *subReturnablesRig) outcome(kind sealing.SubmissionKind) string {
	if e, ok := errcode.As(r.require(kind)); ok {
		return e.Code.Name()
	}
	return ""
}

func (r *subReturnablesRig) stop(on bool) {
	r.store.EXPECT().ReturnablesHardStop(gomock.Any(), r.id.TenantID).Return(on, nil)
}

func (r *subReturnablesRig) fields(fields ...documents.KeyField) {
	r.reader.EXPECT().Returnables(gomock.Any(), r.id, r.tender.ID).Return(documents.KeyVersion{}, fields, nil)
}

func TestSubmissionsCheckReturnables_OfferKinds_RefusedOnlyWhileStopIsOnAndARequiredReturnableIsOutstanding(t *testing.T) {
	supplied := documents.ReturnableSupplied
	outstanding := documents.KeyField{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound}
	done := documents.KeyField{Key: "power_of_attorney", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound, ReturnableMark: &supplied}
	notRequired := documents.KeyField{Key: "tender_security", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeNoSupport}
	elsewhere := documents.KeyField{Key: "submission_envelopes", Group: "general", Outcome: documents.OutcomeFound}
	for _, kind := range []sealing.SubmissionKind{sealing.SubmissionMainOffer, sealing.SubmissionRevisedOffer} {
		t.Run(string(kind)+" with an outstanding returnable", func(t *testing.T) {
			r := newSubReturnablesRig(t)
			r.stop(true)
			r.fields(done, outstanding)

			requireCode(t, r.require(kind), errcode.ReturnablesOutstanding)
		})
		t.Run(string(kind)+" with every required returnable marked", func(t *testing.T) {
			r := newSubReturnablesRig(t)
			r.stop(true)
			r.fields(done, notRequired, elsewhere)

			assert.Empty(t, r.outcome(kind))
		})
		t.Run(string(kind)+" with no Key Tender Information version", func(t *testing.T) {
			r := newSubReturnablesRig(t)
			r.stop(true)
			r.reader.EXPECT().Returnables(gomock.Any(), r.id, r.tender.ID).Return(documents.KeyVersion{}, nil, errcode.New(errcode.KeyInformationNotFound, ""))

			assert.Empty(t, r.outcome(kind))
		})
		t.Run(string(kind)+" with the stop off reads no returnable", func(t *testing.T) {
			r := newSubReturnablesRig(t)
			r.stop(false)

			assert.Empty(t, r.outcome(kind), "an outstanding returnable is listed in the sealed record only")
		})
	}
}

func TestSubmissionsCheckReturnables_OtherKind_ReadsNothing(t *testing.T) {
	r := newSubReturnablesRig(t)

	assert.Empty(t, r.outcome(sealing.SubmissionClientLetter), "no settings and no returnables are read")
}

func TestSubmissionsCheckReturnables_PeerFails_AnswersTheFailure(t *testing.T) {
	down := errors.New("peer down")
	t.Run("the settings read", func(t *testing.T) {
		r := newSubReturnablesRig(t)
		r.store.EXPECT().ReturnablesHardStop(gomock.Any(), r.id.TenantID).Return(false, down)

		assert.ErrorIs(t, r.require(sealing.SubmissionMainOffer), down)
	})
	t.Run("the returnables read", func(t *testing.T) {
		r := newSubReturnablesRig(t)
		r.stop(true)
		r.reader.EXPECT().Returnables(gomock.Any(), r.id, r.tender.ID).Return(documents.KeyVersion{}, nil, down)

		assert.ErrorIs(t, r.require(sealing.SubmissionRevisedOffer), down)
	})
}

func TestSubmissionsContent_IntactSealedCopy_StreamsTheRecord(t *testing.T) {
	r := newSubDownloadRig(t)
	r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
	r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(r.key, nil)

	got, err := r.svc.Content(context.Background(), r.id, r.rec.TenderID, r.rec.ID)
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, r.plain, body)
}

// subPkgRig is Submissions over mocks, with a reader of submission packages unless built without one (phase 1). Reads
// answer in any number; the seal, the object puts and the package locks are recorded so a refusal can show that none ran.
type subPkgRig struct {
	svc      *svcseal.Submissions
	store    *sealingmocks.MockSubmissionStore
	reader   *commercialmocks.MockPackageReader
	objects  *mocks.MockPackageObjects
	id       identity.Identity
	tender   lifecycle.Tender
	artifact uuid.UUID
	also     uuid.UUID // a second sealed artifact of the Tender, when a test names one
	proof    uuid.UUID
	sentAt   time.Time
	role     string
	info     documents.KeyInformation
	infoErr  error
	known    map[uuid.UUID]sealing.Submission
	inserted []sealing.Submission
	putBody  []byte
	// open opens the data key the latest record was sealed under, as a later reader does.
	open      func() *libenv.DataKey
	putRetain time.Time
	putMeta   map[string]string
	// claimed is the key row a repeat finds; nil is a first attempt.
	claimed  *idempotency.Record
	issuer   *sealingmocks.MockPackageIssuer
	events   []port.Event
	locked   []string
	lockedAt []time.Time
	// dataKeyErr is what the key service answers for a data key; closedKey hands out a key that cannot seal.
	dataKeyErr error
	closedKey  bool
}

func newSubPkgRig(t *testing.T, withReader bool) *subPkgRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &subPkgRig{
		store: sealingmocks.NewMockSubmissionStore(ctrl), reader: commercialmocks.NewMockPackageReader(ctrl), objects: mocks.NewMockPackageObjects(ctrl),
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, artifact: uuid.New(), proof: uuid.New(),
		sentAt: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), role: sealing.RoleCompiledOffer, infoErr: documents.ErrNotFound,
		known: map[uuid.UUID]sealing.Submission{},
	}
	r.tender = lifecycle.Tender{ID: uuid.New(), TenantID: r.id.TenantID, State: lifecycle.StateActive}
	deliverable := uuid.New()

	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	idem := mocks.NewMockIdempotencyStore(ctrl)
	idem.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	idem.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, string, string, *time.Time) (*idempotency.Record, error) {
			return r.claimed, nil
		}).AnyTimes()
	idem.EXPECT().TakeOver(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	idem.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	idem.EXPECT().Release(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.tender.ID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, identity.Identity, uuid.UUID, access.Level, bool) (lifecycle.Tender, error) {
			return r.tender, nil
		}).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), r.tender.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) { return r.tender, nil }).AnyTimes()
	tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	moves := lifecyclemocks.NewMockSubmissionMoves(ctrl)
	moves.EXPECT().ApplySubmission(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	r.store.EXPECT().ReturnablesHardStop(gomock.Any(), gomock.Any()).Return(false, nil).AnyTimes()
	r.store.EXPECT().SealedArtifacts(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, ids []uuid.UUID) ([]sealing.SealedArtifactRef, error) {
			var out []sealing.SealedArtifactRef
			for _, id := range ids {
				if id == r.artifact || id == r.also {
					out = append(out, sealing.SealedArtifactRef{ID: id, DeliverableID: deliverable, SealedHash: "artifact-hash", SealedAt: r.sentAt})
				}
			}
			return out, nil
		}).AnyTimes()
	r.store.EXPECT().LatestRevisedOfferMake(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	r.store.EXPECT().DocumentVersions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
		[]sealing.DocumentRef{{ID: r.proof, Role: sealing.RoleProofOfDelivery, ContentHash: "proof-hash"}}, nil).AnyTimes()
	r.store.EXPECT().CurrentEnvelopes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	r.store.EXPECT().InsertSubmission(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, s sealing.Submission) error {
		r.inserted = append(r.inserted, s)
		r.known[s.ID] = s
		return nil
	}).AnyTimes()
	r.store.EXPECT().Submission(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _, id uuid.UUID) (sealing.Submission, error) {
		if s, ok := r.known[id]; ok {
			return s, nil
		}
		return sealing.Submission{}, sealing.ErrNotFound
	}).AnyTimes()

	roles := authoringmocks.NewMockRoledDeliverables(ctrl)
	roles.EXPECT().DeliverableRole(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (portauth.DeliverableRole, error) {
			return portauth.DeliverableRole{Role: r.role}, nil
		}).AnyTimes()
	hooks := authoringmocks.NewMockSubmissionHooks(ctrl)
	hooks.EXPECT().SealedInputs(gomock.Any(), gomock.Any(), gomock.Any()).Return(portauth.SubmissionInputs{}, nil).AnyTimes()
	keys := documentsmocks.NewMockKeyReader(ctrl)
	keys.EXPECT().LatestKeyInformation(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (documents.KeyVersion, documents.KeyInformation, error) {
			return documents.KeyVersion{}, r.info, r.infoErr
		}).AnyTimes()
	cited := documentsmocks.NewMockCitedMarker(ctrl)
	cited.EXPECT().MarkCited(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	cited.EXPECT().CheckCitable(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	records := sealingmocks.NewMockRecordSealer(ctrl)
	records.EXPECT().Record(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, v any) (sealing.Seal, error) {
		canonical, err := platformseal.Canonical(v)
		if err != nil {
			return sealing.Seal{}, err
		}
		sum := sha256.Sum256(canonical)
		return sealing.Seal{Version: 1, Canonical: canonical, Hash: hex.EncodeToString(sum[:]), Signature: []byte("sig"), KeyVersion: 1,
			Token: []byte("token"), TSAProfile: "platform", SealedAt: r.sentAt}, nil
	}).AnyTimes()
	dataKeys := mocks.NewMockRecordKeys(ctrl)
	// Every record is sealed under a key of its own: a key seals one content per part number (LLD §7.2.19).
	src := datakey.NewSource(t)
	dataKeys.EXPECT().RecordsDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) (*libenv.DataKey, error) {
			if r.dataKeyErr != nil {
				return nil, r.dataKeyErr
			}
			key := src.Key(row)
			if r.closedKey {
				key.Close()
			}
			r.open = func() *libenv.DataKey { return src.Unwrap(row, key.Wrapped()) }
			return key, nil
		}).AnyTimes()
	sealed := mocks.NewMockSealedObjects(ctrl)
	sealed.EXPECT().PutSealed(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, body []byte, retain time.Time, meta map[string]string) error {
			r.putBody, r.putRetain, r.putMeta = body, retain, meta
			return nil
		}).AnyTimes()
	sealed.EXPECT().GetSealed(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, string) ([]byte, map[string]string, error) {
		if r.putMeta == nil {
			return nil, nil, port.ErrObjectMissing
		}
		return r.putBody, r.putMeta, nil
	}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{Seq: 1}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, e port.Event) error {
		r.events = append(r.events, e)
		return nil
	}).AnyTimes()
	r.issuer = sealingmocks.NewMockPackageIssuer(ctrl)

	deps := svcseal.SubmissionDeps{
		Packages: r.issuer,
		Tx:       tx, Store: r.store, Tenders: tenders, Moves: moves, Roles: roles, Authoring: hooks, Keys: keys, Cited: cited,
		Sealer: records, RecordKeys: dataKeys, Sealed: sealed, Evidence: log, Outbox: outbox,
		Writes: write.NewRunner(tx, idem), LockYears: 7, Lease: time.Minute,
	}
	if withReader {
		deps.PackageReader, deps.PackageObjects = r.reader, r.objects
	}
	r.svc = svcseal.NewSubmissions(deps)
	return r
}

func (r *subPkgRig) offer(pkg *uuid.UUID) sealing.SubmissionBody {
	kind := sealing.ProofPortalReceipt
	return sealing.SubmissionBody{Kind: sealing.SubmissionMainOffer, Channel: "portal", SentAt: r.sentAt, ProofDocumentVersion: &r.proof, ProofKind: &kind,
		ArtifactIDs: []uuid.UUID{r.artifact}, SubmissionPackageID: pkg}
}

func (r *subPkgRig) pkg(change ...func(*portcomm.OfferPackage)) portcomm.OfferPackage {
	p := portcomm.OfferPackage{ID: uuid.New(), TenderID: r.tender.ID, Kind: string(sealing.SubmissionMainOffer), ArtifactIDs: []uuid.UUID{r.artifact},
		Assembled: true, Hash: "package-hash", RulesHash: "rules-hash", ObjectKeys: []string{"packages/a/archive", "packages/a/converted-1"}}
	for _, c := range change {
		c(&p)
	}
	return p
}

// reads makes the reader answer the package, as many times as asked.
func (r *subPkgRig) reads(p portcomm.OfferPackage, times int) {
	r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, p.ID).Return(p, nil).Times(times)
}

// locks records every package object the record locks.
func (r *subPkgRig) locks(fail error, failAt int) {
	r.objects.EXPECT().LockUntil(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string, until time.Time) error {
		r.locked, r.lockedAt = append(r.locked, key), append(r.lockedAt, until)
		if fail != nil && len(r.locked) == failAt {
			return fail
		}
		return nil
	}).AnyTimes()
}

func (r *subPkgRig) record(body sealing.SubmissionBody) (sealing.Submission, error) {
	got, _, err := r.svc.Record(context.Background(), r.id, &write.Key{Value: "k1", Fingerprint: "fp"}, r.tender.ID, body)
	return got, err
}

func (r *subPkgRig) correct(of sealing.Submission, body sealing.SubmissionBody) (sealing.Submission, error) {
	r.known[of.ID] = of
	got, _, err := r.svc.Correct(context.Background(), r.id, &write.Key{Value: "k2", Fingerprint: "fp"}, r.tender.ID, of.ID, svcseal.CorrectionInput{SubmissionBody: body})
	return got, err
}

// sealedRecord opens the record the seal covered.
func (r *subPkgRig) sealedRecord(t *testing.T) map[string]any {
	t.Helper()
	require.NotEmpty(t, r.putBody, "a record was sealed")
	plain, err := envelope.OpenPart(r.open(), 1, r.putBody)
	require.NoError(t, err)
	var obj struct {
		Record map[string]any `json:"record"`
	}
	require.NoError(t, json.Unmarshal(plain, &obj))
	return obj.Record
}

// refused asserts a refusal that stopped the record before anything was sealed, locked or stored.
func (r *subPkgRig) refused(t *testing.T, err error, want errcode.Code) {
	t.Helper()
	requireCode(t, err, want)
	assert.Empty(t, r.putBody, "nothing was sealed")
	assert.Empty(t, r.locked, "no package object was locked")
	assert.Empty(t, r.inserted, "no record was stored")
}

func TestSubmissionsRecord_NoPackageReader_RefusesANamedPackageAndSealsTheRestWithoutPackageFields(t *testing.T) {
	named := uuid.New()
	t.Run("a main offer naming a package", func(t *testing.T) {
		r := newSubPkgRig(t, false)

		_, err := r.record(r.offer(&named))

		r.refused(t, err, errcode.SubmissionReferenceInvalid)
	})
	t.Run("a main offer naming none", func(t *testing.T) {
		r := newSubPkgRig(t, false)

		_, err := r.record(r.offer(nil))

		require.NoError(t, err)
		rec := r.sealedRecord(t)
		assert.NotContains(t, rec, "submission_package_id")
		assert.NotContains(t, rec, "submission_package_hash")
		assert.NotContains(t, rec, "rules_hash")
		require.Len(t, r.inserted, 1)
		assert.Nil(t, r.inserted[0].SubmissionPackageID)
		assert.Nil(t, r.inserted[0].SubmissionPackageHash)
	})
}

func TestSubmissionsRecord_PackageReader_OtherKindsMayNotNameAPackage(t *testing.T) {
	r := newSubPkgRig(t, true)
	named := uuid.New()
	letter := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: r.sentAt, SubmissionPackageID: &named}

	_, err := r.record(letter)

	r.refused(t, err, errcode.SubmissionReferenceInvalid)

	letter.SubmissionPackageID = nil
	_, err = r.record(letter)
	require.NoError(t, err, "a letter that names none is recorded")
	assert.NotContains(t, r.sealedRecord(t), "submission_package_id")
}

func TestSubmissionsRecord_PackageReader_RefusesAPackageThatDoesNotFit(t *testing.T) {
	technical, other := "technical", uuid.New()
	boom := errors.New("package store down")
	tests := []struct {
		name  string
		pkg   func(r *subPkgRig) *portcomm.OfferPackage
		serve func(r *subPkgRig, id uuid.UUID)
		want  errcode.Code
		raw   error
	}{
		{name: "none named", want: errcode.SubmissionPackageRequired},
		{name: "not found", serve: func(r *subPkgRig, id uuid.UUID) {
			r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, id).Return(portcomm.OfferPackage{}, portcomm.ErrPackageNotFound)
		}, want: errcode.SubmissionPackageNotReady},
		{name: "another Tender's", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.TenderID = uuid.New() })
			return &p
		}, want: errcode.SubmissionPackageNotReady},
		{name: "still assembling", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.Assembled = false })
			return &p
		}, want: errcode.SubmissionPackageNotReady},
		{name: "another kind", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.Kind = string(sealing.SubmissionRevisedOffer) })
			return &p
		}, want: errcode.SubmissionPackageMismatch},
		{name: "another envelope", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.Envelope = &technical })
			return &p
		}, want: errcode.SubmissionPackageMismatch},
		{name: "fewer artifacts", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.ArtifactIDs = nil })
			return &p
		}, want: errcode.SubmissionPackageMismatch},
		{name: "another artifact", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.ArtifactIDs = []uuid.UUID{other} })
			return &p
		}, want: errcode.SubmissionPackageMismatch},
		{name: "an extra artifact", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.ArtifactIDs = append(p.ArtifactIDs, other) })
			return &p
		}, want: errcode.SubmissionPackageMismatch},
		{name: "failed checks", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.Failed = 2 })
			return &p
		}, want: errcode.SubmissionPackageChecksFailed},
		{name: "failed checks and another kind answer the mismatch first", pkg: func(r *subPkgRig) *portcomm.OfferPackage {
			p := r.pkg(func(p *portcomm.OfferPackage) { p.Failed, p.Kind = 2, string(sealing.SubmissionRevisedOffer) })
			return &p
		}, want: errcode.SubmissionPackageMismatch},
		{name: "a read that fails", serve: func(r *subPkgRig, id uuid.UUID) {
			r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, id).Return(portcomm.OfferPackage{}, boom)
		}, raw: boom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, true)
			var named *uuid.UUID
			if tc.pkg != nil {
				p := tc.pkg(r)
				r.reads(*p, 1)
				named = &p.ID
			}
			if tc.serve != nil {
				id := uuid.New()
				tc.serve(r, id)
				named = &id
			}

			_, err := r.record(r.offer(named))

			if tc.raw != nil {
				assert.ErrorIs(t, err, tc.raw)
				assert.Empty(t, r.putBody)
				return
			}
			r.refused(t, err, tc.want)
		})
	}
}

func TestSubmissionsRecord_ARepeatedArtifactForAMissingOne_IsAMismatch(t *testing.T) {
	r := newSubPkgRig(t, true)
	r.also = uuid.New()
	// The package names one artifact twice, so the offer's second artifact is not of the package.
	p := r.pkg(func(p *portcomm.OfferPackage) { p.ArtifactIDs = []uuid.UUID{r.artifact, r.artifact} })
	r.reads(p, 1)
	body := r.offer(&p.ID)
	body.ArtifactIDs = []uuid.UUID{r.artifact, r.also}

	_, err := r.record(body)

	r.refused(t, err, errcode.SubmissionPackageMismatch)
}

func TestSubmissionsRecord_AssembledPackage_SealsItsFieldsStoresItAndLocksEveryObject(t *testing.T) {
	r := newSubPkgRig(t, true)
	second := uuid.New()
	p := r.pkg(func(p *portcomm.OfferPackage) { p.ArtifactIDs = []uuid.UUID{second, r.artifact} })
	r.reads(p, 2) // the check of step 9 and the recheck of step 15
	r.locks(nil, 0)
	// the second artifact is also sealed, so the body and the package name the same two in another order
	r.also = second
	body := r.offer(&p.ID)
	body.ArtifactIDs = []uuid.UUID{r.artifact, second}

	_, err := r.record(body)

	require.NoError(t, err)
	rec := r.sealedRecord(t)
	assert.Equal(t, p.ID.String(), rec["submission_package_id"])
	assert.Equal(t, "package-hash", rec["submission_package_hash"])
	assert.Equal(t, "rules-hash", rec["rules_hash"])
	require.Len(t, r.inserted, 1)
	require.NotNil(t, r.inserted[0].SubmissionPackageID)
	assert.Equal(t, p.ID, *r.inserted[0].SubmissionPackageID)
	require.NotNil(t, r.inserted[0].SubmissionPackageHash)
	assert.Equal(t, "package-hash", *r.inserted[0].SubmissionPackageHash)
	assert.Equal(t, []string{"packages/a/archive", "packages/a/converted-1"}, r.locked, "one lock per object key")
	retain := r.sentAt.AddDate(7, 0, 0)
	assert.Equal(t, []time.Time{retain, retain}, r.lockedAt, "locked as long as the sealed record: sent_at plus LockYears")
	assert.True(t, retain.Equal(r.putRetain))
}

func TestSubmissionsRecord_PackageLockFails_AnswersObjectStoreUnavailableAndStoresNoRecord(t *testing.T) {
	r := newSubPkgRig(t, true)
	p := r.pkg()
	r.reads(p, 1)
	r.locks(errors.New("object store down"), 2)

	_, err := r.record(r.offer(&p.ID))

	requireCode(t, err, errcode.ObjectStoreUnavailable)
	assert.Equal(t, p.ObjectKeys, r.locked, "the lock stops at the failing object")
	assert.Empty(t, r.inserted)
}

func TestSubmissionsRecord_RetryAfterAFailedPackageLock_LocksEveryObjectBeforeTheRecord(t *testing.T) {
	r := newSubPkgRig(t, true)
	p := r.pkg()
	r.reads(p, 3) // once for the failed attempt, then the check and the recheck of the retry
	r.locks(errors.New("object store down"), 1)
	_, err := r.record(r.offer(&p.ID))
	requireCode(t, err, errcode.ObjectStoreUnavailable)
	r.claimed = &idempotency.Record{Fingerprint: "fp"}

	_, err = r.record(r.offer(&p.ID))

	require.NoError(t, err)
	assert.Equal(t, p.ObjectKeys, r.locked[1:], "the retry reuses the sealed record and still locks the package")
	require.Len(t, r.inserted, 1)
}

// announced is the data of the one event the record wrote.
func (r *subPkgRig) announced(t *testing.T) map[string]any {
	t.Helper()
	require.Len(t, r.events, 1)
	data, ok := r.events[0].Payload.(map[string]any)
	require.True(t, ok)
	return data
}

func TestSubmissionsRecord_RevisedOffer_AnnouncesTheRecordItRevises(t *testing.T) {
	r := newSubPkgRig(t, false)
	current := uuid.New()
	r.store.EXPECT().CurrentOfferRecords(gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]sealing.OfferRecord{{ID: current, Kind: sealing.SubmissionMainOffer}}, nil)
	body := r.offer(nil)
	body.Kind, body.RevisesID = sealing.SubmissionRevisedOffer, &current

	_, err := r.record(body)

	require.NoError(t, err)
	assert.Equal(t, current, r.announced(t)["revises_submission_id"])
	assert.NotContains(t, r.announced(t), "package_id")
}

func TestSubmissionsIssuePackage_AnnouncesThePackage(t *testing.T) {
	r := newSubPkgRig(t, false)
	pkg, invitation := uuid.New(), uuid.New()
	r.issuer.EXPECT().CheckIssue(gomock.Any(), gomock.Any(), r.tender.ID, pkg, int64(1), gomock.Any(), gomock.Any()).
		Return([]uuid.UUID{uuid.New()}, nil)
	r.issuer.EXPECT().ApplyIssue(gomock.Any(), gomock.Any(), r.tender.ID, pkg, int64(1), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	_, _, err := r.svc.IssuePackage(context.Background(), r.id, &write.Key{Value: "k1", Fingerprint: "fp"}, r.tender.ID, pkg, 1,
		sealing.SubmissionBody{Channel: "email", SentAt: r.sentAt, InvitationIDs: []uuid.UUID{invitation}})

	require.NoError(t, err)
	assert.Equal(t, pkg, r.announced(t)["package_id"])
	assert.NotContains(t, r.announced(t), "revises_submission_id")
}

func TestSubmissionsRecord_PackageLockRefusalWithACode_IsAnsweredAsIs(t *testing.T) {
	r := newSubPkgRig(t, true)
	p := r.pkg()
	r.reads(p, 1)
	r.locks(errcode.New(errcode.EncryptionUnavailable, ""), 1)

	_, err := r.record(r.offer(&p.ID))

	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Empty(t, r.inserted)
}

func TestSubmissionsRecord_PackageSupersededBeforeTheWrite_AnswersNotReadyAndStoresNoRecord(t *testing.T) {
	boom := errors.New("package store down")
	tests := []struct {
		name   string
		second func(p portcomm.OfferPackage) (portcomm.OfferPackage, error)
		want   errcode.Code
		raw    error
	}{
		{name: "no longer assembled", second: func(p portcomm.OfferPackage) (portcomm.OfferPackage, error) {
			p.Assembled = false
			return p, nil
		}, want: errcode.SubmissionPackageNotReady},
		{name: "gone", second: func(portcomm.OfferPackage) (portcomm.OfferPackage, error) {
			return portcomm.OfferPackage{}, portcomm.ErrPackageNotFound
		}, want: errcode.SubmissionPackageNotReady},
		{name: "a read that fails", second: func(portcomm.OfferPackage) (portcomm.OfferPackage, error) {
			return portcomm.OfferPackage{}, boom
		}, raw: boom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, true)
			p := r.pkg()
			r.locks(nil, 0)
			again, err := tc.second(p)
			gomock.InOrder(
				r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, p.ID).Return(p, nil),
				r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, p.ID).Return(again, err),
			)

			_, got := r.record(r.offer(&p.ID))

			if tc.raw != nil {
				assert.ErrorIs(t, got, tc.raw)
			} else {
				requireCode(t, got, tc.want)
			}
			assert.Empty(t, r.inserted)
		})
	}
}

// subPkgOld is an offer record that names a package, the record a correction corrects.
func subPkgOld(r *subPkgRig, pkg uuid.UUID) sealing.Submission {
	hash := "old-package-hash"
	return sealing.Submission{ID: uuid.New(), TenantID: r.id.TenantID, TenderID: r.tender.ID, Kind: sealing.SubmissionMainOffer, Channel: "portal",
		SubmissionPackageID: &pkg, SubmissionPackageHash: &hash}
}

func TestSubmissionsCorrect_NamingNoPackage_KeepsThePackageOfTheCorrectedRecordWithoutChecksOrLocks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		named func(old sealing.Submission) *uuid.UUID
	}{
		{"naming none", func(sealing.Submission) *uuid.UUID { return nil }},
		{"naming the same package", func(old sealing.Submission) *uuid.UUID { return old.SubmissionPackageID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, true)
			// The package has since moved on and would fail every check; the correction does not look.
			old := subPkgOld(r, uuid.New())
			moved := r.pkg(func(p *portcomm.OfferPackage) {
				p.ID, p.Assembled, p.Kind, p.Failed = *old.SubmissionPackageID, false, string(sealing.SubmissionRevisedOffer), 3
			})
			r.reads(moved, 1) // read once for the record; no recheck at the write

			_, err := r.correct(old, r.offer(tc.named(old)))

			require.NoError(t, err)
			require.Len(t, r.inserted, 1)
			require.NotNil(t, r.inserted[0].SubmissionPackageID)
			assert.Equal(t, *old.SubmissionPackageID, *r.inserted[0].SubmissionPackageID)
			assert.Equal(t, moved.Hash, *r.inserted[0].SubmissionPackageHash)
			assert.Equal(t, old.SubmissionPackageID.String(), r.sealedRecord(t)["submission_package_id"])
			assert.Empty(t, r.locked, "the objects stay locked by the corrected record")
		})
	}
}

func TestSubmissionsCorrect_KeyServiceOrSealFailure_StoresNothing(t *testing.T) {
	down := errors.New("key service down")
	tests := []struct {
		name     string
		setup    func(r *subPkgRig)
		wantCode errcode.Code
		wantIs   error
	}{
		{name: "the key service gives no data key", setup: func(r *subPkgRig) { r.dataKeyErr = down }, wantIs: down},
		{name: "a data key that cannot seal", setup: func(r *subPkgRig) { r.closedKey = true }, wantCode: errcode.EncryptionUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, true)
			tc.setup(r)
			old := subPkgOld(r, uuid.New())
			r.reads(r.pkg(func(p *portcomm.OfferPackage) { p.ID = *old.SubmissionPackageID }), 1)

			_, err := r.correct(old, r.offer(nil))

			if tc.wantIs != nil {
				require.ErrorIs(t, err, tc.wantIs)
				_, coded := errcode.As(err)
				assert.False(t, coded, "the key service's error comes back as it gave it")
			} else {
				requireCode(t, err, tc.wantCode)
			}
			assert.Empty(t, r.putBody, "no object was put")
			assert.Empty(t, r.inserted, "no record was stored")
		})
	}
}

func TestSubmissionsCorrect_NamingAnotherPackage_ChecksAndLocksIt(t *testing.T) {
	t.Run("an assembled package", func(t *testing.T) {
		r := newSubPkgRig(t, true)
		old := subPkgOld(r, uuid.New())
		next := r.pkg()
		r.reads(next, 2)
		r.locks(nil, 0)

		_, err := r.correct(old, r.offer(&next.ID))

		require.NoError(t, err)
		require.Len(t, r.inserted, 1)
		assert.Equal(t, next.ID, *r.inserted[0].SubmissionPackageID)
		assert.Equal(t, next.ObjectKeys, r.locked)
	})
	t.Run("a package still assembling", func(t *testing.T) {
		r := newSubPkgRig(t, true)
		old := subPkgOld(r, uuid.New())
		next := r.pkg(func(p *portcomm.OfferPackage) { p.Assembled = false })
		r.reads(next, 1)

		_, err := r.correct(old, r.offer(&next.ID))

		r.refused(t, err, errcode.SubmissionPackageNotReady)
	})
}

func TestSubmissionsCorrect_RecordWithoutAPackageNamingNone_RequiresOne(t *testing.T) {
	r := newSubPkgRig(t, true)
	old := subPkgOld(r, uuid.New())
	old.SubmissionPackageID, old.SubmissionPackageHash = nil, nil

	_, err := r.correct(old, r.offer(nil))

	r.refused(t, err, errcode.SubmissionPackageRequired)
}

func TestSubmissionsCorrect_PackageThatDoesNotFit_RefusesAsARecordWould(t *testing.T) {
	cases := []struct {
		name string
		pkg  func(p *portcomm.OfferPackage)
		read error
		want errcode.Code
	}{
		{"an unknown package", func(*portcomm.OfferPackage) {}, portcomm.ErrPackageNotFound, errcode.SubmissionPackageNotReady},
		{"a package of another Tender", func(p *portcomm.OfferPackage) { p.TenderID = uuid.New() }, nil, errcode.SubmissionPackageNotReady},
		{"a package of another kind", func(p *portcomm.OfferPackage) { p.Kind = string(sealing.SubmissionRevisedOffer) }, nil, errcode.SubmissionPackageMismatch},
		{"a package of another envelope", func(p *portcomm.OfferPackage) { p.Envelope = new("technical") }, nil, errcode.SubmissionPackageMismatch},
		{"a package of other artifacts", func(p *portcomm.OfferPackage) { p.ArtifactIDs = []uuid.UUID{uuid.New()} }, nil, errcode.SubmissionPackageMismatch},
		{"a package with a failed check", func(p *portcomm.OfferPackage) { p.Failed = 1 }, nil, errcode.SubmissionPackageChecksFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, true)
			old := subPkgOld(r, uuid.New())
			next := r.pkg()
			tc.pkg(&next)
			r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, next.ID).Return(next, tc.read)

			_, err := r.correct(old, r.offer(&next.ID))

			r.refused(t, err, tc.want)
		})
	}
}

func TestSubmissionsCorrect_PackageSupersededBeforeTheWrite_AnswersNotReadyAndStoresNoRecord(t *testing.T) {
	r := newSubPkgRig(t, true)
	old := subPkgOld(r, uuid.New())
	next := r.pkg()
	superseded := next
	superseded.Assembled = false
	r.locks(nil, 0)
	gomock.InOrder(
		r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, next.ID).Return(next, nil),
		r.reader.EXPECT().OfferPackage(gomock.Any(), r.id.TenantID, next.ID).Return(superseded, nil),
	)

	_, err := r.correct(old, r.offer(&next.ID))

	requireCode(t, err, errcode.SubmissionPackageNotReady)
	assert.Empty(t, r.inserted)
}

func TestSubmissionsCorrect_ReferenceTheRecordKindMayNotCarry_RefusesBeforeAnythingIsSealed(t *testing.T) {
	cases := []struct {
		name   string
		reader bool
		kind   sealing.SubmissionKind
		body   func(b *sealing.SubmissionBody)
	}{
		{"a submission package on a client letter", true, sealing.SubmissionClientLetter,
			func(b *sealing.SubmissionBody) { b.SubmissionPackageID = new(uuid.New()) }},
		{"a submission package with Client Packaging not deployed", false, sealing.SubmissionMainOffer,
			func(b *sealing.SubmissionBody) { b.SubmissionPackageID = new(uuid.New()) }},
		{"invitations", false, sealing.SubmissionMainOffer,
			func(b *sealing.SubmissionBody) { b.InvitationIDs = []uuid.UUID{uuid.New()} }},
		{"Register items on a kind other than a clarification", false, sealing.SubmissionMainOffer,
			func(b *sealing.SubmissionBody) { b.RegisterItemIDs = []uuid.UUID{uuid.New()} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, tc.reader)
			old := subPkgOld(r, uuid.New())
			old.Kind, old.SubmissionPackageID, old.SubmissionPackageHash = tc.kind, nil, nil
			body := r.offer(nil)
			tc.body(&body)

			_, err := r.correct(old, body)

			r.refused(t, err, errcode.SubmissionReferenceInvalid)
		})
	}
}

func TestSubmissionsCorrect_RevisedOffer_KeepsTheRevisedRecordWithoutTheCurrentOfferCheck(t *testing.T) {
	r := newSubPkgRig(t, false)
	old := subPkgOld(r, uuid.New())
	// The rig answers no read of the current offer, so such a read fails the test.
	old.Kind, old.RevisesID, old.SubmissionPackageID, old.SubmissionPackageHash = sealing.SubmissionRevisedOffer, new(uuid.New()), nil, nil

	_, err := r.correct(old, r.offer(nil))

	require.NoError(t, err)
	require.Len(t, r.inserted, 1)
	assert.Equal(t, old.RevisesID, r.inserted[0].RevisesID)
}

func TestSubmissionsCheckPackageRequest(t *testing.T) {
	technical := "technical"
	two := documents.KeyInformation{Fields: []documents.KeyField{{Key: sealing.FieldEnvelopes, Outcome: documents.OutcomeFound,
		Interpretation: map[string]any{"value": sealing.EnvelopesTwo}}}}
	boom := errors.New("key information down")
	tests := []struct {
		name     string
		kind     string
		envelope *string
		info     documents.KeyInformation
		infoErr  error
		role     string
		unknown  bool
		want     errcode.Code
		raw      error
	}{
		{name: "a main offer of a single-envelope Tender", kind: "main_offer", infoErr: documents.ErrNotFound},
		{name: "a revised offer", kind: "revised_offer", infoErr: documents.ErrNotFound},
		{name: "an artifact that is not the Tender's", kind: "main_offer", unknown: true, want: errcode.SubmissionReferenceInvalid},
		{name: "no approved compiled offer among the artifacts", kind: "main_offer", role: "other", want: errcode.OfferNotApproved, infoErr: documents.ErrNotFound},
		{name: "an envelope on a single-envelope Tender", kind: "main_offer", envelope: &technical, infoErr: documents.ErrNotFound, want: errcode.EnvelopeInvalid},
		{name: "an envelope on a two-envelope Tender", kind: "main_offer", envelope: &technical, info: two},
		{name: "no envelope on a two-envelope Tender", kind: "main_offer", info: two, want: errcode.EnvelopeInvalid},
		{name: "a field that is not two", kind: "main_offer", info: documents.KeyInformation{Fields: []documents.KeyField{
			{Key: sealing.FieldEnvelopes, Outcome: documents.OutcomeNoSupport}}}},
		{name: "a key information read that fails", kind: "main_offer", infoErr: boom, raw: boom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubPkgRig(t, true)
			r.info, r.infoErr = tc.info, tc.infoErr
			if tc.role != "" {
				r.role = tc.role
			}
			artifact := r.artifact
			if tc.unknown {
				artifact = uuid.New()
			}

			err := r.svc.CheckPackageRequest(context.Background(), r.tender, tc.kind, tc.envelope, []uuid.UUID{artifact})

			switch {
			case tc.raw != nil:
				assert.ErrorIs(t, err, tc.raw)
			case tc.want.Name() != "":
				requireCode(t, err, tc.want)
			default:
				assert.NoError(t, err)
			}
		})
	}
}
