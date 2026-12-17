// Package wordtemplate fills a company's Word template with a Deliverable (LLD §2.9.5, §7.4.10).
package wordtemplate

import (
	"fmt"
	"unicode/utf8"
)

// The placeholders of a template. A template writes each one in double braces.
const (
	DocumentTitle   = "document.title"
	DocumentVersion = "document.version"
	DocumentDate    = "document.date"
	TenderTitle     = "tender.title"
	TenderReference = "tender.reference"
	ClientName      = "client.name"

	sectionTitle = "section.title"
	sectionText  = "section.text"
	blockStart   = "#sections"
	blockEnd     = "/sections"
)

// MaxBytes is the largest template file.
const MaxBytes = 10 << 20

type Section struct {
	Title string
	Text  string
}

// Document is what a template shows: a value per placeholder of the whole document, and the Sections in order.
type Document struct {
	Values   map[string]string
	Sections []Section
}

// InvalidError is a template that cannot be used, with the reason an administrator can act on.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "rendering template: " + e.Reason }

func invalid(format string, args ...any) error {
	return &InvalidError{Reason: fmt.Sprintf(format, args...)}
}

// Fill answers the Word file with every placeholder replaced and the Section block repeated once per Section. A template
// that could run code, read another file or show less than the whole document is an InvalidError.
func Fill(template []byte, doc Document) ([]byte, error) {
	p, err := open(template)
	if err != nil {
		return nil, err
	}
	for _, name := range p.stories {
		filled, err := fillStory(p.content[name], doc, name == p.body)
		if err != nil {
			return nil, err
		}
		p.content[name] = filled
	}
	return p.save()
}

// Unsupported is the first character of the text that a Word document cannot hold or that would hide the reading order
// from the approver: a control character, a direction override or a code point that is not a character.
func Unsupported(text string) (rune, bool) {
	for _, r := range text {
		switch {
		case r == '\t', r == '\n', r == '\r':
		case r < 0x20, r >= 0x7F && r < 0xA0, r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069,
			r&0xFFFE == 0xFFFE, r == utf8.RuneError:
			return r, true
		}
	}
	return 0, false
}
