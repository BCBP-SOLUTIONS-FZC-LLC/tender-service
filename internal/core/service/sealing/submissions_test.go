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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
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
