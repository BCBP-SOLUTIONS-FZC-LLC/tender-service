package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

// The departure job's key destroyer names both of a tenant's keys from the two templates (LLD §19.6 step 4).
func TestSealedCeilingsAreThoseOfTheDesign(t *testing.T) {
	assert.Equal(t, objectstore.SealedLimits{Put: 1200 * time.Millisecond, PutPerPart: 2 * time.Second, Read: 2 * time.Second}, sealedLimits,
		"LLD §16.15")
}

func TestDestroyerNamesBothKeysOfATenant(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	cfg := &config.Config{Storage: config.Storage{
		OpenBaoAddr: "http://127.0.0.1:1", TransitMount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}",
		DocumentKeyTemplate: "document-{tenant_id}", OpenBaoTokenFile: config.SecretFile(token),
	}}
	d, err := Destroyer(cfg)
	require.NoError(t, err)
	tenant := uuid.New()
	assert.Equal(t, map[string]string{"records": "erasure-" + tenant.String(), "documents": "document-" + tenant.String()}, d.KeyNames(tenant))
}

// A key store setting the library refuses stops the job at start-up (LLD §16.16 rule 5).
func TestDestroyerRefusesASettingTheLibraryRefuses(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	cfg := &config.Config{Storage: config.Storage{
		OpenBaoAddr: "http://127.0.0.1:1", TransitMount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}",
		DocumentKeyTemplate: "document-{tenant_id}",
	}}
	_, err := Destroyer(cfg)
	assert.ErrorContains(t, err, "platform-encryption")
}

// The destroyer logs in under the departure role, never the role of the API and worker (LLD §17.6). A role the library
// refuses is the observable difference, as a Kubernetes login needs a pod.
func TestDestroyerTakesTheDepartureRole(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	cfg := &config.Config{Storage: config.Storage{
		OpenBaoAddr: "http://127.0.0.1:1", TransitMount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}",
		DocumentKeyTemplate: "document-{tenant_id}", OpenBaoAuthRole: "not a role", OpenBaoDepartureAuthRole: "tender-departure",
	}}
	_, err := Destroyer(cfg)
	require.NoError(t, err)

	cfg.Storage.OpenBaoAuthRole, cfg.Storage.OpenBaoDepartureAuthRole = "tender-service", "not a role"
	_, err = Destroyer(cfg)
	assert.ErrorContains(t, err, "platform-encryption")
}

// The destroyer and the readiness probe both take the probe tenant of the settings (LLD §12.14 rule 9, §16.16 rule 6).
func TestTheKeyClientsTakeTheProbeTenant(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	probe := uuid.New()
	cfg := &config.Config{Storage: config.Storage{
		OpenBaoAddr: "http://127.0.0.1:1", TransitMount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}",
		DocumentKeyTemplate: "document-{tenant_id}", OpenBaoTokenFile: config.SecretFile(token), ProbeTenant: probe,
		EncryptionTimeout: 5 * time.Second,
	}}

	d, err := Destroyer(cfg)
	require.NoError(t, err)
	names := d.KeyNames(probe)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = d.Destroy(context.Background(), probe, []lifecycle.KeyDestruction{
		{ID: uuid.New(), TenantID: probe, Purpose: lifecycle.KeyPurposeRecords, KeyName: names[lifecycle.KeyPurposeRecords],
			Reason: lifecycle.ReasonTenantDeparture, AuthorizedBy: uuid.New(), ApprovedAt: at},
		{ID: uuid.New(), TenantID: probe, Purpose: lifecycle.KeyPurposeDocuments, KeyName: names[lifecycle.KeyPurposeDocuments],
			Reason: lifecycle.ReasonTenantDeparture, AuthorizedBy: uuid.New(), ApprovedAt: at},
	})
	assert.Equal(t, encerr.ReasonInvalidInput, encerr.ReasonOf(err), "refused before the key store is asked")

	keys, err := Encryption(cfg, port.NopMetrics{}, nil)
	require.NoError(t, err)
	assert.Error(t, keys.Probe(context.Background()), "the probe tenant's keys are asked for, and the store is down")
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
