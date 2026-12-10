package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

// The transit client counts a decrypt that fails because its key is gone.
func TestTransitCountsAFailedDecrypt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["encryption key not found"]}`))
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().DecryptFailure("key_missing")
	cfg := &config.Config{Storage: config.Storage{
		OpenBaoAddr: srv.URL, TransitMount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", OpenBaoTokenFile: config.SecretFile(token),
	}}

	_, err := Transit(cfg, m).Decrypt(context.Background(), uuid.New(), []port.Protected{{Table: "t", RowID: uuid.New(), Ciphertext: "vault:v1:x"}})
	assert.Error(t, err)
}

// The signature client counts a refusal no mapping covers under the dependency name of LLD §13.1.
func TestSignaturesCountsUnmappedAnswersAsUserProfile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errorCode":"BAD_QUERY"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("user-profile", "BAD_QUERY")
	cfg := &config.Config{
		Peers:   map[string]config.Peer{"USER_PROFILE": {BaseURL: srv.URL, Timeouts: map[string]time.Duration{"": time.Second}}},
		Storage: config.Storage{SignatureHost: "images.invalid"},
	}

	_, _, err := Signatures(cfg, m).Signature(context.Background(), uuid.New(), uuid.New())
	assert.Error(t, err)
}
