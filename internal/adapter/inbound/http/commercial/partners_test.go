package commercial

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

func TestPartnerBodyRefusals(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/partners"
	item := base + "/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	text := []string{"Content-Type", "text/plain"}
	valid := `"organisation":"Acme","share_pct":40,"lead":true`
	serveRefusals(t, []refusal{
		{name: "create without a key", method: http.MethodPost, path: base, body: `{` + valid + `}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "create with a body that is not JSON", method: http.MethodPost, path: base, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: append(key, text...)},
		{name: "create with an unknown field", method: http.MethodPost, path: base, body: `{` + valid + `,"colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour", headers: key},
		{name: "create without an organisation", method: http.MethodPost, path: base, body: `{"share_pct":40,"lead":true}`, status: 400,
			code: "VALIDATION_FAILED", field: "organisation", headers: key},
		{name: "create without a share", method: http.MethodPost, path: base, body: `{"organisation":"A","lead":true}`, status: 400,
			code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create without the lead flag", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "lead", headers: key},
		{name: "create with a share above 100", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":100.5,"lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a negative share", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":-1,"lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a share that is text", method: http.MethodPost, path: base, body: `{"organisation":"A","share_pct":"40","lead":false}`,
			status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a share written with an exponent", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1e-999999,"lead":false}`, status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with a share of five decimals", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":40.00001,"lead":false}`, status: 400, code: "VALIDATION_FAILED", field: "share_pct", headers: key},
		{name: "create with an organisation of 301 characters", method: http.MethodPost, path: base,
			body: `{"organisation":"` + strings.Repeat("a", 301) + `","share_pct":1,"lead":false}`, status: 400, code: "VALIDATION_FAILED",
			field: "organisation", headers: key},
		{name: "create with a contact of 201 characters", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contact_name":"` + strings.Repeat("a", 201) + `"}`, status: 400,
			code: "VALIDATION_FAILED", field: "contact_name", headers: key},
		{name: "create with a contribution that names nothing", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contributions":[{}]}`, status: 400, code: "VALIDATION_FAILED",
			field: "contributions[0]", headers: key},
		{name: "create with a malformed Deliverable", method: http.MethodPost, path: base,
			body: `{"organisation":"A","share_pct":1,"lead":false,"contributions":[{"deliverable_id":"x"}]}`, status: 400, code: "VALIDATION_FAILED",
			field: "contributions", headers: key},
		{name: "create on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/partners", body: `{` + valid + `}`, status: 404,
			code: "TENDER_NOT_FOUND", headers: key},
		{name: "update without an entry version", method: http.MethodPatch, path: item, body: `{"lead":false}`, status: 400, code: "VALIDATION_FAILED",
			field: "entry_version"},
		{name: "update with a blank organisation", method: http.MethodPatch, path: item, body: `{"entry_version":1,"organisation":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "organisation"},
		{name: "update with a blank contact", method: http.MethodPatch, path: item, body: `{"entry_version":1,"contact_name":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "contact_name"},
		{name: "update with a share above 100", method: http.MethodPatch, path: item, body: `{"entry_version":1,"share_pct":101}`, status: 400,
			code: "VALIDATION_FAILED", field: "share_pct"},
		{name: "update with a body that is not JSON", method: http.MethodPatch, path: item, body: `x`, status: 415, code: "UNSUPPORTED_MEDIA_TYPE",
			headers: text},
		{name: "update of a malformed partner", method: http.MethodPatch, path: base + "/x", body: `{"entry_version":1}`, status: 404,
			code: "PARTNER_NOT_FOUND"},
		{name: "removal without an entry version", method: http.MethodDelete, path: item, status: 400, code: "VALIDATION_FAILED", field: "entry_version"},
		{name: "removal with an entry version that is no number", method: http.MethodDelete, path: item + "?entry_version=abc", status: 400,
			code: "VALIDATION_FAILED", field: "entry_version"},
		{name: "removal of a malformed partner", method: http.MethodDelete, path: base + "/x?entry_version=1", status: 404, code: "PARTNER_NOT_FOUND"},
		{name: "list of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/partners", status: 404, code: "TENDER_NOT_FOUND"},
	})
}

func TestPartnerPatch_ContactName_NullClearsAbsentKeepsValueSets(t *testing.T) {
	patchOf := func(body string) commercial.PartnerPatch {
		var req partnerUpdateBody
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		return partnerPatch([]byte(body), req)
	}
	cleared := patchOf(`{"entry_version":1,"contact_name":null}`)
	assert.True(t, cleared.ClearContactName)
	assert.Nil(t, cleared.ContactName)
	assert.True(t, cleared.Touches())

	absent := patchOf(`{"entry_version":1,"lead":true}`)
	assert.False(t, absent.ClearContactName)
	assert.Nil(t, absent.ContactName)

	set := patchOf(`{"entry_version":1,"contact_name":"Sam"}`)
	assert.False(t, set.ClearContactName)
	assert.Equal(t, "Sam", *set.ContactName)
}

func TestPartnerPatch_SharePct_KeptAsWritten(t *testing.T) {
	for _, share := range []string{"50.0", "33.333333333333333333", "0.10"} {
		body := `{"entry_version":1,"share_pct":` + share + `}`
		var req partnerUpdateBody
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		got := partnerPatch([]byte(body), req)
		require.NotNil(t, got.SharePct, share)
		assert.Equal(t, share, got.SharePct.String(), "the share is stored as written")
	}
}

func TestPartnerRoutesBelongToPhase2(t *testing.T) {
	var seen int
	for _, rt := range (&partnerHandlers{}).routes() {
		seen++
		assert.Equal(t, 2, rt.Phase, "%s %s (§1.3 puts joint-venture partners in release phase 2)", rt.Method, rt.Path)
	}
	assert.Equal(t, 4, seen)
}

func TestPartnerJSON(t *testing.T) {
	deliverable, user := uuid.New(), uuid.New()
	removedAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

	bare := commercial.Partner{ID: uuid.New(), Organisation: "Acme", SharePct: "40.5", Contributions: []commercial.Contribution{}, EntryVersion: 1}
	raw, err := json.Marshal(partnerJSON(bare))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.EqualValues(t, 40.5, got["share_pct"], "the share is a JSON number")
	assert.Equal(t, []any{}, got["contributions"], "no contribution is an empty list, not null")
	for _, absent := range []string{"contact_name", "removed_at", "removed_by_user_id"} {
		assert.NotContains(t, got, absent)
	}

	full := bare
	full.ContactName, full.RemovedAt, full.RemovedBy = new("Sam"), &removedAt, &user
	full.Contributions = []commercial.Contribution{{DeliverableID: &deliverable}}
	raw, err = json.Marshal(partnerJSON(full))
	require.NoError(t, err)
	got = map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, "Sam", got["contact_name"])
	assert.Equal(t, "2026-12-01T09:30:00Z", got["removed_at"])
	assert.Equal(t, user.String(), got["removed_by_user_id"])
	assert.Equal(t, []any{map[string]any{"deliverable_id": deliverable.String()}}, got["contributions"])
}
