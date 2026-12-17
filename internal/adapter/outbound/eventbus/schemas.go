// Package eventbus frames the events the worker publishes in the schema registry wire format (LLD §6.1, §17.1.3 rule 6).
package eventbus

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"unicode/utf8"
)

//go:embed schemas/*.json
var schemaFiles embed.FS

var (
	lowerUpper   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	acronymStart = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
)

// Definitions returns, for each event type, the schema definition the registry holds for it (§17.1.4 rule 1). The
// definition is the file in the form schema-gov register uploads it, so the version lookup matches by content whether
// or not the registry normalises JSON.
func Definitions(types []string) (map[string]string, error) {
	return definitionsFrom(schemaFiles, types)
}

func definitionsFrom(files fs.FS, types []string) (map[string]string, error) {
	out := make(map[string]string, len(types))
	for _, t := range types {
		name := "schemas/" + SchemaStem(t) + ".json"
		raw, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, fmt.Errorf("schema of event type %q: %w", t, err)
		}
		definition, err := compactAsSchemaGov(raw)
		if err != nil {
			return nil, fmt.Errorf("schema of event type %q (%s): %w", t, name, err)
		}
		out[t] = definition
	}
	return out, nil
}

// SchemaStem is the file stem of an event type's schema, as schema-gov extract names it: the type in snake case.
func SchemaStem(eventType string) string {
	s := lowerUpper.ReplaceAllString(eventType, "${1}_${2}")
	s = acronymStart.ReplaceAllString(s, "${1}_${2}")
	return strings.ToLower(s)
}

// compactAsSchemaGov writes JSON the way Python's json.dumps(value, separators=(",", ":")) does: no whitespace, key
// order kept, strings re-escaped with every non-ASCII character as a lowercase \uXXXX escape.
func compactAsSchemaGov(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out strings.Builder
	if err := writeValue(dec, &out); err != nil {
		return "", err
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", fmt.Errorf("data after the top-level value")
	}
	return out.String(), nil
}

func writeValue(dec *json.Decoder, out *strings.Builder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		return writeContainer(dec, out, t)
	case string:
		writeString(out, t)
	case json.Number:
		out.WriteString(t.String())
	case bool:
		fmt.Fprint(out, t)
	case nil:
		out.WriteString("null")
	}
	return nil
}

func writeContainer(dec *json.Decoder, out *strings.Builder, open json.Delim) error {
	closing := byte(']')
	if open == '{' {
		closing = '}'
	}
	out.WriteByte(byte(open))
	for first := true; dec.More(); first = false {
		if !first {
			out.WriteByte(',')
		}
		if open == '{' {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			writeString(out, key.(string))
			out.WriteByte(':')
		}
		if err := writeValue(dec, out); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	out.WriteByte(closing)
	return nil
}

func writeString(out *strings.Builder, s string) {
	out.WriteByte('"')
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		switch {
		case r == '"':
			out.WriteString(`\"`)
		case r == '\\':
			out.WriteString(`\\`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\b':
			out.WriteString(`\b`)
		case r == '\f':
			out.WriteString(`\f`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(out, `\u%04x`, r)
		case r < utf8.RuneSelf:
			out.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(out, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			fmt.Fprintf(out, `\u%04x`, r)
		}
	}
	out.WriteByte('"')
}
