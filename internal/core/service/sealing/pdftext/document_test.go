package pdftext_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/pdftext"
)

func TestDocumentHoldsItsTextAndAttachment(t *testing.T) {
	doc := pdftext.New()
	doc.Write("Offer عرض", pdftext.Style{Bold: true, Size: 16, Height: 8})
	doc.Space(4)
	doc.Write("عقد البناء رقم 12", pdftext.Style{Size: 11, Height: 5})
	doc.Attach("عقد.docx", "Native file", []byte("content"))

	pdf, err := doc.Bytes()
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(pdf, []byte("%PDF-")))
	assert.Contains(t, string(pdf), "/EmbeddedFile")
}

// Every letter the layout joins must have all its forms in both fonts, or a signed page would miss a letter.
func TestBothFontsHoldEveryJoinedForm(t *testing.T) {
	for _, letter := range "آأؤإئابةتثجحخدذرزسشصضطظعغفقكلمنهوىيٹپچڈڑژکگںھی" {
		for _, text := range []string{string(letter), "ب" + string(letter), string(letter) + "ب", "ب" + string(letter) + "ب", "ل" + string(letter), "بل" + string(letter)} {
			r, missing := pdftext.Unsupported(printed(t, text))
			assert.Falsef(t, missing, "%q prints as U+%04X, which a font lacks", text, r)
		}
	}
}

func TestUnsupportedNamesTheFirstCharacterAPageCannotShow(t *testing.T) {
	cases := []struct {
		name, text string
		want       rune
	}{
		{"Latin with accents and typographic marks", "Façade — ñ ü ß “quoted” … €\r\n\tindented", 0},
		{"a letter with a separate accent", "e" + string(rune(0x301)), 0},
		{"Arabic with marks, digits and punctuation", "عَقْدٌ رقم ٣٤، «نهائي»؟ ماء", 0},
		{"joiners and direction marks", "می" + string(rune(0x200C)) + "خواهم" + string(rune(0x200F)), 0},
		{"Hebrew", "חוזה", 0},
		{"an emoji", "Done \U0001F600 عقد", 0x1F600},
		{"a control character", "line\x0bbreak", 0x0B},
		{"a direction override", "a" + string(rune(0x202E)) + "b", 0x202E},
		{"a line separator", "a" + string(rune(0x2028)) + "b", 0x2028},
		{"a script the font lacks", "合同", 0x5408},
		{"an Arabic letter with no joined forms here", "ڵ", 0x06B5},
		{"a joined script that is not Arabic", "ߒ", 0x07D2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, missing := pdftext.Unsupported(tc.text)
			assert.Equal(t, tc.want != 0, missing)
			assert.Equalf(t, tc.want, got, "got U+%04X", got)
		})
	}
}
