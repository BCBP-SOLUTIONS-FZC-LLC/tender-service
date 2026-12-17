//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/converter"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/wordtemplate"
)

// wordtemplateParts is a company template as Word saves one: a header and a footer of its own, a title style, a table of
// the Tender's details and the Section block.
var wordtemplateParts = map[string]string{
	"[Content_Types].xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>
<Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
<Override PartName="/word/header1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.header+xml"/>
<Override PartName="/word/footer1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.footer+xml"/></Types>`,
	"_rels/.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`,
	"word/_rels/document.xml.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/header" Target="header1.xml"/>
<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/footer" Target="footer1.xml"/></Relationships>`,
	"word/header1.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:pPr><w:pBdr><w:bottom w:val="single" w:sz="12" w:space="4" w:color="1F5C99"/></w:pBdr></w:pPr>
<w:r><w:rPr><w:b/><w:color w:val="1F5C99"/><w:sz w:val="28"/></w:rPr><w:t>EXAMPLE CONTRACTING</w:t></w:r></w:p></w:hdr>`,
	"word/footer1.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:ftr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:pPr><w:jc w:val="center"/></w:pPr>
<w:r><w:rPr><w:sz w:val="16"/></w:rPr><w:t xml:space="preserve">{{document.title}}, version {{document.version}}, page </w:t></w:r><w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText xml:space="preserve"> PAGE </w:instrText></w:r><w:r><w:fldChar w:fldCharType="end"/></w:r></w:p></w:ftr>`,
	"word/document.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body>
<w:p><w:pPr><w:spacing w:before="240" w:after="240"/></w:pPr><w:r><w:rPr><w:b/><w:sz w:val="44"/></w:rPr><w:t>{{document.title}}</w:t></w:r></w:p>
<w:tbl><w:tblPr><w:tblW w:w="9000" w:type="dxa"/><w:tblBorders><w:top w:val="single" w:sz="4"/><w:bottom w:val="single" w:sz="4"/><w:insideH w:val="single" w:sz="4"/></w:tblBorders></w:tblPr><w:tblGrid><w:gridCol w:w="2500"/><w:gridCol w:w="6500"/></w:tblGrid>
<w:tr><w:tc><w:p><w:r><w:t>Tender</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>{{tender.title}} ({{tender.reference}})</w:t></w:r></w:p></w:tc></w:tr>
<w:tr><w:tc><w:p><w:r><w:t>Client</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>{{client.name}}</w:t></w:r></w:p></w:tc></w:tr>
<w:tr><w:tc><w:p><w:r><w:t>Date</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>{{document.date}}</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
<w:p><w:r><w:t>{{#sections}}</w:t></w:r></w:p>
<w:p><w:pPr><w:spacing w:before="240"/></w:pPr><w:r><w:rPr><w:b/><w:color w:val="1F5C99"/><w:sz w:val="28"/></w:rPr><w:t>{{section.title}}</w:t></w:r></w:p>
<w:p><w:pPr><w:spacing w:after="120"/></w:pPr><w:r><w:t>{{section.text}}</w:t></w:r></w:p>
<w:p><w:r><w:t>{{/sections}}</w:t></w:r></w:p>
<w:sectPr><w:headerReference w:type="default" r:id="rId1"/><w:footerReference w:type="default" r:id="rId2"/><w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1800" w:right="1440" w:bottom="1440" w:left="1440" w:header="700" w:footer="700" w:gutter="0"/></w:sectPr>
</w:body></w:document>`,
}

func TestFilledWordTemplateConvertsToPDF(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "gotenberg/gotenberg:9.14.0@sha256:8edd96f0388e01c5f6b1ea84fe53d5f98abcd68a444030260004551f84433cf9",
			Cmd:          []string{"gotenberg", "--libreoffice-auto-start=true"},
			ExposedPorts: []string{"3000/tcp"},
			WaitingFor:   wait.ForHTTP("/health").WithPort("3000/tcp").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.PortEndpoint(ctx, "3000/tcp", "http")
	require.NoError(t, err)
	var file bytes.Buffer
	z := zip.NewWriter(&file)
	for name, part := range wordtemplateParts {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, part)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())

	filled, err := wordtemplate.Fill(file.Bytes(), wordtemplate.Document{
		Values: map[string]string{
			wordtemplate.DocumentTitle: "Technical offer", wordtemplate.DocumentVersion: "1", wordtemplate.DocumentDate: "17 December 2026",
			wordtemplate.TenderTitle: "Ring road interchange", wordtemplate.TenderReference: "RTA/2026/114", wordtemplate.ClientName: "شركة الطرق الحديثة",
		},
		Sections: []wordtemplate.Section{
			{Title: "Scope", Text: "Two flyovers and four slip roads for شركة الطرق الحديثة.\nThe works take 18 months."},
			{Title: "نطاق العمل", Text: "يشمل العمل جسرين وأربعة طرق فرعية بقيمة 1,250,000 درهم (شاملة الضريبة).\nمدة التنفيذ 18 شهرًا وفق المواصفة ISO 9001."},
		},
	})
	require.NoError(t, err)
	pdf, err := converter.New(base, nil, 64<<20, 2*time.Minute).Convert(ctx, "document.docx", filled, commercial.FormatPDF)

	require.NoError(t, err)
	assert.True(t, commercial.IsPDF(pdf))
}
