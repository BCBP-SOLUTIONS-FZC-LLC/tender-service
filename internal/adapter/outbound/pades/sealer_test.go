package pades

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/digitorus/pdfsign"
	"github.com/digitorus/pkcs7"
	tsp "github.com/digitorus/timestamp"
	"github.com/go-pdf/fpdf"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// padesKeys is a key service in memory: a P-256 key as version 4, with a chain under a CA of its own.
type padesKeys struct {
	key   *ecdsa.PrivateKey
	chain []*x509.Certificate
	fail  bool
	used  int
	// latestErr and chainErr fail the version and chain reads.
	latestErr, chainErr error
}

func (k *padesKeys) Sign(_ context.Context, _ uuid.UUID, version int, digest []byte) ([]byte, int, error) {
	if k.fail {
		return nil, 0, errcode.New(errcode.SealingUnavailable, "")
	}
	k.used = version
	sig, err := ecdsa.SignASN1(rand.Reader, k.key, digest)
	return sig, 4, err
}

func (k *padesKeys) LatestVersion(context.Context, uuid.UUID) (int, error) { return 4, k.latestErr }

func (k *padesKeys) PublicKey(context.Context, uuid.UUID, int) (crypto.PublicKey, error) {
	return &k.key.PublicKey, nil
}

func (k *padesKeys) Chain(context.Context, uuid.UUID, int) ([]*x509.Certificate, error) {
	return k.chain, k.chainErr
}

var (
	fixedTime = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	validFrom = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	validTo   = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
)

func padesCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: validFrom,
		NotAfter: validTo, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

// oidDocumentSigning is id-kp-documentSigning (RFC 9336), the usage a sealing certificate carries.
var oidDocumentSigning = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 36}

func padesLeaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, pub any, eku []x509.ExtKeyUsage) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: validFrom, NotAfter: validTo, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: eku}
	if eku == nil {
		tmpl.UnknownExtKeyUsage = []asn1.ObjectIdentifier{oidDocumentSigning}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, pub, caKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func newPadesKeys(t *testing.T) *padesKeys {
	t.Helper()
	ca, caKey := padesCA(t, "platform sealing ca")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return &padesKeys{key: key, chain: []*x509.Certificate{padesLeaf(t, ca, caKey, &key.PublicKey, nil), ca}}
}

// padesTSA grants a token for every request, signed under its own root.
func padesTSA(t *testing.T) (*httptest.Server, *x509.Certificate) {
	t.Helper()
	root, rootKey := padesCA(t, "tsa root")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := padesLeaf(t, root, rootKey, &key.PublicKey, []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		req, err := tsp.ParseRequest(raw)
		require.NoError(t, err)
		ts := &tsp.Timestamp{HashAlgorithm: req.HashAlgorithm, HashedMessage: req.HashedMessage, Nonce: req.Nonce, Time: fixedTime,
			Policy: []int{1, 2, 3}, AddTSACertificate: true}
		resp, err := ts.CreateResponseWithOpts(cert, key, crypto.SHA256)
		require.NoError(t, err)
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, root
}

func padesInput(t *testing.T) port.PDFSeal {
	t.Helper()
	doc := fpdf.New("P", "mm", "A4", "")
	doc.AddPage()
	doc.SetFont("Helvetica", "", 12)
	doc.Cell(40, 10, "Technical offer")
	var pdf bytes.Buffer
	require.NoError(t, doc.Output(&pdf))
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	img.Set(5, 5, color.Black)
	var sig bytes.Buffer
	require.NoError(t, png.Encode(&sig, img))
	return port.PDFSeal{PDF: pdf.Bytes(), SignatureImage: sig.Bytes(), ApproverID: uuid.New(), DepartmentID: uuid.New(), RoleLevel: "approver",
		AuthTime: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), SignatureImageHash: "abc123"}
}

func pool(c *x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c)
	return p
}

func padesCode(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestSealPDFMakesAVerifiableTimestampedSignature(t *testing.T) {
	keys := newPadesKeys(t)
	tsa, root := padesTSA(t)
	in := padesInput(t)

	sealer := New(keys, tsa.URL, pool(root), 5*time.Second)
	sealer.now = func() time.Time { return fixedTime }
	got, err := sealer.SealPDF(context.Background(), uuid.New(), in)
	require.NoError(t, err)
	assert.Equal(t, 4, got.KeyVersion)
	assert.Equal(t, 4, keys.used, "the signature uses the key version whose chain is embedded")
	assert.Equal(t, fixedTime, got.SealedAt, "the seal time is the sealer's clock")

	doc, err := pdfsign.Open(bytes.NewReader(got.PDF), int64(len(got.PDF)))
	require.NoError(t, err)
	v := doc.Verify().TrustSelfSigned(true)
	sigs := v.Signatures()
	require.Len(t, sigs, 1)
	s := sigs[0]
	assert.True(t, s.Valid, "the PAdES signature verifies: %v", s.Errors)
	require.NotNil(t, s.Timestamp, "the signature carries a timestamp token")
	assert.Equal(t, in.ApproverID.String(), s.SignerName)
	assert.Equal(t, in.DepartmentID.String(), s.Location)
	assert.Equal(t, `{"auth_time":"2026-12-04T09:00:00Z","role_level":"approver","signature_image_hash":"abc123"}`, s.Contact,
		"the signed facts of §7.4.13 step 13")
	assert.True(t, s.Certificate.Equal(keys.chain[0]))
}

func TestSealPDFRefusals(t *testing.T) {
	keys := newPadesKeys(t)
	tsa, _ := padesTSA(t)
	other, _ := padesCA(t, "another root")
	_, err := New(keys, tsa.URL, pool(other), 5*time.Second).SealPDF(context.Background(), uuid.New(), padesInput(t))
	assert.Equal(t, errcode.TimestampUnavailable, padesCode(t, err), "a token outside the trust bundle (§16.17 rule 3)")

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer down.Close()
	_, err = New(keys, down.URL, pool(other), 5*time.Second).SealPDF(context.Background(), uuid.New(), padesInput(t))
	assert.Equal(t, errcode.TimestampUnavailable, padesCode(t, err), "the timestamp service down")

	keys.fail = true
	_, err = New(keys, tsa.URL, pool(other), 5*time.Second).SealPDF(context.Background(), uuid.New(), padesInput(t))
	assert.Equal(t, errcode.SealingUnavailable, padesCode(t, err), "the key service down (§7.4.1 step 9)")
}

func TestSealPDFRefusesWhatItCannotPrepare(t *testing.T) {
	tsa, root := padesTSA(t)
	keyDown := errcode.New(errcode.SealingUnavailable, "")

	t.Run("no current key version", func(t *testing.T) {
		keys := newPadesKeys(t)
		keys.latestErr = keyDown
		_, err := New(keys, tsa.URL, pool(root), 5*time.Second).SealPDF(context.Background(), uuid.New(), padesInput(t))
		assert.ErrorIs(t, err, keyDown)
		assert.Zero(t, keys.used, "nothing is signed")
	})
	t.Run("no chain for the version", func(t *testing.T) {
		keys := newPadesKeys(t)
		keys.chainErr = keyDown
		_, err := New(keys, tsa.URL, pool(root), 5*time.Second).SealPDF(context.Background(), uuid.New(), padesInput(t))
		assert.ErrorIs(t, err, keyDown)
		assert.Zero(t, keys.used, "nothing is signed")
	})
	t.Run("the PDF is not a PDF", func(t *testing.T) {
		keys := newPadesKeys(t)
		in := padesInput(t)
		in.PDF = []byte("not a pdf")
		_, err := New(keys, tsa.URL, pool(root), 5*time.Second).SealPDF(context.Background(), uuid.New(), in)
		assert.Equal(t, errcode.RenderUnavailable, padesCode(t, err))
		assert.Zero(t, keys.used, "nothing is signed")
	})
	t.Run("the signature image is not an image", func(t *testing.T) {
		keys := newPadesKeys(t)
		in := padesInput(t)
		in.SignatureImage = []byte("not an image")
		_, err := New(keys, tsa.URL, pool(root), 5*time.Second).SealPDF(context.Background(), uuid.New(), in)
		assert.Equal(t, errcode.SealingUnavailable, padesCode(t, err), "a failure before the key signed is a sealing failure, not a timestamp one")
		assert.Zero(t, keys.used, "nothing is signed")
	})
}

func TestKeySignerSignsOnlySHA256Digests(t *testing.T) {
	keys := newPadesKeys(t)
	s := &keySigner{ctx: context.Background(), keys: keys, tenantID: uuid.New(), version: 4}

	sig, err := s.Sign(nil, make([]byte, 64), crypto.SHA512)
	assert.Nil(t, sig)
	assert.Equal(t, errcode.SealingUnavailable, padesCode(t, err))
	assert.Equal(t, err, s.err, "the refusal is kept for SealPDF to report")
	assert.False(t, s.signed)
	assert.Zero(t, keys.used, "the key service is never asked to sign another digest")
}

// sealedPDF seals a PDF against a TSA whose root the sealer trusts.
func sealedPDF(t *testing.T) (*Sealer, []byte) {
	t.Helper()
	tsa, root := padesTSA(t)
	s := New(newPadesKeys(t), tsa.URL, pool(root), 5*time.Second)
	got, err := s.SealPDF(context.Background(), uuid.New(), padesInput(t))
	require.NoError(t, err)
	return s, got.PDF
}

var contentsHex = regexp.MustCompile(`/Contents\s*<([0-9a-fA-F]+)>`)

// rewriteSignature replaces the signature's CMS envelope in a sealed PDF with edit's result, padded to the same length
// so every offset in the file holds.
func rewriteSignature(t *testing.T, pdf []byte, edit func(cms []byte) []byte) []byte {
	t.Helper()
	loc := contentsHex.FindSubmatchIndex(pdf)
	require.NotNil(t, loc, "the sealed PDF has a signature dictionary")
	cms, err := hex.DecodeString(string(pdf[loc[2]:loc[3]]))
	require.NoError(t, err)
	edited := edit(append([]byte(nil), cms...))
	require.LessOrEqual(t, len(edited), len(cms))
	padded := append(edited, make([]byte, len(cms)-len(edited))...)
	out := append([]byte(nil), pdf...)
	copy(out[loc[2]:loc[3]], hex.EncodeToString(padded))
	return out
}

func TestTrustedTimestampRefusals(t *testing.T) {
	s, sealed := sealedPDF(t)
	require.NoError(t, s.trustedTimestamp(sealed), "the untouched seal passes")

	t.Run("not a PDF", func(t *testing.T) {
		assert.Error(t, s.trustedTimestamp([]byte("not a pdf")))
	})
	t.Run("no signature", func(t *testing.T) {
		assert.ErrorContains(t, s.trustedTimestamp(padesInput(t).PDF), "no timestamp token")
	})
	t.Run("the envelope is not CMS", func(t *testing.T) {
		garbage := rewriteSignature(t, sealed, func(cms []byte) []byte { return []byte{0x01, 0x02, 0x03} })
		err := s.trustedTimestamp(garbage)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "no timestamp token")
	})
	t.Run("the signature has no timestamp attribute", func(t *testing.T) {
		stripped := rewriteSignature(t, sealed, func(cms []byte) []byte {
			p7, err := pkcs7.Parse(cms)
			require.NoError(t, err)
			token := p7.Signers[0].UnauthenticatedAttributes[0].Value.Bytes
			i := bytes.Index(cms, token)
			require.GreaterOrEqual(t, i, 0)
			// The attribute's type is renamed, so the envelope parses with an unrelated unsigned attribute.
			oid, err := asn1.Marshal(oidSignatureTimeStamp)
			require.NoError(t, err)
			j := bytes.LastIndex(cms[:i], oid)
			require.GreaterOrEqual(t, j, 0)
			cms[j+len(oid)-1] ^= 0x01
			return cms
		})
		assert.ErrorContains(t, s.trustedTimestamp(stripped), "no timestamp token")
	})
	t.Run("the token is not a token", func(t *testing.T) {
		broken := rewriteSignature(t, sealed, func(cms []byte) []byte {
			p7, err := pkcs7.Parse(cms)
			require.NoError(t, err)
			token := p7.Signers[0].UnauthenticatedAttributes[0].Value.Bytes
			i := bytes.Index(cms, token)
			require.GreaterOrEqual(t, i, 0)
			cms[i] = 0x31 // a SET where the token's SEQUENCE belongs
			return cms
		})
		err := s.trustedTimestamp(broken)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "no timestamp token")
	})
}

func TestTimestampTokenReturnsASignatureIterationError(t *testing.T) {
	failing := func(yield func(*pdfsign.Signature, error) bool) { yield(nil, errors.New("malformed signature")) }
	assert.NotPanics(t, func() {
		token, err := timestampToken(failing)
		assert.Nil(t, token)
		assert.EqualError(t, err, "malformed signature")
	})
}

func TestMustPanicsOnAnImpossibleError(t *testing.T) {
	assert.Equal(t, 7, must(7, nil))
	assert.PanicsWithValue(t, "pades: impossible error: boom", func() { must(0, errors.New("boom")) })
}
