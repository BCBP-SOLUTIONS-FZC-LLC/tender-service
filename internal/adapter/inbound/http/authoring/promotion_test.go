package authoring

import (
	"net/http"
	"strings"
	"testing"
)

func TestPromotionRouteRefusals(t *testing.T) {
	p := "/tenders/{tender_id}/sections/{section_id}/versions/{version_id}/library-promotion"
	valid := `"title":"Safety","owning_department_id":"0198c0a2-0000-7000-8000-0000000000b1","valid_until":"2027-01-31"`
	rows := family(http.MethodPost, p, true, true)
	rows = append(rows,
		invalid("a promotion with no title", http.MethodPost, p, "", `{"owning_department_id":"0198c0a2-0000-7000-8000-0000000000b1","valid_until":"2027-01-31"}`, "title", jsonKey...),
		invalid("a promotion with an empty title", http.MethodPost, p, "", `{"title":"","owning_department_id":"0198c0a2-0000-7000-8000-0000000000b1","valid_until":"2027-01-31"}`, "title", jsonKey...),
		invalid("a promotion with a title over 300 characters", http.MethodPost, p, "",
			`{"title":"`+strings.Repeat("a", 301)+`","owning_department_id":"0198c0a2-0000-7000-8000-0000000000b1","valid_until":"2027-01-31"}`, "title", jsonKey...),
		invalid("a promotion whose valid_until is not a date", http.MethodPost, p, "",
			`{"title":"Safety","owning_department_id":"0198c0a2-0000-7000-8000-0000000000b1","valid_until":"31-01-2027"}`, "valid_until", jsonKey...),
		invalid("a promotion with no department", http.MethodPost, p, "", `{"title":"Safety","valid_until":"2027-01-31"}`, "owning_department_id", jsonKey...),
		invalid("a promotion with a validity that is not a date", http.MethodPost, p, "", `{`+valid+`,"review_by":"soon"}`, "review_by", jsonKey...),
		invalid("a promotion with an empty text", http.MethodPost, p, "", `{`+valid+`,"text":""}`, "text", jsonKey...),
		invalid("a promotion with a text over the limit", http.MethodPost, p, "", `{`+valid+`,"text":"`+strings.Repeat("a", 50001)+`"}`, "text", jsonKey...),
	)
	serveRefusals(t, rows)
}
