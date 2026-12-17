package pdftext_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing/pdftext"
)

// printed lays one line out with room to spare. The characters come back from left to right.
func printed(t *testing.T, text string) string {
	t.Helper()
	lines, err := pdftext.Layout(text, 1000, one)
	require.NoError(t, err)
	require.Len(t, lines, 1)
	return lines[0].Text
}

func one(rune) float64 { return 1 }

func TestArabicLettersJoin(t *testing.T) {
	cases := []struct{ name, text, want string }{
		{"initial, medial and final forms", "عقد", "ﺪﻘﻋ"},
		{"a letter alone", "ع", "ﻉ"},
		{"a letter that does not join the next", "دار", "ﺭﺍﺩ"},
		{"a word break ends the join", "ب ب", "ﺏ ﺏ"},
		{"lam and alef become one sign", "لا", "ﻻ"},
		{"lam and alef after a joining letter", "سلام", "ﻡﻼﺳ"},
		{"lam and alef with a hamza", "لأ", "ﻷ"},
		{"a vowel mark does not break the join and follows its letter", "بَب", "ﺐﺑَ"},
		{"a mark between lam and alef", "لَا", "ﻻَ"},
		{"a stretched word", "بـب", "ﺐـﺑ"},
		{"a zero-width non-joiner keeps letters apart", "ب" + string(rune(0x200C)) + "ب", "ﺏﺏ"},
		{"a zero-width joiner joins a letter alone", "ب" + string(rune(0x200D)), "ﺑ"},
		{"hamza stands alone", "ماء", "ءﺎﻣ"},
		{"a Persian letter", "پدر", "ﺭﺪﭘ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, printed(t, tc.text))
		})
	}
}
