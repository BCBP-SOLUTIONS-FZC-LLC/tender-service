package transit

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// signingTransit signs a prehashed digest with a real P-256 key as key version 2 of the tenant's sealing key.
func signingTransit(t *testing.T, tenant uuid.UUID) (*httptest.Server, *ecdsa.PrivateKey) {
	t.Helper()
	srv, key, _ := chainTransit(t, tenant, new(int))
	return srv, key
}

// chainTransit also serves a two-certificate chain for key version 2 from the KV path and counts its reads.
func chainTransit(t *testing.T, tenant uuid.UUID, reads *int) (*httptest.Server, *ecdsa.PrivateKey, []*x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	chain := testChain(t, key)
	var chainPEM string
	for _, c := range chain {
		chainPEM += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/sign/sealing-" + tenant.String():
			var body struct {
				Input         string `json:"input"`
				Prehashed     bool   `json:"prehashed"`
				HashAlgorithm string `json:"hash_algorithm"`
				KeyVersion    int    `json:"key_version"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.True(t, body.Prehashed, "only the digest is sent (§16.16 rule 4)")
			assert.Equal(t, "sha2-256", body.HashAlgorithm)
			if body.KeyVersion != 0 && body.KeyVersion != 2 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			digest, err := base64.StdEncoding.DecodeString(body.Input)
			require.NoError(t, err)
			sig, err := ecdsa.SignASN1(rand.Reader, key, digest)
			require.NoError(t, err)
			_, _ = w.Write([]byte(`{"data":{"signature":"vault:v2:` + base64.StdEncoding.EncodeToString(sig) + `","key_version":2}}`))
		case "/v1/secret/data/tender-sealing/" + tenant.String():
			*reads++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]string{"2": chainPEM}}})
		case "/v1/transit/keys/sealing-" + tenant.String():
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"latest_version": 2, "keys": map[string]any{"2": map[string]string{"public_key": pub}}}})
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, key, chain
}

func testChain(t *testing.T, leafKey *ecdsa.PrivateKey) []*x509.Certificate {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "platform sealing ca"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "tenant seal"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}, ca, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(leafDER)
	require.NoError(t, err)
	return []*x509.Certificate{leaf, ca}
}

func signingClient(t *testing.T, url string) *Client {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("dev-token"), 0o600))
	return New(peer.New("transit", url, nil), Config{
		Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", SealingKeyTemplate: "sealing-{tenant_id}", TokenFile: token,
		ChainPathTemplate: "secret/data/tender-sealing/{tenant_id}",
		Timeout:           time.Second,
	})
}

func TestSignAndVerifyWithThePublicKey(t *testing.T) {
	tenant := uuid.New()
	srv, key := signingTransit(t, tenant)
	c := signingClient(t, srv.URL)
	digest := sha256.Sum256([]byte("canonical record"))

	sig, version, err := c.Sign(context.Background(), tenant, 0, digest[:])
	require.NoError(t, err)
	assert.Equal(t, 2, version)
	latest, err := c.LatestVersion(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, 2, latest)
	_, version, err = c.Sign(context.Background(), tenant, 2, digest[:])
	require.NoError(t, err)
	assert.Equal(t, 2, version, "a pinned key version")
	_, _, err = c.Sign(context.Background(), tenant, 5, digest[:])
	assert.Equal(t, errcode.SealingUnavailable, codeOf(t, err), "a key version transit refuses")
	assert.True(t, ecdsa.VerifyASN1(&key.PublicKey, digest[:], sig), "the signature is the raw ASN.1 value")

	pub, err := c.PublicKey(context.Background(), tenant, 2)
	require.NoError(t, err)
	ec, ok := pub.(*ecdsa.PublicKey)
	require.True(t, ok)
	assert.True(t, ec.Equal(&key.PublicKey))

	_, err = c.PublicKey(context.Background(), tenant, 7)
	assert.Equal(t, errcode.SealingUnavailable, codeOf(t, err), "an unknown key version")
}

func TestSignFailureIsSealingUnavailable(t *testing.T) {
	srv, _ := signingTransit(t, uuid.New())
	_, _, err := signingClient(t, srv.URL).Sign(context.Background(), uuid.New(), 0, make([]byte, 32))
	assert.Equal(t, errcode.SealingUnavailable, codeOf(t, err), "a key service failure (§7.4.1 step 9)")
}

func TestChainIsReadOncePerKeyVersion(t *testing.T) {
	tenant, reads := uuid.New(), 0
	srv, _, want := chainTransit(t, tenant, &reads)
	c := signingClient(t, srv.URL)
	for range 2 {
		got, err := c.Chain(context.Background(), tenant, 2)
		require.NoError(t, err)
		require.Len(t, got, 2, "leaf first, then the issuer")
		assert.True(t, got[0].Equal(want[0]))
		assert.True(t, got[1].Equal(want[1]))
	}
	assert.Equal(t, 1, reads, "a key version's chain is kept")

	_, err := c.Chain(context.Background(), tenant, 3)
	assert.Equal(t, errcode.SealingUnavailable, codeOf(t, err), "a key version with no chain")
}
