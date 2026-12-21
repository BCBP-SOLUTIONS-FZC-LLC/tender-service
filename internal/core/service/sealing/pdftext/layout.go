package pdftext

import (
	"errors"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/bidi"
	"golang.org/x/text/unicode/norm"
)

// Line is one line of a page, with its characters in the order they are printed from left to right.
type Line struct {
	Text        string
	RightToLeft bool
}

// Layout breaks a text into lines no wider than limit, joins its Arabic letters and puts each line in printing order.
// A paragraph whose first letter is Arabic or Hebrew runs from right to left.
func Layout(text string, limit float64, width func(rune) float64) ([]Line, error) {
	text = strings.TrimRight(clean(text), "\n")
	var out []Line
	for paragraph := range strings.SplitSeq(text, "\n") {
		runes := join([]rune(paragraph))
		rtl := startsRightToLeft(runes)
		levels, err := levelsOf(runes, rtl)
		if err != nil {
			return nil, err
		}
		for _, l := range wrap(runes, limit, width) {
			out = append(out, Line{Text: visual(runes[l.start:l.end], levels[l.start:l.end]), RightToLeft: rtl})
		}
	}
	return out, nil
}

// clean composes letters with their accents, so that one glyph shows them, and settles line breaks and tabs.
func clean(text string) string {
	return norm.NFC.String(strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "    ").Replace(text))
}

func classOf(r rune) bidi.Class {
	p, _ := bidi.LookupRune(r)
	return p.Class()
}

func startsRightToLeft(runes []rune) bool {
	for _, r := range runes {
		if c := classOf(r); c == bidi.L || c == bidi.R || c == bidi.AL {
			return c != bidi.L
		}
	}
	return false
}

// levelsOf gives each character its embedding level (Unicode Annex 9). The library reports the runs in reading order
// with a direction only. In a right-to-left paragraph that is enough, since every left-to-right run stands at level 2. In
// a left-to-right paragraph a number beside right-to-left text stands at level 2 and the rest of its run at level 0.
func levelsOf(runes []rune, rtl bool) ([]int, error) {
	levels := make([]int, len(runes))
	if len(runes) == 0 {
		return levels, nil
	}
	var p bidi.Paragraph
	_, setErr := p.SetString(string(runes))
	order, err := p.Order()
	if err := errors.Join(setErr, err); err != nil {
		return nil, err
	}
	for i := range order.NumRuns() {
		run := order.Run(i)
		start, last := run.Pos()
		part := levels[start : last+1]
		switch {
		case run.Direction() == bidi.RightToLeft:
			fill(part, 1)
		case rtl:
			fill(part, 2)
		default:
			text := runes[start : last+1]
			if i > 0 {
				fill(part[:leadingNumber(text)], 2)
			}
			if i < order.NumRuns()-1 {
				fill(part[len(part)-trailingArabicNumber(text):], 2)
			}
		}
	}
	return levels, nil
}

func fill(levels []int, level int) {
	for i := range levels {
		levels[i] = level
	}
}

// leadingNumber is the length of the number a run starts with, its separators included.
func leadingNumber(run []rune) int {
	n := 0
	for i, r := range run {
		c := classOf(r)
		if c == bidi.EN || c == bidi.AN {
			n = i + 1
		} else if c != bidi.ES && c != bidi.CS && c != bidi.ET {
			return n
		}
	}
	return n
}

// trailingArabicNumber is the length of the number in Arabic-Indic digits a run ends with.
func trailingArabicNumber(run []rune) int {
	n := 0
	for i := len(run) - 1; i >= 0; i-- {
		c := classOf(run[i])
		if c == bidi.AN {
			n = len(run) - i
		} else if c != bidi.CS {
			return n
		}
	}
	return n
}

type span struct{ start, end int }

// wrap breaks a paragraph at its spaces, and inside a word only when the word alone is wider than a line.
func wrap(runes []rune, limit float64, width func(rune) float64) []span {
	var out []span
	start, space, used := 0, -1, 0.0
	for i := 0; i < len(runes); i++ {
		if runes[i] == ' ' {
			space = i
		}
		used += width(runes[i])
		if used <= limit || i == start || runes[i] == ' ' {
			continue
		}
		end, next := i, i
		if space > start {
			end, next = space, space+1
		}
		out = append(out, span{start, trimEnd(runes, start, end)})
		start, space, used = next, -1, 0
		i = next - 1
	}
	return append(out, span{start, trimEnd(runes, start, len(runes))})
}

func trimEnd(runes []rune, start, end int) int {
	for end > start && runes[end-1] == ' ' {
		end--
	}
	return end
}

// visual puts one line in printing order: from the highest level down, each stretch at or above the level is reversed
// (Annex 9 rule L2). A bracket in right-to-left text is mirrored, and a mark stays after the letter that carries it.
func visual(line []rune, levels []int) string {
	runes, levels := slices.Clone(line), slices.Clone(levels)
	for i, r := range runes {
		if levels[i]%2 == 1 {
			runes[i] = mirror(r)
		}
	}
	for level := 2; level >= 1; level-- {
		for i := 0; i < len(levels); i++ {
			j := i
			for j < len(levels) && levels[j] >= level {
				j++
			}
			slices.Reverse(runes[i:j])
			slices.Reverse(levels[i:j])
			i = max(i, j-1)
		}
	}
	for i := 0; i < len(runes); i++ {
		j := i
		for levels[i]%2 == 1 && j < len(runes)-1 && levels[j+1]%2 == 1 && unicode.Is(unicode.Mn, runes[j]) {
			j++
		}
		slices.Reverse(runes[i : j+1])
		i = j
	}
	return strings.Map(func(r rune) rune {
		if r == leftToRightMark || r == rightToLeftMark {
			return -1
		}
		return r
	}, string(runes))
}

var mirrored = map[rune]rune{'«': '»', '»': '«', '‹': '›', '›': '‹', '<': '>', '>': '<', '≤': '≥', '≥': '≤'}

func mirror(r rune) rune {
	if m, ok := mirrored[r]; ok {
		return m
	}
	return []rune(bidi.ReverseString(string(r)))[0]
}
