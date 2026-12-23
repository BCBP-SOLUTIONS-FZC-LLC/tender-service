package domainprofile

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

// maxTemplate is one byte over the largest template, so a larger file is refused as one and not cut (§16.12).
const maxTemplate = 10<<20 + 1

// Templates reads the files of a company's Word templates. A version's file never changes.
type Templates struct {
	peer    *peer.Client
	timeout time.Duration
}

var _ portseal.TemplateFiles = (*Templates)(nil)

func NewTemplates(p *peer.Client, timeout time.Duration) *Templates {
	return &Templates{peer: p, timeout: timeout}
}

func (t *Templates) TemplateFile(ctx context.Context, tenantID uuid.UUID, templateID, version string) ([]byte, error) {
	var body []byte
	err := t.peer.Do(ctx, peer.Call{
		Operation: "rendering_template", Method: http.MethodGet, Tenant: tenantID, Caller: peer.System, Timeout: t.timeout, Response: &body, MaxBytes: maxTemplate,
		Path: "/api/v1/internal/tenants/" + tenantID.String() + "/domains/tender/rendering-templates/" + url.PathEscape(templateID) +
			"/versions/" + url.PathEscape(version) + "/content",
	})
	var refused *peer.StatusError
	if errors.As(err, &refused) {
		t.peer.CountUnmapped(refused)
	}
	return body, err
}
