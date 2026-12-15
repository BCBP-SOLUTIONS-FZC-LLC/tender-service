package storage

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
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

// The erasure client trusts the server certificate of OPENBAO_CA_FILE and refuses it without that root.
func TestTransitTrustsTheConfiguredCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["encryption key not found"]}`))
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	item := []port.Protected{{Table: "t", RowID: uuid.New(), Ciphertext: "vault:v1:x"}}
	newCfg := func(roots *x509.CertPool) *config.Config {
		return &config.Config{Storage: config.Storage{
			OpenBaoAddr: srv.URL, TransitMount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}",
			OpenBaoTokenFile: config.SecretFile(token), OpenBaoRootCAs: roots,
		}}
	}

	t.Run("with the CA the server answers", func(t *testing.T) {
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("key_missing")
		_, err := Transit(newCfg(pool), m).Decrypt(context.Background(), uuid.New(), item)
		assert.Error(t, err)
	})
	t.Run("without the CA the certificate is refused", func(t *testing.T) {
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure(gomock.Not("key_missing"))
		_, err := Transit(newCfg(nil), m).Decrypt(context.Background(), uuid.New(), item)
		assert.Error(t, err)
	})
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

// sealingSource names the library's variables for loopback services and the root of a fake PKI as the trust roots.
func sealingSource(t *testing.T) map[string]string {
	t.Helper()
	roots := filepath.Join(t.TempDir(), "roots.pem")
	require.NoError(t, os.WriteFile(roots, sealtest.NewCA(t).Root.PEM, 0o600))
	refused := "http://127.0.0.1:1"
	return map[string]string{
		"OPENBAO_ADDR": refused, "TRANSIT_MOUNT": "transit", "TRANSIT_SEALING_KEY_TEMPLATE": "sealing-{tenant_id}",
		"TRANSIT_SEALING_CHAIN_PATH_TEMPLATE": "chain/{tenant_id}", "TSA_URL": refused, "TSA_POLICY_OID": "1.2.3.4",
		"TSA_TRUST_BUNDLE_ROOTS_FILE": roots, "AUGMENTER_URL": refused, "SEALING_ALLOW_NO_SIGNING_BUNDLE": "true",
	}
}

func TestSealingBuildsTheLibrarysClientsAndLogsItsWarnings(t *testing.T) {
	env := sealingSource(t)
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Warn("sealing configuration", gomock.Any()).Times(1)
	log.EXPECT().Warn(gomock.Not("sealing configuration"), gomock.Any()).AnyTimes()
	log.EXPECT().Debug(gomock.Any(), gomock.Any()).AnyTimes()
	log.EXPECT().Info(gomock.Any(), gomock.Any()).AnyTimes()

	set, err := Sealing(config.MapSource(env), log)
	require.NoError(t, err, "OPENBAO_AUTH_ROLE defaults to the service's own role, as for the erasure client")
	assert.NotNil(t, set.Records)
	assert.NotNil(t, set.PDFs)
}

func TestSealingRefusesAMissingSetting(t *testing.T) {
	env := sealingSource(t)
	delete(env, "TSA_POLICY_OID")
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	_, err := Sealing(config.MapSource(env), log)
	require.Error(t, err)
	assert.ErrorContains(t, err, "policy OID")
}

func TestSealingKeepsAnExplicitAuthRole(t *testing.T) {
	env := sealingSource(t)
	env["OPENBAO_AUTH_ROLE"] = "other-role"
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	_, err := Sealing(config.MapSource(env), log)
	assert.NoError(t, err)
}
