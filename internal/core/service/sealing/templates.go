package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/wordtemplate"
)

const (
	wordFile  = "document.docx"
	formatPDF = "pdf"
	// sealedCounted bounds the count of a Deliverable's earlier sealed artifacts, one per offer round.
	sealedCounted = 100
)

type tenderReader interface {
	Get(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
}

// TemplateDeps are what a render with a company's Word template needs (§2.9.5, §7.4.10 step 4).
type TemplateDeps struct {
	Profiles  port.ProfileSource
	Files     portseal.TemplateFiles
	Converter portseal.PDFConverter
	Tenders   tenderReader
}

// WithTemplates renders with the company's template where its profile names one. Without it every render is plain.
func (a *Artifacts) WithTemplates(d TemplateDeps) *Artifacts {
	a.templates = &d
	return a
}

// layout renders the PDF and names the template that gave it. A company's template that fails is never replaced by the
// plain one, because the approver would sign a document the company did not design.
func (a *Artifacts) layout(ctx context.Context, tenantID, deliverableID uuid.UUID, src portauth.RenderSource) ([]byte, string, error) {
	var chosen profile.RenderingTemplate
	var named bool
	if a.templates != nil {
		prof, err := a.templates.Profiles.Pinned(ctx, tenantID, src.ProfileVersion)
		if e, ok := errcode.As(err); ok && e.Code == errcode.ProfileVersionNotFound {
			return nil, "", fmt.Errorf("the pinned profile version %s of a live Deliverable is gone: %s", src.ProfileVersion, e.Detail)
		}
		if err != nil {
			return nil, "", err
		}
		chosen, named = prof.RenderingTemplate(src.DeliverableKey)
	}
	if !named {
		pdf, err := Plain(src)
		if _, coded := errcode.As(err); err != nil && !coded {
			err = unrendered(err)
		}
		return pdf, sealing.TemplatePlain, err
	}
	if chosen.ID == "" {
		return nil, "", errcode.New(errcode.RenderingTemplateInvalid, fmt.Sprintf("The Domain Profile holds no template for the Deliverable key %q, though it names one.", src.DeliverableKey))
	}
	if err := checkCharacters(src, wordtemplate.Unsupported, "a document cannot hold"); err != nil {
		return nil, "", err
	}
	pdf, err := a.branded(ctx, tenantID, deliverableID, src, chosen)
	return pdf, chosen.ID + "@" + chosen.Version, err
}

func (a *Artifacts) branded(ctx context.Context, tenantID, deliverableID uuid.UUID, src portauth.RenderSource, chosen profile.RenderingTemplate) ([]byte, error) {
	template, err := a.templates.Files.TemplateFile(ctx, tenantID, chosen.ID, chosen.Version)
	if err != nil {
		return nil, unrendered(err)
	}
	if sum := sha256.Sum256(template); !strings.EqualFold(hex.EncodeToString(sum[:]), chosen.SHA256) {
		return nil, unrendered(fmt.Errorf("the file of template %s@%s is not the one its profile names", chosen.ID, chosen.Version))
	}
	doc, err := a.document(ctx, tenantID, deliverableID, src)
	if err != nil {
		return nil, err
	}
	filled, err := wordtemplate.Fill(template, doc)
	var bad *wordtemplate.InvalidError
	if errors.As(err, &bad) {
		return nil, errcode.Wrap(errcode.RenderingTemplateInvalid, fmt.Sprintf("The template %q cannot be used: %s.", chosen.Name, bad.Reason), err)
	}
	if err != nil {
		return nil, unrendered(err)
	}
	pdf, err := a.templates.Converter.Convert(ctx, wordFile, filled, formatPDF)
	if errors.Is(err, portcomm.ErrConversionFailed) || errors.Is(err, portcomm.ErrConversionTooLarge) {
		return nil, errcode.Wrap(errcode.RenderingTemplateInvalid, fmt.Sprintf("The template %q cannot be converted to PDF.", chosen.Name), err)
	}
	if err != nil {
		return nil, unrendered(err)
	}
	return pdf, nil
}

// document reads what the template shows. The version counts the Deliverable's approvals, so a first issue is 1 and the
// document of a revised offer is 2.
func (a *Artifacts) document(ctx context.Context, tenantID, deliverableID uuid.UUID, src portauth.RenderSource) (wordtemplate.Document, error) {
	t, err := a.templates.Tenders.Get(ctx, tenantID, src.TenderID)
	if err != nil {
		return wordtemplate.Document{}, err
	}
	state := sealing.ArtifactSealed
	earlier, err := a.store.Artifacts(ctx, tenantID, deliverableID, &state, nil, sealedCounted)
	if err != nil {
		return wordtemplate.Document{}, err
	}
	doc := wordtemplate.Document{Values: map[string]string{
		wordtemplate.DocumentTitle:   src.Title,
		wordtemplate.DocumentVersion: strconv.Itoa(len(earlier) + 1),
		wordtemplate.DocumentDate:    a.now().UTC().Format("2 January 2006"),
		wordtemplate.TenderTitle:     t.Title,
	}}
	if t.ClientReference != nil {
		doc.Values[wordtemplate.TenderReference] = *t.ClientReference
	}
	if t.ClientName != nil {
		doc.Values[wordtemplate.ClientName] = *t.ClientName
	}
	for _, s := range src.Sections {
		doc.Sections = append(doc.Sections, wordtemplate.Section{Title: s.Title, Text: s.Text})
	}
	return doc, nil
}

func unrendered(err error) error { return errcode.Wrap(errcode.RenderUnavailable, "", err) }
