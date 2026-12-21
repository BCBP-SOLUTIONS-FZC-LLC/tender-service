package authoring

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

const registerPage = 100

// RegisterExport names one counterparty's copy of the Register: the client's when it names no Package, else the
// Package's, for one vendor or for every vendor. Round narrows it to one round.
type RegisterExport struct {
	PackageID *uuid.UUID
	VendorID  *uuid.UUID
	Round     *int
}

type RegisterFile struct {
	Name string
	Body []byte
}

// counterpartySees leaves out drafts, confidential items and the items of every other counterparty. A Package item that
// names no vendor was addressed to all of them.
func (x RegisterExport) counterpartySees(c authoring.Clarification) bool {
	if c.State == authoring.ClarificationDrafted || c.Confidential || !sameID(c.PackageID, x.PackageID) {
		return false
	}
	return c.VendorID == nil || sameID(c.VendorID, x.VendorID)
}

func (x RegisterExport) fileName() string {
	if x.Round == nil {
		return "clarification-register.xlsx"
	}
	return "clarification-register-round-" + strconv.Itoa(*x.Round) + ".xlsx"
}

// ExportRegister writes one counterparty's copy of the Register as a spreadsheet (§7.3.33).
func (a *Authoring) ExportRegister(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in RegisterExport) (RegisterFile, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return RegisterFile{}, err
	}
	if err := a.counterparty(ctx, id.TenantID, tenderID, in.PackageID, in.VendorID); err != nil {
		return RegisterFile{}, err
	}
	items, err := a.counterpartyItems(ctx, id.TenantID, tenderID, in)
	if err != nil {
		return RegisterFile{}, err
	}
	names, err := a.raisers(ctx, id.TenantID, items)
	if err != nil {
		return RegisterFile{}, err
	}
	rows := [][]string{{"No.", "Reference", "Round", "Raised by", "Question", "Date issued (UTC)", "Answer", "Date answered (UTC)", "Status"}}
	for first := 0; first < len(items); first += registerPage {
		var page []authoring.Clarification
		var numbers []int
		for i, c := range items[first:min(first+registerPage, len(items))] {
			if in.Round == nil || c.Round == *in.Round {
				page, numbers = append(page, c), append(numbers, first+i+1)
			}
		}
		views, err := a.clarificationViews(ctx, id.TenantID, page)
		if err != nil {
			return RegisterFile{}, err
		}
		for i, v := range views {
			rows = append(rows, registerRow(numbers[i], v, names))
		}
	}
	body, err := workbook("Clarifications", []int{6, 18, 8, 22, 60, 18, 60, 18, 14}, rows)
	return RegisterFile{Name: in.fileName(), Body: body}, err
}

// counterpartyItems lists every item the counterparty may see in the order they were issued, so an item keeps its
// number in a copy of one round.
func (a *Authoring) counterpartyItems(ctx context.Context, tenantID, tenderID uuid.UUID, in RegisterExport) ([]authoring.Clarification, error) {
	var out []authoring.Clarification
	f := portauth.ClarificationFilter{PackageID: in.PackageID, HideConfidential: true, Limit: registerPage}
	for {
		rows, err := a.d.Store.Clarifications(ctx, tenantID, tenderID, f)
		if err != nil {
			return nil, err
		}
		for _, c := range rows {
			if in.counterpartySees(c) {
				out = append(out, c)
			}
		}
		if len(rows) < f.Limit {
			break
		}
		f.After = rows[len(rows)-1].ID
	}
	slices.SortFunc(out, func(x, y authoring.Clarification) int {
		if c := issuedAt(x).Compare(issuedAt(y)); c != 0 {
			return c
		}
		return bytes.Compare(x.ID[:], y.ID[:])
	})
	return out, nil
}

func issuedAt(c authoring.Clarification) time.Time {
	if c.IssuedAt == nil {
		return time.Time{}
	}
	return *c.IssuedAt
}

// raisers are the department names. A copy for a counterparty never shows an identifier, so a failed read refuses the
// export.
func (a *Authoring) raisers(ctx context.Context, tenantID uuid.UUID, items []authoring.Clarification) (map[uuid.UUID]string, error) {
	if !slices.ContainsFunc(items, func(c authoring.Clarification) bool { return c.RaisedByDepartmentID != nil }) {
		return nil, nil
	}
	names := a.d.Directory.Names(ctx, tenantID)
	if len(names) == 0 {
		return nil, errcode.New(errcode.DepartmentsUnavailable, "")
	}
	return names, nil
}

func registerRow(number int, v ClarificationView, names map[uuid.UUID]string) []string {
	raisedBy := "Client"
	switch {
	case v.RaisedByDepartmentID != nil:
		raisedBy = names[*v.RaisedByDepartmentID]
	case v.PackageID != nil:
		raisedBy = "Vendor"
	}
	var status string
	switch v.State {
	case authoring.ClarificationDrafted, authoring.ClarificationIssued:
		status = "Open"
	case authoring.ClarificationResponded:
		status = "Answered"
	case authoring.ClarificationAccepted:
		status = "Closed"
	case authoring.ClarificationFollowedUp:
		status = "Followed up"
	}
	return []string{
		strconv.Itoa(number), orEmpty(v.Reference), strconv.Itoa(v.Round), raisedBy, v.Question, sheetTime(v.IssuedAt),
		orEmpty(v.Response), sheetTime(v.RespondedAt), status,
	}
}

func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func sheetTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04")
}

const (
	sheetNS = `xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"`
	relsNS  = `xmlns="http://schemas.openxmlformats.org/package/2006/relationships"`
	relType = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	mime    = "application/vnd.openxmlformats-officedocument.spreadsheetml."
)

// workbook writes one sheet with a frozen heading row. Every cell is an inline string, so a text that starts with "="
// stays a text and is never a formula.
func workbook(sheet string, widths []int, rows [][]string) ([]byte, error) {
	var cols, data strings.Builder
	for i, w := range widths {
		n := strconv.Itoa(i + 1)
		cols.WriteString(`<col min="` + n + `" max="` + n + `" width="` + strconv.Itoa(w) + `" customWidth="1"/>`)
	}
	for r, row := range rows {
		style := "1"
		if r == 0 {
			style = "2"
		}
		data.WriteString(`<row r="` + strconv.Itoa(r+1) + `">`)
		for _, cell := range row {
			data.WriteString(`<c s="` + style + `" t="inlineStr"><is><t xml:space="preserve">` + escaped(cell) + `</t></is></c>`)
		}
		data.WriteString(`</row>`)
	}
	parts := []struct{ name, body string }{
		{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="` + mime + `sheet.main+xml"/>` +
			`<Override PartName="/xl/styles.xml" ContentType="` + mime + `styles+xml"/>` +
			`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="` + mime + `worksheet+xml"/></Types>`},
		{"_rels/.rels", `<Relationships ` + relsNS + `><Relationship Id="rId1" Type="` + relType + `/officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", `<workbook ` + sheetNS + ` xmlns:r="` + relType + `"><sheets><sheet name="` + escaped(sheet) + `" sheetId="1" r:id="rId1"/></sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<Relationships ` + relsNS + `><Relationship Id="rId1" Type="` + relType + `/worksheet" Target="worksheets/sheet1.xml"/>` +
			`<Relationship Id="rId2" Type="` + relType + `/styles" Target="styles.xml"/></Relationships>`},
		{"xl/styles.xml", `<styleSheet ` + sheetNS + `><fonts count="2"><font><sz val="11"/><name val="Calibri"/></font><font><b/><sz val="11"/><name val="Calibri"/></font></fonts>` +
			`<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
			`<borders count="1"><border/></borders><cellStyleXfs count="1"><xf/></cellStyleXfs><cellXfs count="3"><xf/>` +
			`<xf applyAlignment="1"><alignment vertical="top" wrapText="1"/></xf>` +
			`<xf fontId="1" applyFont="1" applyAlignment="1"><alignment vertical="top" wrapText="1"/></xf></cellXfs></styleSheet>`},
		{"xl/worksheets/sheet1.xml", `<worksheet ` + sheetNS + `><sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>` +
			`<cols>` + cols.String() + `</cols><sheetData>` + data.String() + `</sheetData></worksheet>`},
	}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for _, p := range parts {
		w, err := z.Create(p.name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(xml.Header + p.body)); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func escaped(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
