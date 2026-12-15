package platformsealing

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/pades"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealerr"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.PDFSealer = (*PDFs)(nil)

// PDFs seals approval PDFs with the library's PDF sealer, which signs with the tenant's sealing key and extends the
// signature to PAdES-B-LT.
type PDFs struct{ p *pades.PDFSealer }

func NewPDFs(p *pades.PDFSealer) *PDFs { return &PDFs{p: p} }

// SealPDF writes the approver as the signer name, the owning department as the location and the facts about the approver
// as the signed attributes, which the library canonicalises into the signature's contact field.
func (p *PDFs) SealPDF(ctx context.Context, tenantID uuid.UUID, in port.PDFSeal) (port.PDFSealed, error) {
	out, err := p.p.SealPDF(ctx, tenantID, pades.PDFSeal{
		PDF: in.PDF, Mark: in.SignatureImage, SignerName: in.ApproverID.String(), Location: in.DepartmentID.String(), Reason: "approved",
		Attributes: map[string]string{
			"role_level": in.RoleLevel, "auth_time": in.AuthTime.UTC().Format(time.RFC3339Nano), "signature_image_hash": in.SignatureImageHash,
		},
	})
	if errors.Is(err, sealerr.ErrInvalidInput) {
		// A PDF the sealer cannot open is a failed render, as before the library (LLD Appendix A, RENDER_UNAVAILABLE).
		return port.PDFSealed{}, errcode.Wrap(errcode.RenderUnavailable, "", err)
	}
	if err != nil {
		return port.PDFSealed{}, mapError(err)
	}
	return port.PDFSealed{PDF: out.PDF, KeyVersion: out.KeyVersion, TSAProfile: string(out.TSAProfile), SealedAt: out.SealedAt}, nil
}
