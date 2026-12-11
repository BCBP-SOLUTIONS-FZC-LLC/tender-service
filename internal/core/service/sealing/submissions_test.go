package sealing_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

var subDownloadKey = bytes.Repeat([]byte{9}, 32)

type subDownloadRig struct {
	svc     *svcseal.Submissions
	sealed  *mocks.MockSealedObjects
	keys    *mocks.MockKeyService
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
		sealed: mocks.NewMockSealedObjects(ctrl), keys: mocks.NewMockKeyService(ctrl), metrics: mocks.NewMockMetrics(ctrl), log: mocks.NewMockLogger(ctrl),
		id:    identity.Identity{TenantID: tenant, UserID: uuid.New()},
		rec:   sealing.Submission{ID: uuid.New(), TenantID: tenant, TenderID: tender, SealedObjectKey: "tenants/t/submissions/s/record.json", SealedHash: hex.EncodeToString(sum[:])},
		plain: plain,
	}
	store := sealingmocks.NewMockSubmissionStore(ctrl)
	store.EXPECT().Submission(gomock.Any(), tenant, r.rec.ID).Return(r.rec, nil)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, TenantID: tenant}, nil)
	r.svc = svcseal.NewSubmissions(svcseal.SubmissionDeps{Tenders: tenders, Store: store, Sealed: r.sealed, KeyService: r.keys, Metrics: r.metrics, Log: r.log})
	return r
}

func (r *subDownloadRig) ciphertext(t *testing.T, plain []byte) []byte {
	t.Helper()
	sealed, err := envelope.SealAll(subDownloadKey, plain)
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
			r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(subDownloadKey, nil)
		}},
		{"the opened record differs from the hash the row keeps", "mismatch", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, []byte("another record")), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(subDownloadKey, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubDownloadRig(t)
			tc.setup(t, r)
			r.metrics.EXPECT().EvidenceIntegrityFailure("submission", tc.reason)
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
			r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
		}, errcode.EncryptionUnavailable},
		{"the key service answers a data key of the wrong length", func(t *testing.T, r *subDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), r.rec.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return([]byte{1, 2, 3}, nil)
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
	r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.rec.TenantID, sealing.TableSubmission, r.rec.ID, "w").Return(subDownloadKey, nil)

	got, err := r.svc.Content(context.Background(), r.id, r.rec.TenderID, r.rec.ID)
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, r.plain, body)
}
