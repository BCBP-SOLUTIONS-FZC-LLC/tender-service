package authoring

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type exportEnv struct {
	svc     *Authoring
	store   *authoringmocks.MockStore
	tenders *lifecyclemocks.MockTenderAccess
	crypto  *mocks.MockEncrypter
	depts   *mocks.MockDepartmentDirectory
	caller  identity.Identity
	tender  uuid.UUID
	dept    uuid.UUID
	issued  time.Time
}

func newExportEnv(t *testing.T) *exportEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &exportEnv{
		store: authoringmocks.NewMockStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), depts: mocks.NewMockDepartmentDirectory(ctrl),
		caller: identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, tender: uuid.New(), dept: uuid.New(),
		issued: time.Date(2026, 5, 4, 9, 30, 0, 0, time.UTC),
	}
	e.svc = New(Deps{Store: e.store, Tenders: e.tenders, Crypto: e.crypto, Directory: e.depts})
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender}, nil).AnyTimes()
	return e
}

// item is an issued question of the company to the client, raised by the department. Later items have later times.
func (e *exportEnv) item(round, order int, question string, change func(*authoring.Clarification)) authoring.Clarification {
	at := e.issued.Add(time.Duration(order) * time.Hour)
	body, _ := json.Marshal(authoring.ClarificationText{Question: question, AcceptanceNote: new("INTERNAL NOTE")})
	c := authoring.Clarification{
		ID: uuid.New(), TenantID: e.caller.TenantID, TenderID: e.tender, RaisedByDepartmentID: &e.dept, Round: round,
		State: authoring.ClarificationIssued, IssuedAt: &at, Protected: string(body),
	}
	if change != nil {
		change(&c)
	}
	return c
}

func (e *exportEnv) holds(rows ...authoring.Clarification) {
	e.store.EXPECT().Clarifications(gomock.Any(), e.caller.TenantID, e.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portauth.ClarificationFilter) ([]authoring.Clarification, error) {
			start := 0
			for i, c := range rows {
				if c.ID == f.After {
					start = i + 1
				}
			}
			return rows[start:min(start+f.Limit, len(rows))], nil
		}).AnyTimes()
}

// decrypts answers each ciphertext as its own plaintext and records how many items one call held.
func (e *exportEnv) decrypts() *[]int {
	sizes := &[]int{}
	e.crypto.EXPECT().Decrypt(gomock.Any(), e.caller.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			*sizes = append(*sizes, len(items))
			out := make([][]byte, len(items))
			for i, it := range items {
				out[i] = []byte(it.Ciphertext)
			}
			return out, nil
		}).AnyTimes()
	return sizes
}

func (e *exportEnv) named() {
	e.depts.EXPECT().Names(gomock.Any(), e.caller.TenantID).Return(map[uuid.UUID]string{e.dept: "Engineering"}).AnyTimes()
}

// sheetRows reads the cells of the workbook's one sheet, and fails on a part that is not well-formed XML.
func sheetRows(t *testing.T, body []byte) [][]string {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	var rows [][]string
	for _, f := range r.File {
		part, err := f.Open()
		require.NoError(t, err)
		raw, err := io.ReadAll(part)
		require.NoError(t, err)
		require.NoError(t, part.Close())
		var sheet struct {
			Rows []struct {
				Cells []struct {
					Text  string `xml:"is>t"`
					Value string `xml:"v"`
				} `xml:"c"`
			} `xml:"sheetData>row"`
		}
		require.NoError(t, xml.Unmarshal(raw, &sheet), f.Name)
		if f.Name != "xl/worksheets/sheet1.xml" {
			continue
		}
		for _, row := range sheet.Rows {
			cells := make([]string, len(row.Cells))
			for i, c := range row.Cells {
				cells[i] = c.Text + c.Value
			}
			rows = append(rows, cells)
		}
	}
	require.NotEmpty(t, rows, "the sheet has a heading row")
	return rows
}

func questions(rows [][]string) []string {
	out := []string{}
	for _, r := range rows[1:] {
		out = append(out, r[4])
	}
	return out
}

func TestExportRegisterWritesTheClientsCopy(t *testing.T) {
	e := newExportEnv(t)
	e.named()
	e.decrypts()
	answered := e.issued.Add(48 * time.Hour)
	body, err := json.Marshal(authoring.ClarificationText{Question: "=1+1 & <b>", Response: new("نعم\nsecond line"), AcceptanceNote: new("INTERNAL NOTE")})
	require.NoError(t, err)
	e.holds(
		e.item(2, 5, "Later", func(c *authoring.Clarification) { c.State = authoring.ClarificationFollowedUp }),
		e.item(1, 1, "", func(c *authoring.Clarification) {
			c.State, c.Reference, c.RespondedAt, c.Protected = authoring.ClarificationAccepted, new("RFI-7"), &answered, string(body)
			c.Impact = new("price")
		}),
		e.item(1, 2, "Bulletin", func(c *authoring.Clarification) { c.FromCounterparty, c.RaisedByDepartmentID = true, nil }),
	)

	got, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, RegisterExport{})

	require.NoError(t, err)
	assert.Equal(t, "clarification-register.xlsx", got.Name)
	rows := sheetRows(t, got.Body)
	assert.Equal(t, []string{"No.", "Reference", "Round", "Raised by", "Question", "Date issued (UTC)", "Answer", "Date answered (UTC)", "Status"}, rows[0])
	require.Len(t, rows, 4)
	assert.Equal(t, []string{"1", "RFI-7", "1", "Engineering", "=1+1 & <b>", "2026-05-04 10:30", "نعم\nsecond line", "2026-05-06 09:30", "Closed"}, rows[1])
	assert.Equal(t, []string{"2", "", "1", "Client", "Bulletin", "2026-05-04 11:30", "", "", "Open"}, rows[2])
	assert.Equal(t, []string{"3", "", "2", "Engineering", "Later", "2026-05-04 14:30", "", "", "Followed up"}, rows[3])
	for _, row := range rows {
		assert.NotContains(t, strings.Join(row, "|"), "INTERNAL NOTE")
	}
}

func TestExportRegisterHoldsOnlyWhatTheCounterpartyMaySee(t *testing.T) {
	pkg, otherPkg, vendor, otherVendor := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	to := func(p, v *uuid.UUID) func(*authoring.Clarification) {
		return func(c *authoring.Clarification) { c.PackageID, c.VendorID = p, v }
	}
	cases := []struct {
		name string
		in   RegisterExport
		file string
		want []string
	}{
		{"the client", RegisterExport{}, "clarification-register.xlsx", []string{"client 1", "client 2"}},
		{"the client, one round", RegisterExport{Round: new(2)}, "clarification-register-round-2.xlsx", []string{"client 2"}},
		{"every vendor of a Package", RegisterExport{PackageID: &pkg}, "clarification-register.xlsx", []string{"all vendors"}},
		{"one vendor of a Package", RegisterExport{PackageID: &pkg, VendorID: &vendor}, "clarification-register.xlsx", []string{"all vendors", "one vendor"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newExportEnv(t)
			e.named()
			e.decrypts()
			e.store.EXPECT().PackageOfTender(gomock.Any(), e.caller.TenantID, e.tender, pkg).Return(true, nil).AnyTimes()
			e.store.EXPECT().VendorExists(gomock.Any(), e.caller.TenantID, vendor).Return(true, nil).AnyTimes()
			e.holds(
				e.item(1, 1, "client 1", nil), e.item(2, 2, "client 2", nil),
				e.item(1, 3, "client draft", func(c *authoring.Clarification) { c.State, c.IssuedAt = authoring.ClarificationDrafted, nil }),
				e.item(1, 4, "client confidential", func(c *authoring.Clarification) { c.Confidential = true }),
				e.item(1, 5, "all vendors", to(&pkg, nil)), e.item(1, 6, "one vendor", to(&pkg, &vendor)),
				e.item(1, 7, "another vendor", to(&pkg, &otherVendor)), e.item(1, 8, "another package", to(&otherPkg, nil)),
			)

			got, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, tc.in)

			require.NoError(t, err)
			assert.Equal(t, tc.file, got.Name)
			assert.Equal(t, tc.want, questions(sheetRows(t, got.Body)))
		})
	}
}

func TestExportRegisterKeepsAnItemsNumberInOneRound(t *testing.T) {
	e := newExportEnv(t)
	e.named()
	e.decrypts()
	e.holds(e.item(1, 1, "first", nil), e.item(2, 2, "second", nil))

	got, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, RegisterExport{Round: new(2)})

	require.NoError(t, err)
	rows := sheetRows(t, got.Body)
	require.Len(t, rows, 2)
	assert.Equal(t, "2", rows[1][0])
}

func TestExportRegisterReadsAndDecryptsALongRegisterInPages(t *testing.T) {
	e := newExportEnv(t)
	e.named()
	sizes := e.decrypts()
	rows := make([]authoring.Clarification, 0, 205)
	for i := range 205 {
		rows = append(rows, e.item(1, i, "q", nil))
	}
	e.holds(rows...)

	got, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, RegisterExport{})

	require.NoError(t, err)
	assert.Len(t, sheetRows(t, got.Body), 206)
	assert.Equal(t, []int{100, 100, 5}, *sizes)
}

func TestExportRegisterWithNoItemsIsTheHeadingRow(t *testing.T) {
	e := newExportEnv(t)
	e.holds()

	got, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, RegisterExport{})

	require.NoError(t, err)
	assert.Len(t, sheetRows(t, got.Body), 1)
}

func TestExportRegisterLeavesADepartmentWithNoNameBlank(t *testing.T) {
	e := newExportEnv(t)
	e.decrypts()
	e.depts.EXPECT().Names(gomock.Any(), e.caller.TenantID).Return(map[uuid.UUID]string{uuid.New(): "Finance"})
	e.holds(e.item(1, 1, "q", nil))

	got, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, RegisterExport{})

	require.NoError(t, err)
	assert.Empty(t, sheetRows(t, got.Body)[1][3], "an identifier means nothing to a client")
}

func TestExportRegisterRefusals(t *testing.T) {
	down := errors.New("down")
	pkg, vendor := uuid.New(), uuid.New()
	cases := []struct {
		name    string
		in      RegisterExport
		arrange func(e *exportEnv)
		code    string
		err     error
	}{
		{"a vendor with no Package", RegisterExport{VendorID: &vendor}, func(*exportEnv) {}, "VALIDATION_FAILED", nil},
		{"a Package of another Tender", RegisterExport{PackageID: &pkg}, func(e *exportEnv) {
			e.store.EXPECT().PackageOfTender(gomock.Any(), gomock.Any(), gomock.Any(), pkg).Return(false, nil)
		}, "VALIDATION_FAILED", nil},
		{"a vendor that does not exist", RegisterExport{PackageID: &pkg, VendorID: &vendor}, func(e *exportEnv) {
			e.store.EXPECT().PackageOfTender(gomock.Any(), gomock.Any(), gomock.Any(), pkg).Return(true, nil)
			e.store.EXPECT().VendorExists(gomock.Any(), e.caller.TenantID, vendor).Return(false, nil)
		}, "VENDOR_NOT_FOUND", nil},
		{"no department names", RegisterExport{}, func(e *exportEnv) {
			e.holds(e.item(1, 1, "q", nil))
			e.depts.EXPECT().Names(gomock.Any(), gomock.Any()).Return(nil)
		}, "DEPARTMENTS_UNAVAILABLE", nil},
		{"a failed read", RegisterExport{}, func(e *exportEnv) {
			e.store.EXPECT().Clarifications(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
		}, "", down},
		{"a failed decryption", RegisterExport{}, func(e *exportEnv) {
			e.holds(e.item(1, 1, "q", nil))
			e.named()
			e.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
		}, "", down},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newExportEnv(t)
			tc.arrange(e)

			_, err := e.svc.ExportRegister(context.Background(), e.caller, e.tender, tc.in)

			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
				return
			}
			assert.Equal(t, tc.code, codeOf(t, err).Name())
		})
	}
}

func TestExportRegisterNeedsStandingOnTheTender(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	denied := errors.New("denied")
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), access.LevelView, false).Return(lifecycle.Tender{}, denied)

	_, err := New(Deps{Tenders: tenders}).ExportRegister(context.Background(), identity.Identity{}, uuid.New(), RegisterExport{})

	assert.ErrorIs(t, err, denied)
}
