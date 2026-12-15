// Package pades seals artifacts as PAdES PDFs with the tenant's sealing key (LLD §7.4.1, §7.4.13).
package pades

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"time"

	"github.com/digitorus/pdfsign"
	"github.com/digitorus/pkcs7"
	tsp "github.com/digitorus/timestamp"
	"github.com/google/uuid"
	"github.com/gowebpki/jcs"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.PDFSealer = (*Sealer)(nil)

type Sealer struct {
	keys    port.SigningKeys
	tsaURL  string
	roots   *x509.CertPool
	timeout time.Duration
	now     func() time.Time
}

// New takes the timestamp service URL and the roots its tokens must chain to, and bounds the whole seal by timeout.
func New(keys port.SigningKeys, tsaURL string, roots *x509.CertPool, timeout time.Duration) *Sealer {
	return &Sealer{keys: keys, tsaURL: tsaURL, roots: roots, timeout: timeout, now: time.Now}
}

// The visible mark sits at the foot of the last page, in PDF points.
var (
	markAt   = [2]float64{360, 36}
	markSize = [2]float64{200, 70}
)

// SealPDF signs the PDF as an approval signature with the current sealing key version, whose chain it embeds;
// pdfsign obtains the timestamp, and the token's authority must chain to the trust bundle before the PDF is returned.
// The approver's facts ride in the signature dictionary, which the signature covers.
func (s *Sealer) SealPDF(ctx context.Context, tenantID uuid.UUID, in port.PDFSeal) (port.PDFSealed, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	version, err := s.keys.LatestVersion(ctx, tenantID)
	if err != nil {
		return port.PDFSealed{}, err
	}
	chain, err := s.keys.Chain(ctx, tenantID, version)
	if err != nil {
		return port.PDFSealed{}, err
	}
	facts := must(jcs.Transform(must(json.Marshal(map[string]string{
		"role_level": in.RoleLevel, "auth_time": in.AuthTime.UTC().Format(time.RFC3339Nano), "signature_image_hash": in.SignatureImageHash,
	}))))
	doc, err := pdfsign.Open(bytes.NewReader(in.PDF), int64(len(in.PDF)))
	if err != nil {
		return port.PDFSealed{}, errcode.Wrap(errcode.RenderUnavailable, "", err)
	}
	mark := pdfsign.NewAppearance(markSize[0], markSize[1])
	mark.Image(doc.AddImage("approver_signature", in.SignatureImage)).Rect(0, 0, markSize[0], markSize[1]).ScaleFit()
	signer := &keySigner{ctx: ctx, keys: s.keys, tenantID: tenantID, version: version, public: chain[0].PublicKey}
	at := s.now()
	doc.Sign(signer, chain[0], chain[1:]...).
		Type(pdfsign.ApprovalSignature).Format(pdfsign.PAdES_B_T).Digest(crypto.SHA256).
		SignerName(in.ApproverID.String()).Location(in.DepartmentID.String()).Reason("approved").Contact(string(facts)).
		Appearance(mark, markAt[0], markAt[1]).Page(doc.Reader().NumPage()).
		Timestamp(s.tsaURL).Context(ctx)
	var out bytes.Buffer
	_, err = doc.Write(&out)
	switch {
	case signer.err != nil:
		return port.PDFSealed{}, signer.err
	case err != nil && signer.signed:
		return port.PDFSealed{}, errcode.Wrap(errcode.TimestampUnavailable, "", err)
	case err != nil:
		return port.PDFSealed{}, errcode.Wrap(errcode.SealingUnavailable, "", err)
	}
	if err := s.trustedTimestamp(out.Bytes()); err != nil {
		return port.PDFSealed{}, errcode.Wrap(errcode.TimestampUnavailable, "", err)
	}
	return port.PDFSealed{PDF: out.Bytes(), KeyVersion: version, TSAProfile: "platform", SealedAt: at}, nil
}

// oidSignatureTimeStamp is the CMS unsigned attribute that carries the signature's RFC 3161 token (RFC 3161 annex A).
var oidSignatureTimeStamp = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 14}

// trustedTimestamp confirms the sealed PDF's one signature carries a token issued by a timestamping authority under
// the trust bundle (§16.17 rule 3).
func (s *Sealer) trustedTimestamp(sealed []byte) error {
	doc, err := pdfsign.Open(bytes.NewReader(sealed), int64(len(sealed)))
	if err != nil {
		return err
	}
	token, err := timestampToken(doc.Signatures())
	if err != nil {
		return err
	}
	if token == nil {
		return errors.New("the sealed PDF carries no timestamp token")
	}
	ts, err := tsp.Parse(token)
	if err != nil {
		return err
	}
	p7, err := pkcs7.Parse(token)
	if err != nil {
		return err
	}
	return p7.VerifyWithOpts(x509.VerifyOptions{
		Roots: s.roots, CurrentTime: ts.Time, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	})
}

// timestampToken reads the timestamp token of the signatures' CMS envelopes, nil when none carries one.
func timestampToken(signatures iter.Seq2[*pdfsign.Signature, error]) ([]byte, error) {
	var token []byte
	for sig, err := range signatures {
		if err != nil {
			return nil, err
		}
		p7, err := pkcs7.Parse(sig.Contents())
		if err != nil {
			return nil, err
		}
		for _, si := range p7.Signers {
			for _, a := range si.UnauthenticatedAttributes {
				if a.Type.Equal(oidSignatureTimeStamp) {
					token = a.Value.Bytes // the SET's one element
				}
			}
		}
	}
	return token, nil
}

// must unwraps a call that cannot fail: a map of strings marshals and canonicalises.
func must[T any](v T, err error) T {
	if err != nil {
		panic("pades: impossible error: " + err.Error())
	}
	return v
}

// keySigner signs pdfsign's digest of the signed attributes in the key service with a pinned key version.
type keySigner struct {
	ctx      context.Context
	keys     port.SigningKeys
	tenantID uuid.UUID
	version  int
	public   crypto.PublicKey
	signed   bool
	err      error
}

func (k *keySigner) Public() crypto.PublicKey { return k.public }

func (k *keySigner) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts.HashFunc() != crypto.SHA256 {
		k.err = errcode.Wrap(errcode.SealingUnavailable, "", fmt.Errorf("pdf seal asked for %v", opts.HashFunc()))
		return nil, k.err
	}
	sig, _, err := k.keys.Sign(k.ctx, k.tenantID, k.version, digest)
	if err != nil {
		k.err = err
		return nil, err
	}
	k.signed = true
	return sig, nil
}
