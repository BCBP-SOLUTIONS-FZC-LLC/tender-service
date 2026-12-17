package sealing_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// wordTemplate is a company template with the paragraphs and a Section block.
func wordTemplate(t *testing.T, texts ...string) []byte {
	t.Helper()
	var body strings.Builder
	for _, s := range append(texts, "{{#sections}}", "{{section.title}}", "{{section.text}}", "{{/sections}}") {
		body.WriteString(`<w:p><w:r><w:t>` + s + `</w:t></w:r></w:p>`)
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, part := range map[string]string{
		"[Content_Types].xml": `<Types><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` + body.String() + `</w:body></w:document>`,
	} {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, part)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	return buf.Bytes()
}

func wordText(t *testing.T, file []byte) string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	require.NoError(t, err)
	f, err := z.Open("word/document.xml")
	require.NoError(t, err)
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(b)
}

type tenderOf struct {
	tender lifecycle.Tender
	err    error
}

func (f tenderOf) Get(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
	return f.tender, f.err
}

type templateRig struct {
	*artifactRig
	profiles  *mocks.MockProfileSource
	files     *sealingmocks.MockTemplateFiles
	converter *sealingmocks.MockPDFConverter
	src       portauth.RenderSource
}

// newTemplateRig is a company whose profile names the template "letter", version 3, for the Deliverable key "tech".
func newTemplateRig(t *testing.T, template []byte, tenders tenderOf) *templateRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &templateRig{artifactRig: newArtifactRig(t), profiles: mocks.NewMockProfileSource(ctrl), files: sealingmocks.NewMockTemplateFiles(ctrl),
		converter: sealingmocks.NewMockPDFConverter(ctrl), src: plainSource}
	r.src.TenderID, r.src.DeliverableKey, r.src.ProfileVersion = uuid.New(), "tech", "7"
	sum := sha256.Sum256(template)
	prof, err := profile.Parse([]byte(`{"rendering_templates": {"templates": [{"template_id": "letter", "version": "3", "name": "Letterhead", "sha256": "` +
		hex.EncodeToString(sum[:]) + `"}], "defaults": {"tech": "letter", "price": "gone"}}}`))
	require.NoError(t, err)
	r.profiles.EXPECT().Pinned(gomock.Any(), r.tenant, "7").Return(prof, nil).AnyTimes()
	r.svc.WithTemplates(svcseal.TemplateDeps{Profiles: r.profiles, Files: r.files, Converter: r.converter, Tenders: tenders})
	return r
}

func (r *templateRig) stores(pdf any) {
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.tenant, "artifact", gomock.Any(), pdf).Return("vault:v1:x", nil)
	r.objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Nil()).Return("up-1", nil)
	r.objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), "up-1", int32(1), []byte("vault:v1:x")).Return(nil)
	r.objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), "up-1").Return("", nil)
}

func TestRenderFillsTheCompanysTemplateAndRecordsItsVersion(t *testing.T) {
	template := wordTemplate(t, "{{document.title}} v{{document.version}}", "{{tender.title}} {{tender.reference}} for {{client.name}}", "{{document.date}}")
	r := newTemplateRig(t, template, tenderOf{tender: lifecycle.Tender{Title: "Harbour", ClientReference: new("T-9"), ClientName: new("Port Co")}})
	deliverable := uuid.New()
	sealed := sealing.ArtifactSealed
	r.store.EXPECT().Artifacts(gomock.Any(), r.tenant, deliverable, &sealed, nil, gomock.Any()).Return([]sealing.Artifact{{}}, nil)
	r.files.EXPECT().TemplateFile(gomock.Any(), r.tenant, "letter", "3").Return(template, nil)
	var word string
	r.converter.EXPECT().Convert(gomock.Any(), "document.docx", gomock.Any(), "pdf").DoAndReturn(func(_ context.Context, _ string, body []byte, _ string) ([]byte, error) {
		word = wordText(t, body)
		return []byte("%PDF-branded"), nil
	})
	r.stores([]byte("%PDF-branded"))

	got, err := r.svc.Render(context.Background(), r.tenant, deliverable, r.src)

	require.NoError(t, err)
	assert.Equal(t, "letter@3", got.Template)
	assert.Equal(t, r.src.Versions, got.Versions)
	for _, want := range []string{">Offer v2<", ">Harbour T-9 for Port Co<", ">Scope<", ">Bridge works.<"} {
		assert.Contains(t, word, want)
	}
	assert.NotContains(t, word, "{{")
}

func TestRenderWithNoTemplateOfTheKeyIsThePlainOne(t *testing.T) {
	r := newTemplateRig(t, nil, tenderOf{})
	r.src.DeliverableKey = "plan"
	r.stores(gomock.Any())

	got, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), r.src)

	require.NoError(t, err)
	assert.Equal(t, sealing.TemplatePlain, got.Template)
}

// No case falls back to the plain template: an approver would sign a document the company did not design.
func TestRenderWithACompanyTemplateStoresNothingWhenItFails(t *testing.T) {
	down := errors.New("down")
	template := wordTemplate(t)
	count := func(r *templateRig) {
		r.store.EXPECT().Artifacts(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil, gomock.Any()).Return(nil, nil)
	}
	serves := func(r *templateRig, file []byte, err error) {
		r.files.EXPECT().TemplateFile(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(file, err)
	}
	converts := func(r *templateRig, err error) {
		serves(r, template, nil)
		count(r)
		r.converter.EXPECT().Convert(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, err)
	}
	cases := []struct {
		name     string
		template []byte
		arrange  func(r *templateRig)
		code     errcode.Code
		detail   string
	}{
		{"the profile names a template it does not hold", template, func(r *templateRig) { r.src.DeliverableKey = "price" }, errcode.RenderingTemplateInvalid, "price"},
		{"the template file cannot be read", template, func(r *templateRig) { serves(r, nil, down) }, errcode.RenderUnavailable, ""},
		{"the file is not the one the profile names", template, func(r *templateRig) { serves(r, []byte("other"), nil) }, errcode.RenderUnavailable, ""},
		{"the template cannot be used", []byte("no word file"), func(r *templateRig) {
			serves(r, []byte("no word file"), nil)
			count(r)
		}, errcode.RenderingTemplateInvalid, "Letterhead"},
		{"the converter is down", template, func(r *templateRig) { converts(r, down) }, errcode.RenderUnavailable, ""},
		{"the converter refuses the file", template, func(r *templateRig) { converts(r, portcomm.ErrConversionFailed) }, errcode.RenderingTemplateInvalid, "Letterhead"},
		{"a Section holds a direction override", template, func(r *templateRig) {
			r.src.Sections = []portauth.RenderSection{{Title: "Terms", Text: "a" + string(rune(0x202E)) + "b"}}
		}, errcode.ArtifactCharacterUnsupported, "U+202E"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTemplateRig(t, tc.template, tenderOf{})
			tc.arrange(r)

			_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), r.src)

			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.code, e.Code)
			assert.Contains(t, e.Detail, tc.detail)
		})
	}

	t.Run("the Tender cannot be read", func(t *testing.T) {
		r := newTemplateRig(t, template, tenderOf{err: down})
		serves(r, template, nil)
		_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), r.src)
		assert.ErrorIs(t, err, down)
	})
	t.Run("the earlier artifacts cannot be read", func(t *testing.T) {
		r := newTemplateRig(t, template, tenderOf{})
		serves(r, template, nil)
		r.store.EXPECT().Artifacts(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil, gomock.Any()).Return(nil, down)
		_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), r.src)
		assert.ErrorIs(t, err, down)
	})
	t.Run("the pinned profile version is gone, which is the service's own fault", func(t *testing.T) {
		r := newTemplateRig(t, template, tenderOf{})
		r.src.ProfileVersion = "8"
		r.profiles.EXPECT().Pinned(gomock.Any(), r.tenant, "8").Return(profile.Profile{}, errcode.New(errcode.ProfileVersionNotFound, ""))
		_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), r.src)
		require.Error(t, err)
		_, coded := errcode.As(err)
		assert.False(t, coded)
	})
	t.Run("the profile cannot be read", func(t *testing.T) {
		r := newTemplateRig(t, template, tenderOf{})
		r.src.ProfileVersion = "8"
		r.profiles.EXPECT().Pinned(gomock.Any(), r.tenant, "8").Return(profile.Profile{}, down)
		_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), r.src)
		assert.ErrorIs(t, err, down)
	})
}
