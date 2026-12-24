package companyrecords

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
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

func TestMatchClients(t *testing.T) {
	var seen []*http.Request
	tenant, client := uuid.New(), uuid.New()

	got, err := serve(t, http.StatusOK, `{"client_ids":["`+client.String()+`"]}`, &seen).WithWriteTimeout(5*time.Second).
		MatchClients(context.Background(), tenant, "buyer@client.example")

	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{client}, got)
	require.Len(t, seen, 1)
	assert.Equal(t, http.MethodPost, seen[0].Method)
	assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/clients:match", seen[0].URL.Path)
	assert.Equal(t, "iam-system", seen[0].Header.Get("x-user-id"))

	seen = nil
	_, err = serve(t, http.StatusServiceUnavailable, `{}`, &seen).WithWriteTimeout(5*time.Second).
		MatchClients(context.Background(), tenant, "buyer@client.example")
	assert.Error(t, err)
	assert.Len(t, seen, 2, "one retry")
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

func promoteServer(t *testing.T, answers []func(w http.ResponseWriter), seen *[]*http.Request, bodies *[]map[string]any) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		*seen, *bodies = append(*seen, r), append(*bodies, body)
		w.Header().Set("Content-Type", "application/json")
		answers[min(len(*seen), len(answers))-1](w)
	}))
	t.Cleanup(srv.Close)
	return New(peer.New("company_records", srv.URL, nil), 5*time.Second).WithWriteTimeout(time.Second)
}

func answer(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func TestPromote(t *testing.T) {
	tenant, source, tender, user, dept := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	item, version := uuid.New(), uuid.New()
	until := "2027-06-30"
	call := portauth.LibraryPromotionCall{Title: "Safety", Text: "We comply.", OwningDepartmentID: dept, ValidUntil: &until,
		SourceContentVersionID: source, SourceTenderID: tender, RequestedByUserID: user}
	created := `{"item_id":"` + item.String() + `","version_id":"` + version.String() + `","version_no":1}`
	want := portauth.LibraryItem{ItemID: item, VersionID: version, VersionNo: 1}

	for _, status := range []int{http.StatusCreated, http.StatusOK} {
		t.Run("an answer of "+http.StatusText(status)+" is the item", func(t *testing.T) {
			var seen []*http.Request
			var bodies []map[string]any
			c := promoteServer(t, []func(http.ResponseWriter){answer(status, created)}, &seen, &bodies)

			got, err := c.Promote(context.Background(), tenant, "promotion-"+source.String(), call)

			require.NoError(t, err)
			assert.Equal(t, want, got)
			require.Len(t, seen, 1)
			assert.Equal(t, http.MethodPost, seen[0].Method)
			assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/library/items", seen[0].URL.Path)
			assert.Equal(t, "promotion-"+source.String(), seen[0].Header.Get("Idempotency-Key"))
			assert.Equal(t, "iam-system", seen[0].Header.Get("x-user-id"))
			assert.Equal(t, tenant.String(), seen[0].Header.Get("x-tenant-id"))
			assert.Equal(t, "approved_answer", bodies[0]["kind"])
			assert.Equal(t, "We comply.", bodies[0]["text"])
			assert.Equal(t, source.String(), bodies[0]["source_content_version_id"])
			assert.Equal(t, until, bodies[0]["valid_until"])
			assert.NotContains(t, bodies[0], "review_by")
		})
	}

	t.Run("a review-by date is sent instead of a validity end", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){answer(http.StatusCreated, created)}, &seen, &bodies)
		review := "2027-01-31"
		reviewCall := call
		reviewCall.ValidUntil, reviewCall.ReviewBy = nil, &review

		_, err := c.Promote(context.Background(), tenant, "k", reviewCall)

		require.NoError(t, err)
		assert.Equal(t, review, bodies[0]["review_by"])
		assert.NotContains(t, bodies[0], "valid_until")
	})

	// The service checks the body first and derives the key from the content version, so a 422 is its own fault (§16.19).
	for _, peerCode := range []string{"IDEMPOTENCY_KEY_REUSED", "VALIDATION_FAILED", "LIBRARY_VALIDITY_REQUIRED"} {
		t.Run("a 422 "+peerCode+" is an internal error and is not retried", func(t *testing.T) {
			var seen []*http.Request
			var bodies []map[string]any
			c := promoteServer(t, []func(http.ResponseWriter){answer(http.StatusUnprocessableEntity, `{"errorCode":"`+peerCode+`"}`)}, &seen, &bodies)

			_, err := c.Promote(context.Background(), tenant, "k", call)

			var e *errcode.Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, errcode.InternalError, e.Code)
			assert.Len(t, seen, 1)
		})
	}

	t.Run("one retry with the same key follows an unavailable answer", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){answer(http.StatusServiceUnavailable, `{}`), answer(http.StatusCreated, created)}, &seen, &bodies)

		got, err := c.Promote(context.Background(), tenant, "k1", call)

		require.NoError(t, err)
		assert.Equal(t, want, got)
		require.Len(t, seen, 2)
		assert.Equal(t, "k1", seen[0].Header.Get("Idempotency-Key"))
		assert.Equal(t, "k1", seen[1].Header.Get("Idempotency-Key"))
	})

	t.Run("two unavailable answers are COMPANY_RECORDS_UNAVAILABLE after exactly two calls", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){answer(http.StatusServiceUnavailable, `{}`)}, &seen, &bodies)

		_, err := c.Promote(context.Background(), tenant, "k", call)

		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.CompanyRecordsUnavailable, e.Code)
		assert.Len(t, seen, 2)
	})

	inFlight := answer(http.StatusConflict, `{"errorCode":"IDEMPOTENCY_KEY_IN_FLIGHT"}`)

	t.Run("one retry with the same key follows a key still in flight", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){inFlight, answer(http.StatusOK, created)}, &seen, &bodies)

		got, err := c.Promote(context.Background(), tenant, "k1", call)

		require.NoError(t, err)
		assert.Equal(t, want, got)
		require.Len(t, seen, 2)
		assert.Equal(t, "k1", seen[1].Header.Get("Idempotency-Key"))
	})

	t.Run("a second key still in flight is COMPANY_RECORDS_UNAVAILABLE", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){inFlight}, &seen, &bodies)

		_, err := c.Promote(context.Background(), tenant, "k", call)

		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.CompanyRecordsUnavailable, e.Code)
		assert.Len(t, seen, 2)
	})

	t.Run("a refused connection is COMPANY_RECORDS_UNAVAILABLE", func(t *testing.T) {
		c := New(peer.New("company_records", "http://127.0.0.1:1", nil), time.Second).WithWriteTimeout(time.Second)

		_, err := c.Promote(context.Background(), tenant, "k", call)

		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.CompanyRecordsUnavailable, e.Code)
	})

	t.Run("a refusal no mapping covers is an internal error", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){answer(http.StatusForbidden, `{"errorCode":"CALLER_NOT_ADMITTED"}`)}, &seen, &bodies)

		_, err := c.Promote(context.Background(), tenant, "k", call)

		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.InternalError, e.Code)
	})

	// The repair of a stale promotion tells the answers apart by these marks (§7.4.14 step 8).
	for _, tc := range []struct {
		name                   string
		answer                 func(http.ResponseWriter)
		refused, unprocessable bool
	}{
		{"a 422", answer(http.StatusUnprocessableEntity, `{"errorCode":"VALIDATION_FAILED"}`), true, true},
		{"another refusal", answer(http.StatusForbidden, `{"errorCode":"CALLER_NOT_ADMITTED"}`), true, false},
		{"a key in flight", inFlight, false, false},
		{"an unavailable answer", answer(http.StatusServiceUnavailable, `{}`), false, false},
		{"an answer that is not the item", answer(http.StatusCreated, `not json`), false, false},
	} {
		t.Run(tc.name+" is marked for the repair", func(t *testing.T) {
			var seen []*http.Request
			var bodies []map[string]any
			c := promoteServer(t, []func(http.ResponseWriter){tc.answer}, &seen, &bodies)

			_, err := c.Promote(context.Background(), tenant, "k", call)

			require.Error(t, err)
			assert.Equal(t, tc.refused, errors.Is(err, portauth.ErrLibraryRefused), "refused")
			assert.Equal(t, tc.unprocessable, errors.Is(err, portauth.ErrLibraryUnprocessable), "unprocessable")
		})
	}

	t.Run("an answer that is not the item is an internal error", func(t *testing.T) {
		var seen []*http.Request
		var bodies []map[string]any
		c := promoteServer(t, []func(http.ResponseWriter){answer(http.StatusCreated, `not json`)}, &seen, &bodies)

		_, err := c.Promote(context.Background(), tenant, "k", call)

		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.InternalError, e.Code)
	})
}
