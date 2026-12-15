package platformsealing

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/pades"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func markImage(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 4))
	img.Set(1, 1, color.Black)
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func approval(t *testing.T) port.PDFSeal {
	t.Helper()
	return port.PDFSeal{
		PDF: sealtest.NewPDF(t), SignatureImage: markImage(t), ApproverID: uuid.New(), DepartmentID: uuid.New(), RoleLevel: "approver",
		AuthTime: time.Date(2026, 12, 4, 9, 30, 15, 123456789, time.FixedZone("plus3", 3*3600)), SignatureImageHash: "image-hash",
	}
}

func TestSealPDFWritesTheSignerAndTheFactsTheApprovalAlwaysCarried(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	in := approval(t)

	got, err := f.set.PDFs.SealPDF(ctx, f.tenant, in)
	require.NoError(t, err)
	assert.Equal(t, 1, got.KeyVersion)
	assert.Equal(t, "platform", got.TSAProfile, "the timestamp authority profile that issued the signature's timestamp")
	assert.False(t, got.SealedAt.IsZero())
	assert.Equal(t, 1, f.aug.Requests(), "the signature is extended to B-LT")

	verifier, err := pades.NewVerifier(f.set.transit, pades.VerifyOptions{TSA: f.settings.TSATrust, SigningBundle: f.ca.SigningBundle})
	require.NoError(t, err)
	res, err := verifier.VerifyPDF(ctx, f.tenant, got.KeyVersion, got.PDF)
	require.NoError(t, err)
	assert.Equal(t, pades.LevelBLT, res.Level)
	assert.Equal(t, in.ApproverID.String(), res.SignerName, "the approver is the signer name")
	assert.Equal(t, in.DepartmentID.String(), res.Location, "the owning department is the location")
	assert.Equal(t, "approved", res.Reason)
	assert.Equal(t, map[string]string{
		"role_level": "approver", "auth_time": "2026-12-04T06:30:15.123456789Z", "signature_image_hash": "image-hash",
	}, res.Attributes, "the three facts the signature covers, the authentication time in UTC")
	assert.Equal(t, seal.TSAPlatform, res.TSAProfile)
}

func TestSealPDFAnswersEachFailureWithItsCode(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.aug.SetFaults(sealtest.AugmenterFaults{HTTPStatus: 503})
	got, err := f.set.PDFs.SealPDF(ctx, f.tenant, approval(t))
	assertCode(t, err, errcode.SealingUnavailable)
	assert.Empty(t, got.PDF, "no half-sealed PDF")

	f.aug.SetFaults(sealtest.AugmenterFaults{Refuse: sealtest.RefuseEvidenceUnavailable})
	_, err = f.set.PDFs.SealPDF(ctx, f.tenant, approval(t))
	assertCode(t, err, errcode.SealingUnavailable)
	f.aug.SetFaults(sealtest.AugmenterFaults{})

	f.tsa.SetFaults(sealtest.TSAFaults{HTTPStatus: 503})
	_, err = f.set.PDFs.SealPDF(ctx, f.tenant, approval(t))
	assertCode(t, err, errcode.TimestampUnavailable)
	f.tsa.SetFaults(sealtest.TSAFaults{})

	f.transit.SetFaults(sealtest.TransitFaults{HTTPStatus: 503})
	_, err = f.set.PDFs.SealPDF(ctx, uuid.New(), approval(t))
	assertCode(t, err, errcode.SealingUnavailable)
	f.transit.SetFaults(sealtest.TransitFaults{})

	notAPDF := approval(t)
	notAPDF.PDF = []byte("not a pdf")
	_, err = f.set.PDFs.SealPDF(ctx, f.tenant, notAPDF)
	assertCode(t, err, errcode.RenderUnavailable)
}
