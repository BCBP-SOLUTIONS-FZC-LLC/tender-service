package authoring

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestCommentRouteRefusals(t *testing.T) {
	list := "/tenders/{tender_id}/sections/{section_id}/comments"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, list, false, false),
		family(http.MethodPost, list, true, true),
		family(http.MethodPatch, list+"/{comment_id}", true, false),
		[]refusal{
			invalid("a list of a version that is no id", http.MethodGet, list, "?content_version_id=x", "", "content_version_id"),
			invalid("a list with a resolved flag that is no boolean", http.MethodGet, list, "?resolved=maybe", "", "resolved"),
			invalid("a list with a limit out of range", http.MethodGet, list, "?limit=0", "", "limit"),
			badCursor(list),
			invalid("a comment with no body", http.MethodPost, list, "", `{}`, "body", jsonKey...),
			invalid("a comment quoting too long a passage", http.MethodPost, list, "", `{"body":"x","quoted_passage":"`+strings.Repeat("q", 2001)+`"}`, "quoted_passage", jsonKey...),
			invalid("a resolution with no flag", http.MethodPatch, list+"/{comment_id}", "", `{"record_version":1}`, "resolved"),
			invalid("a resolution with no record version", http.MethodPatch, list+"/{comment_id}", "", `{"resolved":true}`, "record_version"),
		},
	))
}
