package authoring

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestSectionRouteRefusals(t *testing.T) {
	draft := "/tenders/{tender_id}/sections/{section_id}/draft"
	versions := "/tenders/{tender_id}/sections/{section_id}/versions"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, draft, false, false),
		family(http.MethodPut, draft, true, false),
		family(http.MethodDelete, draft, false, false),
		family(http.MethodPost, versions, true, true),
		[]refusal{
			invalid("a draft save with no text", http.MethodPut, draft, "", `{"record_version":0}`, "text"),
			invalid("a draft save with a control character", http.MethodPut, draft, "", `{"text":"a\u0000b","record_version":0}`, "text"),
			{name: "a draft save over the length bound", method: http.MethodPut, path: at(draft, ""), status: http.StatusRequestEntityTooLarge,
				code: "PAYLOAD_TOO_LARGE", body: `{"text":"` + strings.Repeat("a", draftMaxRunes+1) + `","record_version":0}`, headers: jsonKey},
			invalid("a draft save with no record version", http.MethodPut, draft, "", `{"text":"x"}`, "record_version"),
			invalid("a draft save with a negative record version", http.MethodPut, draft, "", `{"text":"x","record_version":-1}`, "record_version"),
			invalid("a draft discard with no record version", http.MethodDelete, draft, "", ``, "record_version"),
			invalid("a submission with no Section record version", http.MethodPost, versions, "", `{"source":"draft","draft_record_version":1}`, "section_record_version", jsonKey...),
			invalid("a submission from neither draft nor generation", http.MethodPost, versions, "", `{"source":"memory","section_record_version":1}`, "source", jsonKey...),
			invalid("a submission from a draft with no draft version", http.MethodPost, versions, "", `{"source":"draft","section_record_version":1}`, "draft_record_version", jsonKey...),
			invalid("a submission from a generation with no id", http.MethodPost, versions, "", `{"source":"generation","section_record_version":1}`, "generation_id", jsonKey...),
		},
	))
}
