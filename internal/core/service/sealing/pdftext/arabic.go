package pdftext

import "unicode"

// The PDF library writes one glyph per code point and joins nothing, so each Arabic letter is replaced by the
// presentation form of its place in the word.

const (
	lam             = 'ل'
	tatweel         = 'ـ'
	zeroWidthNoJoin = rune(0x200C)
	zeroWidthJoin   = rune(0x200D)
	leftToRightMark = rune(0x200E)
	rightToLeftMark = rune(0x200F)
)

// letterForms holds the isolated form of a letter. The final form follows it, then the initial and medial forms of a
// letter that also joins the next one.
type letterForms struct {
	isolated  rune
	joinsNext bool
}

var arabicForms = map[rune]letterForms{
	'آ': {0xFE81, false}, 'أ': {0xFE83, false}, 'ؤ': {0xFE85, false}, 'إ': {0xFE87, false}, 'ئ': {0xFE89, true},
	'ا': {0xFE8D, false}, 'ب': {0xFE8F, true}, 'ة': {0xFE93, false}, 'ت': {0xFE95, true}, 'ث': {0xFE99, true},
	'ج': {0xFE9D, true}, 'ح': {0xFEA1, true}, 'خ': {0xFEA5, true}, 'د': {0xFEA9, false}, 'ذ': {0xFEAB, false},
	'ر': {0xFEAD, false}, 'ز': {0xFEAF, false}, 'س': {0xFEB1, true}, 'ش': {0xFEB5, true}, 'ص': {0xFEB9, true},
	'ض': {0xFEBD, true}, 'ط': {0xFEC1, true}, 'ظ': {0xFEC5, true}, 'ع': {0xFEC9, true}, 'غ': {0xFECD, true},
	'ف': {0xFED1, true}, 'ق': {0xFED5, true}, 'ك': {0xFED9, true}, 'ل': {0xFEDD, true}, 'م': {0xFEE1, true},
	'ن': {0xFEE5, true}, 'ه': {0xFEE9, true}, 'و': {0xFEED, false}, 'ى': {0xFEEF, false}, 'ي': {0xFEF1, true},
	// Persian and Urdu letters, for the names that carry them. The font lacks the Urdu heh goal and yeh barree.
	'ٹ': {0xFB66, true}, 'پ': {0xFB56, true}, 'چ': {0xFB7A, true}, 'ڈ': {0xFB88, false}, 'ڑ': {0xFB8C, false},
	'ژ': {0xFB8A, false}, 'ک': {0xFB8E, true}, 'گ': {0xFB92, true}, 'ں': {0xFB9E, false}, 'ھ': {0xFBAA, true},
	'ی': {0xFBFC, true},
}

// lamAlef holds the isolated form of the ligature a lam makes with each alef. The final form follows it.
var lamAlef = map[rune]rune{'آ': 0xFEF5, 'أ': 0xFEF7, 'إ': 0xFEF9, 'ا': 0xFEFB}

func joinsNext(r rune) bool {
	return r == tatweel || r == zeroWidthJoin || arabicForms[r].joinsNext
}

func joinsPrevious(r rune) bool {
	_, letter := arabicForms[r]
	return letter || r == tatweel || r == zeroWidthJoin
}

// join replaces the Arabic letters of a text in reading order by their joined forms, and drops the zero-width joiners
// once they have had their effect.
func join(in []rune) []rune {
	out := make([]rune, 0, len(in))
	var previous rune
	for i := 0; i < len(in); i++ {
		r := in[i]
		if unicode.Is(unicode.Mn, r) {
			out = append(out, r)
			continue
		}
		next := nextLetter(in, i)
		fromPrevious := joinsNext(previous) && joinsPrevious(r)
		forms, letter := arabicForms[r]
		switch {
		case r == zeroWidthNoJoin || r == zeroWidthJoin:
		case r == lam && next < len(in) && lamAlef[in[next]] != 0:
			ligature := lamAlef[in[next]]
			if fromPrevious {
				ligature++
			}
			out = append(append(out, ligature), in[i+1:next]...)
			previous, i = in[next], next
			continue
		case letter:
			form := forms.isolated
			if fromPrevious {
				form++
			}
			if forms.joinsNext && next < len(in) && joinsPrevious(in[next]) {
				form += 2
			}
			out = append(out, form)
		default:
			out = append(out, r)
		}
		previous = r
	}
	return out
}

// nextLetter is the place of the next character that is not a mark on the one at i.
func nextLetter(in []rune, i int) int {
	i++
	for i < len(in) && unicode.Is(unicode.Mn, in[i]) {
		i++
	}
	return i
}
