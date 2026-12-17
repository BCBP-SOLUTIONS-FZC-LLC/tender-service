package pdftext_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/pdftext"
)

// Hebrew letters have one form each, so the order is easy to read in these cases.
func TestLinesPrintInMixedDirection(t *testing.T) {
	cases := []struct{ name, text, want string }{
		{"English only", "Scope (phase 1)", "Scope (phase 1)"},
		{"a name inside an English sentence", "to אבג by May", "to גבא by May"},
		{"two right-to-left words keep their reading order", "to אב גד now", "to דג בא now"},
		{"a number between right-to-left words", "to אב 12 גד now", "to דג 12 בא now"},
		{"a number after a right-to-left word", "to אב 1,250 now", "to 1,250 בא now"},
		{"a number and a unit after it", "to אב 12 km", "to 12 בא km"},
		{"an English word in right-to-left text", "אב PDF גד", "דג PDF בא"},
		{"an amount in right-to-left text", "אב 1,250.50 גד", "דג 1,250.50 בא"},
		{"brackets in right-to-left text", "אב (גד)", "(דג) בא"},
		{"quotation marks in right-to-left text", "«אב»", "«בא»"},
		{"Arabic-Indic digits before a right-to-left word", "to ٣٤ אב", "to בא ٣٤"},
		{"Arabic-Indic digits between right-to-left words", "to אב ٣٤ גד", "to דג ٣٤ בא"},
		{"a number that follows Arabic keeps its parts in reading order", "ref ء 12-34", "ref 34-12 ء"},
		{"direction marks are followed and not printed", "אב" + string(rune(0x200F)) + " 5" + string(rune(0x200E)), "5 בא"},
		{"numbers only", "12 / 30", "12 / 30"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, printed(t, tc.text))
		})
	}
}

func TestLinesWrapInReadingOrder(t *testing.T) {
	cases := []struct {
		name, text string
		limit      float64
		want       []pdftext.Line
	}{
		{"at a space", "one two three", 8, []pdftext.Line{{Text: "one two"}, {Text: "three"}}},
		{"the first line of right-to-left text holds its first words", "אב גד הו", 5, []pdftext.Line{{Text: "דג בא", RightToLeft: true}, {Text: "וה", RightToLeft: true}}},
		{"inside a word wider than a line", "abcdefgh ij", 3, []pdftext.Line{{Text: "abc"}, {Text: "def"}, {Text: "gh"}, {Text: "ij"}}},
		{"a space that ends a full line is dropped", "abc def", 3, []pdftext.Line{{Text: "abc"}, {Text: "def"}}},
		{"spaces at the end of a line are dropped", "ab  cde  ", 5, []pdftext.Line{{Text: "ab"}, {Text: "cde"}}},
		{"a character wider than a line still prints", "ab", 0.5, []pdftext.Line{{Text: "a"}, {Text: "b"}}},
		{"line breaks and blank lines stay", "a\r\n\r\nb\rc\n\n", 9, []pdftext.Line{{Text: "a"}, {}, {Text: "b"}, {Text: "c"}}},
		{"a tab becomes spaces", "a\tb", 9, []pdftext.Line{{Text: "a    b"}}},
		{"each paragraph has its own direction", "ab\nאב", 9, []pdftext.Line{{Text: "ab"}, {Text: "בא", RightToLeft: true}}},
		{"empty text is one empty line", "", 9, []pdftext.Line{{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pdftext.Layout(tc.text, tc.limit, one)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
