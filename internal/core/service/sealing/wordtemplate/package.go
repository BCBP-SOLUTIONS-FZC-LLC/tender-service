package wordtemplate

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"path"
	"slices"
	"strings"
)

// maxOpened bounds what a template may hold once its parts are decompressed.
const maxOpened = 100 << 20

const (
	typesPart = "[Content_Types].xml"
	wordType  = "application/vnd.openxmlformats-officedocument.wordprocessingml."
)

// file is an opened Word file: its parts in their order, and the ones that hold text to fill.
type file struct {
	names   []string
	content map[string][]byte
	body    string
	stories []string
}

func open(template []byte) (*file, error) {
	if len(template) > MaxBytes {
		return nil, invalid("the file is larger than 10 MiB")
	}
	z, err := zip.NewReader(bytes.NewReader(template), int64(len(template)))
	if err != nil {
		return nil, invalid("the file is not a Word document (.docx)")
	}
	p := &file{content: map[string][]byte{}}
	left := int64(maxOpened)
	for _, f := range z.File {
		if _, twice := p.content[f.Name]; twice {
			return nil, invalid("the part %s is in the file twice", f.Name)
		}
		b, err := read(f, left)
		if err != nil {
			return nil, invalid("the part %s cannot be read", f.Name)
		}
		if left -= int64(len(b)); left < 0 {
			return nil, invalid("the file is larger than 100 MiB once it is opened")
		}
		p.names, p.content[f.Name] = append(p.names, f.Name), b
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	return p, nil
}

func read(f *zip.File, limit int64) ([]byte, error) {
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(io.LimitReader(r, limit+1))
}

func (p *file) check() error {
	var types struct {
		Overrides []struct {
			Part string `xml:"PartName,attr"`
			Type string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if raw, ok := p.content[typesPart]; ok {
		if err := xml.Unmarshal(raw, &types); err != nil {
			return invalid("%s is not readable", typesPart)
		}
	}
	for _, name := range p.names {
		ext := strings.ToLower(path.Ext(name))
		if strings.Contains(strings.ToLower(name), "vbaproject") {
			return invalid("the file holds a macro")
		}
		if (ext == ".xml" || ext == ".rels") && bytes.Contains(p.content[name], []byte("<!DOCTYPE")) {
			return invalid("the part %s holds a document type declaration", name)
		}
		if ext == ".rels" {
			if err := checkRelations(name, p.content[name]); err != nil {
				return err
			}
		}
	}
	for _, o := range types.Overrides {
		name := strings.TrimPrefix(o.Part, "/")
		if strings.Contains(o.Type, "macroEnabled") {
			return invalid("the file is a document with macros")
		}
		kind, word := strings.CutPrefix(o.Type, wordType)
		if _, held := p.content[name]; !word || !held {
			continue
		}
		switch kind {
		case "document.main+xml":
			p.body = name
			p.stories = append(p.stories, name)
		case "header+xml", "footer+xml", "footnotes+xml", "endnotes+xml":
			p.stories = append(p.stories, name)
		}
	}
	if p.body == "" {
		return invalid("the file is not a Word document (.docx)")
	}
	for _, name := range p.stories {
		if err := checkFields(name, p.content[name]); err != nil {
			return err
		}
	}
	return nil
}

// checkRelations refuses a part that the converter would load from elsewhere or open as a program. A hyperlink is only
// followed by a reader, and the attached template is only a name.
func checkRelations(name string, raw []byte) error {
	var rels struct {
		Items []struct {
			Type string `xml:"Type,attr"`
			Mode string `xml:"TargetMode,attr"`
		} `xml:"Relationship"`
	}
	if err := xml.Unmarshal(raw, &rels); err != nil {
		return invalid("%s is not readable", name)
	}
	for _, r := range rels.Items {
		kind := path.Base(r.Type)
		if slices.Contains([]string{"oleObject", "aFChunk", "control", "activeXControlBinary"}, kind) {
			return invalid("the file holds an embedded object (%s)", kind)
		}
		if strings.EqualFold(r.Mode, "External") && kind != "hyperlink" && kind != "attachedTemplate" {
			return invalid("the file loads content from outside the file (%s)", kind)
		}
	}
	return nil
}

func (p *file) save() ([]byte, error) {
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for _, name := range p.names {
		w, err := z.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(p.content[name]); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
