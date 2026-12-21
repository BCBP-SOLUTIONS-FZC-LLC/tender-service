package auditlog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
)

type seen struct {
	path, user, tenantHeader string
	query                    map[string][]string
}

// fake answers each request with the next canned page and records what it was asked.
type fake struct {
	mu    sync.Mutex
	pages []func(w http.ResponseWriter)
	seen  []seen
}

func (f *fake) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.seen = append(f.seen, seen{path: r.URL.Path, user: r.Header.Get("x-user-id"), tenantHeader: r.Header.Get("x-tenant-id"), query: r.URL.Query()})
		if len(f.seen) > len(f.pages) {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		f.pages[len(f.seen)-1](w)
	}))
	t.Cleanup(srv.Close)
	return New(peer.New("audit-log", srv.URL, nil), time.Second)
}

func page(next *string, events ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		out := map[string]any{"events": json.RawMessage("[" + join(events) + "]"), "next_cursor": next}
		_ = json.NewEncoder(w).Encode(out)
	}
}

func join(s []string) string {
	out := ""
	for i, e := range s {
		if i > 0 {
			out += ","
		}
		out += e
	}
	return out
}

func event(id, at, entryType, metadata string) string {
	return `{"id":"` + id + `","occurred_at":"` + at + `","entry_type":"` + entryType + `","source_event_type":"X","metadata":` + metadata + `,"extra":1}`
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

func ptr(s string) *string { return &s }

func TestTenantEntriesAsksForTheTenantsTypesAfterTheTimeAsTheSystemCaller(t *testing.T) {
	tenant := uuid.New()
	from := time.Date(2026, 12, 3, 7, 55, 0, 0, time.FixedZone("x", 3600))
	f := &fake{pages: []func(http.ResponseWriter){page(nil)}}
	got, err := f.client(t).TenantEntries(context.Background(), tenant, from, []string{"tender.restricted", "tender.erasure.requested"})
	require.NoError(t, err)
	assert.Empty(t, got)
	require.Len(t, f.seen, 1)
	assert.Equal(t, "/api/v1/internal/audit/events", f.seen[0].path)
	assert.Equal(t, "iam-system", f.seen[0].user)
	assert.Equal(t, tenant.String(), f.seen[0].tenantHeader)
	assert.Equal(t, []string{tenant.String()}, f.seen[0].query["tenant_id"])
	assert.Equal(t, []string{"2026-12-03T06:55:00Z"}, f.seen[0].query["from"])
	assert.Equal(t, []string{"tender.restricted", "tender.erasure.requested"}, f.seen[0].query["entry_type"])
	assert.Equal(t, []string{"200"}, f.seen[0].query["limit"])
	assert.NotContains(t, f.seen[0].query, "cursor")
}

func TestTenantEntriesWithNoTypesAndNoTimeAsksForTheWholeTenant(t *testing.T) {
	tenant := uuid.New()
	f := &fake{pages: []func(http.ResponseWriter){page(nil)}}
	_, err := f.client(t).TenantEntries(context.Background(), tenant, time.Time{}, nil)
	require.NoError(t, err)
	require.Len(t, f.seen, 1)
	assert.Equal(t, map[string][]string{"tenant_id": {tenant.String()}, "from": {"0001-01-01T00:00:00Z"}, "limit": {"200"}}, f.seen[0].query,
		"no entry_type is sent, so the peer answers every type")
}

func TestTenantEntriesFollowsTheCursorAndAnswersOldestFirst(t *testing.T) {
	f := &fake{pages: []func(http.ResponseWriter){
		page(ptr("c1"), event("e3", "2026-12-03T09:00:00Z", "tender.restricted", `{"tender_id":"a","chain_seq":3}`),
			event("e2", "2026-12-03T08:30:00Z", "tender.erasure.requested", `{"request_id":"r"}`)),
		page(nil, event("e1", "2026-12-03T08:00:00.5Z", "tender.restricted", `{"tender_id":"b"}`)),
	}}
	got, err := f.client(t).TenantEntries(context.Background(), uuid.New(), time.Now(), []string{"tender.restricted"})
	require.NoError(t, err)
	require.Len(t, f.seen, 2)
	assert.Equal(t, []string{"c1"}, f.seen[1].query["cursor"])
	require.Len(t, got, 3)
	assert.Equal(t, []string{"e1", "e2", "e3"}, []string{got[0].ID, got[1].ID, got[2].ID}, "the pages come newest first")
	assert.Equal(t, "tender.restricted", got[0].EntryType)
	assert.Equal(t, time.Date(2026, 12, 3, 8, 0, 0, 500_000_000, time.UTC), got[0].OccurredAt.UTC())
	assert.JSONEq(t, `{"request_id":"r"}`, string(got[1].Metadata), "the payload is kept as it came")
}

func TestTenantEntriesTreatsAnEmptyCursorAsTheEnd(t *testing.T) {
	f := &fake{pages: []func(http.ResponseWriter){
		page(ptr(""), event("e1", "2026-12-03T09:00:00Z", "tender.restricted", `{}`)),
	}}
	got, err := f.client(t).TenantEntries(context.Background(), uuid.New(), time.Now(), nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Len(t, f.seen, 1, "an empty next_cursor asks for no further page")
}

func TestTenantEntriesFollowsTheCursorOfAnEmptyPage(t *testing.T) {
	f := &fake{pages: []func(http.ResponseWriter){page(ptr("c1")), page(ptr("c2")), page(nil)}}
	got, err := f.client(t).TenantEntries(context.Background(), uuid.New(), time.Now(), nil)
	require.NoError(t, err)
	assert.Empty(t, got, "pages with no entries give an empty list and no error")
	require.Len(t, f.seen, 3)
	assert.Equal(t, []string{"c1"}, f.seen[1].query["cursor"])
	assert.Equal(t, []string{"c2"}, f.seen[2].query["cursor"])
}

func TestTenantEntriesFailsOnACursorThatRepeats(t *testing.T) {
	f := &fake{pages: []func(http.ResponseWriter){
		page(ptr("c1"), event("e2", "2026-12-03T09:00:00Z", "tender.restricted", `{}`)),
		page(ptr("c1"), event("e1", "2026-12-03T08:00:00Z", "tender.restricted", `{}`)),
	}}
	_, err := f.client(t).TenantEntries(context.Background(), uuid.New(), time.Now(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repeats")
	assert.Len(t, f.seen, 2)
}

func TestTenantEntriesFailsWhenAPeerAnswerFails(t *testing.T) {
	for name, tc := range map[string]struct {
		pages []func(http.ResponseWriter)
		calls int
	}{
		"a range the peer refuses": {[]func(http.ResponseWriter){status(http.StatusUnprocessableEntity)}, 1},
		"a failure of the peer":    {[]func(http.ResponseWriter){status(http.StatusServiceUnavailable), status(http.StatusServiceUnavailable)}, 2},
		"a failure on a later page": {[]func(http.ResponseWriter){
			page(ptr("c1"), event("e1", "2026-12-03T09:00:00Z", "tender.restricted", `{}`)), status(http.StatusNotFound)}, 2},
		"an answer that is no page": {[]func(http.ResponseWriter){func(w http.ResponseWriter) { _, _ = w.Write([]byte("<")) }}, 1},
		"an entry with no time":     {[]func(http.ResponseWriter){page(nil, `{"id":"e","occurred_at":"later","entry_type":"x","metadata":{}}`)}, 1},
	} {
		f := &fake{pages: tc.pages}
		got, err := f.client(t).TenantEntries(context.Background(), uuid.New(), time.Now(), nil)
		assert.Error(t, err, name)
		assert.Nil(t, got, name)
		assert.Len(t, f.seen, tc.calls, name)
	}
}

func TestTenantEntriesRetriesAFailedCallOnce(t *testing.T) {
	f := &fake{pages: []func(http.ResponseWriter){status(http.StatusBadGateway), page(nil, event("e1", "2026-12-03T09:00:00Z", "tender.restricted", `{}`))}}
	got, err := f.client(t).TenantEntries(context.Background(), uuid.New(), time.Now(), nil)
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Len(t, f.seen, 2)
}
