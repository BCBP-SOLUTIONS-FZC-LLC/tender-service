package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestRecordSealSignsTheCanonicalHashAndStampsTheSignature(t *testing.T) {
	ctrl := gomock.NewController(t)
	keys, stamps := mocks.NewMockSigningKeys(ctrl), mocks.NewMockTimestamps(ctrl)
	tenant := uuid.New()
	canonical := []byte(`{"a":1,"b":"x"}`)
	digest := sha256.Sum256(canonical)
	at := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	keys.EXPECT().Sign(gomock.Any(), tenant, 0, digest[:]).Return([]byte("sig"), 3, nil)
	stamps.EXPECT().Stamp(gomock.Any(), []byte("sig")).Return([]byte("token"), at.Add(time.Second), nil)
	s := NewSealer(keys, stamps)
	s.now = func() time.Time { return at }

	got, err := s.Record(context.Background(), tenant, map[string]any{"b": "x", "a": 1})
	require.NoError(t, err)
	assert.Equal(t, canonical, got.Canonical, "RFC 8785 serialisation (§7.4.3 step 1)")
	assert.Equal(t, hex.EncodeToString(digest[:]), got.Hash)
	assert.Equal(t, []byte("sig"), got.Signature)
	assert.Equal(t, 3, got.KeyVersion)
	assert.Equal(t, []byte("token"), got.Token)
	assert.Equal(t, at, got.SealedAt, "the seal time is the time of the signing call (§7.4.3 step 3)")
}

func TestRecordSealFailures(t *testing.T) {
	ctrl := gomock.NewController(t)
	keys, stamps := mocks.NewMockSigningKeys(ctrl), mocks.NewMockTimestamps(ctrl)
	s := NewSealer(keys, stamps)
	keys.EXPECT().Sign(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, 0, errcode.New(errcode.SealingUnavailable, ""))
	_, err := s.Record(context.Background(), uuid.New(), map[string]any{})
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.SealingUnavailable, e.Code, "no timestamp after a failed signature")

	keys.EXPECT().Sign(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]byte("sig"), 1, nil)
	stamps.EXPECT().Stamp(gomock.Any(), gomock.Any()).Return(nil, time.Time{}, errcode.New(errcode.TimestampUnavailable, ""))
	_, err = s.Record(context.Background(), uuid.New(), map[string]any{})
	e, ok = errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.TimestampUnavailable, e.Code)

	_, err = s.Record(context.Background(), uuid.New(), func() {})
	assert.Error(t, err, "a value with no JSON form")
}
