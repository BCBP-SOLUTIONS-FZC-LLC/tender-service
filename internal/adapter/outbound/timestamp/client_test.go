package timestamp

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	tsp "github.com/digitorus/timestamp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

var (
	issuedAt  = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	validFrom = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	validTo   = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
)

type authority struct {
	root    *x509.Certificate
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	tamper  func(*tsp.Timestamp)
	refuse  bool
	down    bool
	gotType string
}

func certificate(t *testing.T, tmpl, parent *x509.Certificate, pub, signer any) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	require.NoError(t, err)
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c
}

// newAuthority issues a timestamping certificate under a root of its own.
func newAuthority(t *testing.T) *authority {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	rootTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"}, NotBefore: validFrom,
		NotAfter: validTo, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	root := certificate(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := certificate(t, &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "test tsa"}, NotBefore: validFrom,
		NotAfter: validTo, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping}},
		root, &key.PublicKey, rootKey)
	return &authority{root: root, cert: cert, key: key}
}

func (a *authority) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		a.gotType = r.Header.Get("Content-Type")
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		req, err := tsp.ParseRequest(raw)
		require.NoError(t, err)
		assert.True(t, req.Certificates, "the request asks for the certificate (§16.17)")
		if a.refuse {
			resp, err := tsp.CreateErrorResponse(tsp.Rejection, tsp.BadRequest)
			require.NoError(t, err)
			_, _ = w.Write(resp)
			return
		}
		ts := &tsp.Timestamp{HashAlgorithm: req.HashAlgorithm, HashedMessage: req.HashedMessage, Nonce: req.Nonce, Time: issuedAt,
			Policy: []int{1, 2, 3}, AddTSACertificate: true}
		if a.tamper != nil {
			a.tamper(ts)
		}
		resp, err := ts.CreateResponseWithOpts(a.cert, a.key, crypto.SHA256)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/timestamp-reply")
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (a *authority) client(t *testing.T, roots *x509.Certificate) *Client {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(roots)
	return New(peer.New("timestamp", a.serve(t).URL, nil), pool, time.Second)
}

func codeOf(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestStampGrantsAMatchingToken(t *testing.T) {
	a := newAuthority(t)
	sig := []byte("signature value")
	token, at, err := a.client(t, a.root).Stamp(context.Background(), sig)
	require.NoError(t, err)
	assert.Equal(t, "application/timestamp-query", a.gotType)
	assert.Equal(t, issuedAt.Unix(), at.Unix(), "the time is the token's own")
	parsed, err := tsp.Parse(token)
	require.NoError(t, err, "the token is the DER TimeStampToken")
	want := sha256.Sum256(sig)
	assert.Equal(t, want[:], parsed.HashedMessage, "the imprint is the SHA-256 of the signature value (§7.4.1 step 4)")
}

func TestStampRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(a *authority) *x509.Certificate
	}{
		{name: "status not granted", setup: func(a *authority) *x509.Certificate { a.refuse = true; return a.root }},
		{name: "nonce differs", setup: func(a *authority) *x509.Certificate {
			a.tamper = func(ts *tsp.Timestamp) { ts.Nonce = new(big.Int).Add(ts.Nonce, big.NewInt(1)) }
			return a.root
		}},
		{name: "imprint differs", setup: func(a *authority) *x509.Certificate {
			a.tamper = func(ts *tsp.Timestamp) { ts.HashedMessage = make([]byte, 32) }
			return a.root
		}},
		{name: "chain to another root", setup: func(*authority) *x509.Certificate { return newAuthority(t).root }},
		{name: "authority down", setup: func(a *authority) *x509.Certificate { a.down = true; return a.root }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAuthority(t)
			roots := tt.setup(a)
			_, _, err := a.client(t, roots).Stamp(context.Background(), []byte("signature value"))
			assert.Equal(t, errcode.TimestampUnavailable, codeOf(t, err), "§16.17 rules 1 to 4")
		})
	}
}

func TestAnchorTimestampsTheDigestItself(t *testing.T) {
	a := newAuthority(t)
	digest := sha256.Sum256([]byte("heads"))
	got, err := a.client(t, a.root).Anchor(context.Background(), digest[:])
	require.NoError(t, err)
	assert.Equal(t, issuedAt.Unix(), got.At.Unix(), "the time is the token's own")
	parsed, err := tsp.Parse(got.Token)
	require.NoError(t, err)
	assert.Equal(t, parsed.SerialNumber.String(), got.Serial, "the anchor reference is the token's serial number")
	assert.NotEmpty(t, got.Serial)
	assert.Equal(t, digest[:], parsed.HashedMessage, "the imprint is the digest, so the token anchors the heads hash itself (§3.9)")
}

func TestAnchorRefusals(t *testing.T) {
	a := newAuthority(t)
	a.refuse = true
	_, err := a.client(t, a.root).Anchor(context.Background(), make([]byte, 32))
	assert.Equal(t, errcode.TimestampUnavailable, codeOf(t, err), "§16.17 rules 1 to 4")

	b := newAuthority(t)
	_, err = b.client(t, b.root).Anchor(context.Background(), []byte("short"))
	assert.Equal(t, errcode.TimestampUnavailable, codeOf(t, err), "a digest that is not 32 bytes is refused")
}

func TestMustPanicsOnAnImpossibleError(t *testing.T) {
	assert.Equal(t, 7, must(7, nil))
	assert.PanicsWithValue(t, "timestamp: impossible error: boom", func() { must(0, errors.New("boom")) })
}
