package companyrecords

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

func serve(t *testing.T, status int, body string, seen *[]*http.Request) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(peer.New("company_records", srv.URL, nil), 5*time.Second)
}

func TestRecordsPageReadsEveryType(t *testing.T) {
	var seen []*http.Request
	tenant := uuid.New()
	c := serve(t, http.StatusOK, `{"restore_epoch":4,"next_cursor":"p2","items":[
		{"type":"CompanyClientChanged","client_id":"0197a3c2-0000-7000-8000-000000000001","record_version":1,"restore_epoch":4,"name":"A","kind":"owner"},
		{"type":"CompanyVendorChanged","vendor_id":"0197a3c2-0000-7000-8000-000000000002","record_version":3,"restore_epoch":4,"name":"B",
		 "client_approvals":{},"prequalification_document_ids":[]},
		{"type":"CompanyLibraryItemVersioned","item_id":"0197a3c2-0000-7000-8000-000000000003","version_id":"0197a3c2-0000-7000-8000-000000000004",
		 "version_no":1,"restore_epoch":4,"kind":"cv","document_version_ids":[],"retired":false}]}`, &seen)

	page, err := c.RecordsPage(context.Background(), tenant, "p1")

	require.NoError(t, err)
	assert.Equal(t, "p2", page.NextCursor)
	require.Len(t, page.Records, 3)
	assert.NotNil(t, page.Records[0].Client)
	assert.Equal(t, int64(3), page.Records[1].Vendor.RecordVersion)
	assert.Equal(t, commercial.LibraryVersionCopy{ID: uuid.MustParse("0197a3c2-0000-7000-8000-000000000004"),
		ItemID: uuid.MustParse("0197a3c2-0000-7000-8000-000000000003"), VersionNo: 1, Kind: "cv", DocumentVersionIDs: []uuid.UUID{}},
		*page.Records[2].Library)
	require.Len(t, seen, 1)
	assert.Equal(t, http.MethodGet, seen[0].Method)
	assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/records", seen[0].URL.Path)
	assert.Equal(t, "p1", seen[0].URL.Query().Get("cursor"))
	assert.Equal(t, "iam-system", seen[0].Header.Get("x-user-id"), "the job calls as the system caller")
}

func TestRecordsPageFirstPageSendsNoCursor(t *testing.T) {
	var seen []*http.Request
	c := serve(t, http.StatusOK, `{"restore_epoch":1,"next_cursor":null,"items":[]}`, &seen)

	page, err := c.RecordsPage(context.Background(), uuid.New(), "")

	require.NoError(t, err)
	assert.Empty(t, page.NextCursor, "a null cursor ends the read")
	assert.Empty(t, page.Records)
	assert.False(t, seen[0].URL.Query().Has("cursor"))
}

func TestRecordsPageFailures(t *testing.T) {
	var seen []*http.Request
	_, err := serve(t, http.StatusServiceUnavailable, `{}`, &seen).RecordsPage(context.Background(), uuid.New(), "")
	assert.Error(t, err)
	assert.Len(t, seen, 1, "the job retries with backoff, so the call makes one attempt")

	_, err = serve(t, http.StatusOK, `{"items":[{"type":"CompanyContactChanged"}]}`, &seen).RecordsPage(context.Background(), uuid.New(), "")
	assert.ErrorIs(t, err, commercial.ErrUnknownCopyType, "an item the copy cannot hold fails the page")

	_, err = serve(t, http.StatusOK, `{"items":["not an object"]}`, &seen).RecordsPage(context.Background(), uuid.New(), "")
	assert.Error(t, err, "an item that is not a JSON object fails the page")
}
