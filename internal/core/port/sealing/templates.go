package sealing

import (
	"context"

	"github.com/google/uuid"
)

// TemplateFiles reads a company's Word template from the Domain Profile Service (§16.12). An error is a service that
// did not answer, or an answer that is no template.
type TemplateFiles interface {
	TemplateFile(ctx context.Context, tenantID uuid.UUID, templateID, version string) ([]byte, error)
}

// PDFConverter turns a filled Word file into PDF in the renderer pod (§7.4.10 step 4, §12.11 rule 12).
type PDFConverter interface {
	Convert(ctx context.Context, name string, body []byte, format string) ([]byte, error)
}
