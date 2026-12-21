package wordtemplate

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/unicode/bidi"
)

var (
	placeholder = regexp.MustCompile(`\{\{\s*([#/]?[a-z_.]+)\s*\}\}`)
	// fetching are the field codes that read another file or start another program.
	fetching = regexp.MustCompile(`(?im)^\s*(INCLUDETEXT|INCLUDEPICTURE|INCLUDE|IMPORT|LINK|DDEAUTO|DDE|DATABASE)\b`)
	// beforeBidi are the paragraph properties the format places before the direction.
	beforeBidi = []string{
		"pStyle", "keepNext", "keepLines", "pageBreakBefore", "framePr", "widowControl", "numPr", "suppressLineNumbers", "pBdr",
		"shd", "tabs", "suppressAutoHyphens", "kinsoku", "wordWrap", "overflowPunct", "topLinePunct", "autoSpaceDE", "autoSpaceDN",
	}
)

type span struct{ start, end int }

// run is one text element of a paragraph.
type run struct {
	span
	text string
}

type paragraph struct {
	span
	open   int // the end of the start tag
	parent int // the element that holds the paragraph
	nests  bool
	runs   []run
	// props is the properties element, with its start tag's end and the place the direction goes to.
	props     *span
	propsOpen int
	direction int
	bidi      *span
}

func (p *paragraph) text() string {
	var b strings.Builder
	for _, r := range p.runs {
		b.WriteString(r.text)
	}
	return b.String()
}

type element struct {
	id    int
	name  string
	start int
	open  int
	para  *paragraph
}

// scan reads the paragraphs of a part with their byte places, so that everything a template holds besides its
// placeholders stays as it is.
func scan(raw []byte) ([]*paragraph, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var (
		out   []*paragraph
		stack []element
		text  strings.Builder
		ids   int
	)
	for {
		start := int(dec.InputOffset())
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		end := int(dec.InputOffset())
		switch t := tok.(type) {
		case xml.StartElement:
			ids++
			e := element{id: ids, name: t.Name.Local, start: start, open: end}
			var up element
			if len(stack) > 0 {
				up = stack[len(stack)-1]
				e.para = up.para
			}
			switch e.name {
			case "p":
				if e.para != nil {
					e.para.nests = true
				}
				e.para = &paragraph{span: span{start: start}, open: end, parent: up.id}
				out = append(out, e.para)
			case "t":
				text.Reset()
			}
			stack = append(stack, e)
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			e := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			up := ""
			if len(stack) > 0 {
				up = stack[len(stack)-1].name
			}
			if e.para != nil {
				e.para.close(e, up, end, text.String())
			}
		}
	}
}

func (p *paragraph) close(e element, up string, end int, text string) {
	switch {
	case e.name == "p":
		p.end = end
	case e.name == "t":
		p.runs = append(p.runs, run{span: span{e.start, end}, text: text})
	case e.name == "pPr" && up == "p":
		p.props, p.propsOpen = &span{e.start, end}, e.open
		p.direction = max(p.direction, e.open)
	case up == "pPr" && e.name == "bidi":
		p.bidi = &span{e.start, end}
	case up == "pPr" && slices.Contains(beforeBidi, e.name):
		p.direction = end
	}
}

// checkFields refuses a field that reads another file. A field's code may be split over runs, so each begins a line.
func checkFields(name string, raw []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var codes strings.Builder
	inCode := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return invalid("%s is not readable", name)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			inCode = t.Name.Local == "instrText"
			switch t.Name.Local {
			case "fldChar":
				codes.WriteByte('\n')
			case "fldSimple":
				for _, a := range t.Attr {
					if a.Name.Local == "instr" {
						codes.WriteString("\n" + a.Value + "\n")
					}
				}
			}
		case xml.EndElement:
			inCode = false
		case xml.CharData:
			if inCode {
				codes.Write(t)
			}
		}
	}
	if m := fetching.FindStringSubmatch(codes.String()); m != nil {
		return invalid("the file holds a field that reads another file (%s)", strings.ToUpper(m[1]))
	}
	return nil
}

func fillStory(raw []byte, doc Document, body bool) ([]byte, error) {
	paras, err := scan(raw)
	if err != nil {
		return nil, err
	}
	whole := func(name string) (string, bool) {
		v, ok := doc.Values[name]
		return v, ok || slices.Contains([]string{DocumentTitle, DocumentVersion, DocumentDate, TenderTitle, TenderReference, ClientName}, name)
	}
	if !body {
		return fill(raw, 0, len(raw), paras, whole)
	}
	first, last, err := block(paras)
	if err != nil {
		return nil, err
	}
	var before, inside, after []*paragraph
	for _, p := range paras {
		switch {
		case p == first || p == last:
		case p.start >= first.end && p.end <= last.start:
			inside = append(inside, p)
		case p.start < first.start:
			before = append(before, p)
		default:
			after = append(after, p)
		}
	}
	out, err := fill(raw, 0, first.start, before, whole)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(inside, func(p *paragraph) bool { return only(p) == sectionText }) {
		return nil, invalid("the Section block has no {{section.text}} in its own paragraph")
	}
	for i, s := range append([]Section{{}}, doc.Sections...) {
		filled, err := fill(raw, first.end, last.start, inside, func(name string) (string, bool) {
			switch name {
			case sectionTitle:
				return s.Title, true
			case sectionText:
				return s.Text, true
			}
			return whole(name)
		})
		if err != nil {
			return nil, err
		}
		// The first pass only checks the block, so a Deliverable with no Section refuses the same templates.
		if i > 0 {
			out = append(out, filled...)
		}
	}
	rest, err := fill(raw, last.end, len(raw), after, whole)
	return append(out, rest...), err
}

// block finds the two markers of the Section block: each alone in its paragraph, side by side in one element.
func block(paras []*paragraph) (first, last *paragraph, err error) {
	for _, p := range paras {
		for _, m := range placeholder.FindAllStringSubmatch(p.text(), -1) {
			if m[1] != blockStart && m[1] != blockEnd {
				continue
			}
			if only(p) != m[1] || p.nests {
				return nil, nil, invalid("{{%s}} must stand in its own paragraph", m[1])
			}
			mark := &first
			if m[1] == blockEnd {
				mark = &last
			}
			if *mark != nil {
				return nil, nil, invalid("{{%s}} may stand in the document once", m[1])
			}
			*mark = p
		}
	}
	if first == nil || last == nil || last.start < first.start {
		return nil, nil, invalid("the document needs {{#sections}} and, after it, {{/sections}}")
	}
	if first.parent != last.parent {
		return nil, nil, invalid("{{#sections}} and {{/sections}} must stand in the same table cell or text area")
	}
	if slices.ContainsFunc(paras, func(p *paragraph) bool { return p.start < first.start && p.end > last.end }) {
		return nil, nil, invalid("the Section block may not stand in a text box")
	}
	return first, last, nil
}

// only is the placeholder a paragraph holds and nothing else, or "".
func only(p *paragraph) string {
	text := strings.TrimSpace(p.text())
	if m := placeholder.FindStringSubmatch(text); m != nil && m[0] == text {
		return m[1]
	}
	return ""
}

type edit struct {
	span
	with string
}

// fill answers the bytes from start to end with the placeholders of the paragraphs replaced.
func fill(raw []byte, start, end int, paras []*paragraph, value func(string) (string, bool)) ([]byte, error) {
	var edits []edit
	for _, p := range paras {
		more, err := p.edits(raw, value)
		if err != nil {
			return nil, err
		}
		edits = append(edits, more...)
	}
	return apply(raw, start, end, edits), nil
}

func apply(raw []byte, start, end int, edits []edit) []byte {
	slices.SortFunc(edits, func(a, b edit) int { return a.start - b.start })
	out := make([]byte, 0, end-start)
	for _, e := range edits {
		out = append(append(out, raw[start:e.start]...), e.with...)
		start = e.end
	}
	return append(out, raw[start:end]...)
}

func (p *paragraph) edits(raw []byte, value func(string) (string, bool)) ([]edit, error) {
	text := p.text()
	found := placeholder.FindAllStringSubmatchIndex(text, -1)
	if rest := placeholder.ReplaceAllString(text, ""); strings.Contains(rest, "{{") || strings.Contains(rest, "}}") {
		return nil, invalid("the placeholder in %q is not complete", rest)
	}
	values := make([]string, len(found))
	for i, m := range found {
		name := text[m[2]:m[3]]
		v, known := value(name)
		if !known {
			return nil, invalid("{{%s}} is not a placeholder that can stand here", name)
		}
		if name != sectionText {
			v = strings.Join(strings.Fields(v), " ")
		} else if only(p) != sectionText || p.nests {
			return nil, invalid("{{section.text}} must stand in its own paragraph")
		}
		values[i] = v
	}
	if only(p) == sectionText {
		var all strings.Builder
		for line := range strings.SplitSeq(strings.ReplaceAll(values[0], "\r\n", "\n"), "\n") {
			one := append(p.replace(raw, found, []string{line}), p.direct(raw, line)...)
			all.Write(apply(raw, p.start, p.end, one))
		}
		return []edit{{p.span, all.String()}}, nil
	}
	out := p.replace(raw, found, values)
	if only(p) != "" {
		out = append(out, p.direct(raw, values[0])...)
	}
	return out, nil
}

// replace writes each value into the run its placeholder starts in and takes the placeholder out of the others.
func (p *paragraph) replace(raw []byte, found [][]int, values []string) []edit {
	if len(found) == 0 {
		return nil
	}
	var out []edit
	at := 0
	for _, r := range p.runs {
		from, to := at, at+len(r.text)
		var b strings.Builder
		changed := false
		for i, m := range found {
			if m[1] <= from || m[0] >= to {
				continue
			}
			changed = true
			b.WriteString(r.text[at-from : max(m[0], at)-from])
			if m[0] >= from {
				b.WriteString(values[i])
			}
			at = min(m[1], to)
		}
		if changed {
			b.WriteString(r.text[at-from:])
			out = append(out, edit{r.span, textElement(prefix(raw, r.start), b.String())})
		}
		at = to
	}
	return out
}

// direct sets the reading direction of a paragraph by its first letter, as the plain template does. A text with no
// letter keeps the template's direction.
func (p *paragraph) direct(raw []byte, text string) []edit {
	rtl, known := rightToLeft(text)
	if !known {
		return nil
	}
	pre := prefix(raw, p.start)
	mark := "<" + pre + "bidi/>"
	if !rtl {
		mark = "<" + pre + `bidi ` + pre + `val="0"/>`
	}
	switch {
	case p.bidi != nil:
		return []edit{{*p.bidi, mark}}
	case p.props == nil:
		return []edit{{span{p.open, p.open}, "<" + pre + "pPr>" + mark + "</" + pre + "pPr>"}}
	case p.props.end == p.propsOpen:
		return []edit{{*p.props, "<" + pre + "pPr>" + mark + "</" + pre + "pPr>"}}
	}
	return []edit{{span{p.direction, p.direction}, mark}}
}

func rightToLeft(text string) (rtl, known bool) {
	for _, r := range text {
		props, _ := bidi.LookupRune(r)
		switch props.Class() { //nolint:exhaustive // only a strong letter decides
		case bidi.L:
			return false, true
		case bidi.R, bidi.AL:
			return true, true
		}
	}
	return false, false
}

// prefix is the namespace prefix of the element that starts at the byte, with its colon.
func prefix(raw []byte, start int) string {
	name := raw[start+1:]
	name = name[:bytes.IndexAny(name, " \t\r\n/>")]
	return string(name[:bytes.IndexByte(name, ':')+1])
}

func textElement(pre, text string) string {
	open := "<" + pre + `t xml:space="preserve">`
	var b strings.Builder
	b.WriteString(open)
	for i, part := range strings.Split(text, "\t") {
		if i > 0 {
			b.WriteString("</" + pre + "t><" + pre + "tab/>" + open)
		}
		_ = xml.EscapeText(&b, []byte(part))
	}
	b.WriteString("</" + pre + "t>")
	return b.String()
}
