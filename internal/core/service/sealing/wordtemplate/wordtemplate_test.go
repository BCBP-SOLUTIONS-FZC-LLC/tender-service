package wordtemplate_test

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/wordtemplate"
)

const (
	ns       = ` xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"`
	docType  = "application/vnd.openxmlformats-officedocument.wordprocessingml."
	relTypes = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/"
)

func para(text string) string { return `<w:p><w:r><w:t>` + text + `</w:t></w:r></w:p>` }

const block = `<w:p><w:r><w:t>{{#sections}}</w:t></w:r></w:p>` +
	`<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>{{section.title}}</w:t></w:r></w:p>` +
	`<w:p><w:pPr><w:pStyle w:val="Body"/><w:jc w:val="both"/></w:pPr><w:r><w:rPr><w:i/></w:rPr><w:t>{{section.text}}</w:t></w:r></w:p>` +
	`<w:p><w:r><w:t>{{/sections}}</w:t></w:r></w:p>`

// template is a Word file with the body, and with any part replaced or added.
func template(t *testing.T, body string, parts map[string]string) []byte {
	t.Helper()
	all := map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Override PartName="/word/document.xml" ContentType="` + docType + `document.main+xml"/>` +
			`<Override PartName="/word/header1.xml" ContentType="` + docType + `header+xml"/></Types>`,
		"word/document.xml":            `<w:document` + ns + `><w:body>` + body + `<w:sectPr/></w:body></w:document>`,
		"word/header1.xml":             `<w:hdr` + ns + `>` + para("{{client.name}}") + `</w:hdr>`,
		"word/media/logo.png":          "PNG",
		"word/_rels/document.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"/>`,
	}
	for name, part := range parts {
		all[name] = part
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, name := range []string{"[Content_Types].xml", "word/document.xml", "word/header1.xml", "word/media/logo.png", "word/_rels/document.xml.rels"} {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, all[name])
		require.NoError(t, err)
		delete(all, name)
	}
	for name, part := range all {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, part)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	return buf.Bytes()
}

func part(t *testing.T, file []byte, name string) string {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	require.NoError(t, err)
	f, err := r.Open(name)
	require.NoError(t, err)
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return string(b)
}

// texts reads each paragraph's text of a part, and fails on XML that is not well formed.
func texts(t *testing.T, file []byte, name string) []string {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(part(t, file, name)))
	out, inText := []string{}, false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		switch e := tok.(type) {
		case xml.StartElement:
			switch e.Name.Local {
			case "p":
				out = append(out, "")
			case "tab":
				out[len(out)-1] += "\t"
			}
			inText = e.Name.Local == "t"
		case xml.EndElement:
			inText = false
		case xml.CharData:
			if inText {
				out[len(out)-1] += string(e)
			}
		}
	}
}

var offer = wordtemplate.Document{
	Values: map[string]string{
		wordtemplate.DocumentTitle: "Technical offer", wordtemplate.DocumentVersion: "2", wordtemplate.DocumentDate: "17 December 2026",
		wordtemplate.TenderTitle: "Harbour bridge", wordtemplate.TenderReference: "T-114", wordtemplate.ClientName: "Port & Sons <Ltd>",
	},
	Sections: []wordtemplate.Section{{Title: "Scope", Text: "First line.\r\n\r\nSecond\tline {{client.name}}."}, {Title: "Programme", Text: "Ten weeks."}},
}

func TestFillPutsTheDocumentIntoTheCompanysLayout(t *testing.T) {
	body := para("{{document.title}} v{{ document.version }}, {{document.date}}") + para("{{tender.title}} ({{tender.reference}})") + block + para("End")

	got, err := wordtemplate.Fill(template(t, body, nil), offer)

	require.NoError(t, err)
	assert.Equal(t, []string{
		"Technical offer v2, 17 December 2026", "Harbour bridge (T-114)",
		"Scope", "First line.", "", "Second\tline {{client.name}}.", "Programme", "Ten weeks.", "End",
	}, texts(t, got, "word/document.xml"), "a text that looks like a placeholder is printed as it was written")
	assert.Equal(t, []string{"Port & Sons <Ltd>"}, texts(t, got, "word/header1.xml"))
	assert.Equal(t, "PNG", part(t, got, "word/media/logo.png"))
	assert.Equal(t, 4, strings.Count(part(t, got, "word/document.xml"), `<w:pStyle w:val="Body"/>`), "each line keeps the paragraph's style")
}

// Word splits a typed placeholder over several runs, for spelling marks or a format change.
func TestFillFindsAPlaceholderSplitOverRuns(t *testing.T) {
	body := `<w:p><w:r><w:t>For {{cli</w:t></w:r><w:proofErr w:type="spellStart"/><w:r><w:rPr><w:b/></w:rPr><w:t>ent.na</w:t></w:r><w:r><w:t>me}} only</w:t></w:r></w:p>` + block

	got, err := wordtemplate.Fill(template(t, body, nil), offer)

	require.NoError(t, err)
	assert.Equal(t, "For Port & Sons <Ltd> only", texts(t, got, "word/document.xml")[0])
}

func TestFillReachesATextBox(t *testing.T) {
	body := `<w:p><w:r><w:pict><w:txbxContent>` + para("{{document.title}}") + `</w:txbxContent></w:pict></w:r><w:r><w:t>{{tender.reference}}</w:t></w:r></w:p>` + block

	got, err := wordtemplate.Fill(template(t, body, nil), offer)

	require.NoError(t, err)
	xmlOut := part(t, got, "word/document.xml")
	assert.Contains(t, xmlOut, ">Technical offer<")
	assert.Contains(t, xmlOut, ">T-114<")
}

func TestFillSetsTheDirectionOfEachParagraph(t *testing.T) {
	arabic := "نطاق العمل"
	doc := wordtemplate.Document{Values: map[string]string{wordtemplate.DocumentTitle: arabic, wordtemplate.ClientName: ""},
		Sections: []wordtemplate.Section{{Title: arabic, Text: arabic + "\nScope\n123"}}}
	body := para("{{document.title}}") + `<w:p><w:pPr/><w:r><w:t>{{document.title}}</w:t></w:r></w:p>` +
		`<w:p><w:r><w:t>{{#sections}}</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:pStyle w:val="H"/><w:bidi/><w:jc w:val="left"/></w:pPr><w:r><w:t>{{section.text}}</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:pStyle w:val="H"/><w:jc w:val="left"/></w:pPr><w:r><w:t>{{section.title}}</w:t></w:r></w:p>` +
		`<w:p><w:r><w:t>{{/sections}}</w:t></w:r></w:p>`

	got, err := wordtemplate.Fill(template(t, body, nil), doc)

	require.NoError(t, err)
	out := part(t, got, "word/document.xml")
	texts(t, got, "word/document.xml")
	assert.Contains(t, out, `<w:p><w:pPr><w:bidi/></w:pPr><w:r>`, "a paragraph with no properties gets them")
	assert.Equal(t, 2, strings.Count(out, `<w:p><w:pPr><w:bidi/></w:pPr>`), "an empty properties element is opened")
	assert.Contains(t, out, `<w:pStyle w:val="H"/><w:bidi/><w:jc w:val="left"/></w:pPr><w:r><w:t xml:space="preserve">`+arabic)
	assert.Contains(t, out, `<w:pStyle w:val="H"/><w:bidi w:val="0"/><w:jc w:val="left"/></w:pPr><w:r><w:t xml:space="preserve">Scope`)
	assert.Contains(t, out, `<w:pStyle w:val="H"/><w:bidi/><w:jc w:val="left"/></w:pPr><w:r><w:t xml:space="preserve">123`, "a line with no letters keeps the template's direction")
}

func TestFillShowsADocumentWithNoSections(t *testing.T) {
	got, err := wordtemplate.Fill(template(t, para("{{document.title}}")+block, nil), wordtemplate.Document{Values: offer.Values})

	require.NoError(t, err)
	assert.Equal(t, []string{"Technical offer"}, texts(t, got, "word/document.xml"))
}

func rels(kind, mode string) map[string]string {
	return map[string]string{"word/_rels/document.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="r1" Type="` + relTypes + kind + `" Target="https://example.com/x" ` + mode + `/></Relationships>`}
}

func TestFillAcceptsALinkAReaderClicks(t *testing.T) {
	for _, kind := range []string{"hyperlink", "attachedTemplate"} {
		_, err := wordtemplate.Fill(template(t, block, rels(kind, `TargetMode="External"`)), offer)
		assert.NoError(t, err, kind)
	}
}

func TestFillRefusesATemplateItCannotUse(t *testing.T) {
	types := func(contentType string) map[string]string {
		return map[string]string{"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Override PartName="/word/document.xml" ContentType="` + contentType + `"/></Types>`}
	}
	field := func(code string) string {
		return `<w:p><w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText> ` + code[:3] + `</w:instrText></w:r><w:r><w:instrText>` + code[3:] + `</w:instrText></w:r></w:p>`
	}
	start, end := para("{{#sections}}"), para("{{/sections}}")
	cases := []struct {
		name   string
		file   []byte
		reason string
	}{
		{"no zip file", []byte("%PDF-1.7"), "not a Word document"},
		{"a file over the limit", make([]byte, wordtemplate.MaxBytes+1), "10 MiB"},
		{"another kind of package", template(t, block, types("application/vnd.ms-excel")), "not a Word document"},
		{"a document with macros", template(t, block, types("application/vnd.ms-word.document.macroEnabled.main+xml")), "macro"},
		{"a macro part", template(t, block, map[string]string{"word/vbaProject.bin": "x"}), "macro"},
		{"a picture loaded from elsewhere", template(t, block, rels("image", `TargetMode="External"`)), "outside the file"},
		{"an embedded object", template(t, block, rels("oleObject", "")), "embedded object"},
		{"an embedded document", template(t, block, rels("aFChunk", "")), "embedded object"},
		{"a field that reads a file", template(t, field(`INCLUDETEXT "/etc/passwd"`)+block, nil), "INCLUDETEXT"},
		{"a simple field that reads a file", template(t, `<w:p><w:fldSimple w:instr=" INCLUDEPICTURE x "/></w:p>`+block, nil), "INCLUDEPICTURE"},
		{"a document type declaration", template(t, block, map[string]string{"word/styles.xml": `<!DOCTYPE x><x/>`}), "document type"},
		{"a broken document", template(t, `<w:p>`, nil), "word/document.xml"},
		{"broken relationships", template(t, block, map[string]string{"word/_rels/document.xml.rels": `<R`}), "word/_rels/document.xml.rels"},
		{"broken content types", template(t, block, map[string]string{"[Content_Types].xml": `<T`}), "[Content_Types].xml"},
		{"an unknown placeholder", template(t, para("{{client.phone}}")+block, nil), "client.phone"},
		{"a placeholder that is not closed", template(t, para("{{client.name")+block, nil), "{{client.name"},
		{"a Section placeholder outside the block", template(t, para("{{section.title}}")+block, nil), "section.title"},
		{"a block in a header", template(t, block, map[string]string{"word/header1.xml": `<w:hdr` + ns + `>` + block + `</w:hdr>`}), "#sections"},
		{"no block", template(t, para("{{document.title}}"), nil), "sections"},
		{"two blocks", template(t, block+block, nil), "once"},
		{"a block with no end", template(t, start+para("{{section.text}}"), nil), "sections"},
		{"a block that ends before it starts", template(t, end+para("x")+start, nil), "sections"},
		{"a block marker beside other text", template(t, para("x {{#sections}}")+para("{{section.text}}")+end, nil), "own paragraph"},
		{"a block that starts in a table and ends outside", template(t, `<w:tbl><w:tr><w:tc>`+start+`</w:tc></w:tr></w:tbl>`+para("{{section.text}}")+end, nil), "same"},
		{"a block in a text box", template(t, `<w:p><w:r><w:pict><w:txbxContent>`+block+`</w:txbxContent></w:pict></w:r></w:p>`, nil), "text box"},
		{"a block with no text", template(t, start+para("{{section.title}}")+end, nil), "section.text"},
		{"a Section's text beside other text", template(t, start+para("Text: {{section.text}}")+end, nil), "own paragraph"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := wordtemplate.Fill(tc.file, offer)

			var bad *wordtemplate.InvalidError
			require.ErrorAs(t, err, &bad)
			assert.Contains(t, bad.Reason, tc.reason)
			assert.Contains(t, err.Error(), bad.Reason)
		})
	}
}

func TestFillRefusesAFileThatGrowsWhenItIsOpened(t *testing.T) {
	bomb := template(t, block, map[string]string{"word/media/big.bin": strings.Repeat("0", 101<<20)})
	require.Less(t, len(bomb), wordtemplate.MaxBytes)

	_, err := wordtemplate.Fill(bomb, offer)

	var bad *wordtemplate.InvalidError
	require.ErrorAs(t, err, &bad)
	assert.Contains(t, bad.Reason, "100 MiB")
}

func TestFillRefusesTwoPartsOfOneName(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for range 2 {
		_, err := z.Create("word/document.xml")
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())

	_, err := wordtemplate.Fill(buf.Bytes(), offer)

	assert.ErrorContains(t, err, "twice")
}

func TestUnsupportedNamesTheFirstCharacterADocumentCannotHold(t *testing.T) {
	for text, want := range map[string]rune{
		"a" + string(rune(0x01)) + "b": 0x01, "a" + string(rune(0x202E)): 0x202E, "x" + string(rune(0x2066)): 0x2066, "a" + string(rune(0xFFFE)): 0xFFFE, "bad\xff": 0xFFFD,
	} {
		got, found := wordtemplate.Unsupported(text)
		assert.True(t, found, "%q", text)
		assert.Equal(t, want, got)
	}
	_, found := wordtemplate.Unsupported("Scope\r\n\tنطاق 合同 \U0001F600")
	assert.False(t, found)
}
