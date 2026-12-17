// Package pdftext writes plain PDF pages whose text mixes Latin and Arabic script (LLD §7.4.10 step 5).
package pdftext

import (
	"bytes"
	_ "embed"
	"strings"
	"unicode"

	"github.com/go-pdf/fpdf"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/text/unicode/bidi"
)

//go:embed fonts/DejaVuSansCondensed.ttf
var regularFont []byte

//go:embed fonts/DejaVuSansCondensed-Bold.ttf
var boldFont []byte

const (
	family = "DejaVu"
	margin = 20
)

var faces = []*sfnt.Font{mustParse(regularFont), mustParse(boldFont)}

func mustParse(font []byte) *sfnt.Font {
	f, err := sfnt.Parse(font)
	if err != nil {
		panic(err)
	}
	return f
}

// Document is an A4 page set that fills from the top.
type Document struct{ pdf *fpdf.Fpdf }

func New() *Document {
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.AddUTF8FontFromBytes(family, "", regularFont)
	pdf.AddUTF8FontFromBytes(family, "B", boldFont)
	pdf.SetMargins(margin, margin, margin)
	pdf.AddPage()
	return &Document{pdf: pdf}
}

// Style is the look of one block of text: size in points, line height in millimetres.
type Style struct {
	Bold   bool
	Size   float64
	Height float64
}

// Write lays a text out below what the page already holds. A character the font cannot show prints as U+FFFD.
func (d *Document) Write(text string, style Style) {
	text = strings.Map(func(r rune) rune {
		if shows(r) {
			return r
		}
		return unicode.ReplacementChar
	}, clean(text))
	weight := ""
	if style.Bold {
		weight = "B"
	}
	d.pdf.SetFont(family, weight, style.Size)
	page, _ := d.pdf.GetPageSize()
	lines, err := Layout(text, page-2*margin-2*d.pdf.GetCellMargin(), func(r rune) float64 { return d.pdf.GetStringWidth(string(r)) })
	if err != nil {
		d.pdf.SetError(err)
		return
	}
	for _, l := range lines {
		align := "L"
		if l.RightToLeft {
			align = "R"
		}
		d.pdf.CellFormat(0, style.Height, l.Text, "", 1, align, false, 0, "")
	}
}

func (d *Document) Space(height float64) { d.pdf.Ln(height) }

func (d *Document) Attach(name, description string, content []byte) {
	d.pdf.SetAttachments([]fpdf.Attachment{{Content: content, Filename: name, Description: description}})
}

func (d *Document) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	if err := d.pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Unsupported finds the first character of a text that a page cannot show.
func Unsupported(text string) (r rune, found bool) {
	for _, r := range clean(text) {
		if !shows(r) {
			return r, true
		}
	}
	return 0, false
}

func shows(r rune) bool {
	if r == '\n' || zeroWidth(r) {
		return true
	}
	if !printable(r) {
		return false
	}
	for _, f := range faces {
		if g, err := f.GlyphIndex(nil, r); err != nil || g == 0 {
			return false
		}
	}
	return true
}

func zeroWidth(r rune) bool {
	return strings.ContainsRune(string([]rune{zeroWidthNoJoin, zeroWidthJoin, leftToRightMark, rightToLeftMark}), r)
}

// printable refuses what the font may hold but the layout cannot set: control and direction-override characters, a
// character outside the basic plane, and a letter of a joined script with no joined forms here.
func printable(r rune) bool {
	if r > 0xFFFF || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
		return false
	}
	c := classOf(r)
	if c == bidi.AL {
		_, joined := arabicForms[r]
		return joined || r == 'ء' || r >= 0xFB50 || !unicode.IsLetter(r)
	}
	return c != bidi.R || unicode.Is(unicode.Hebrew, r)
}
