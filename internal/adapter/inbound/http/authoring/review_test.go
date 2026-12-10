package authoring

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestOutcomeRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &reviewHandlers{}
	cases := map[string]string{
		"tier":     `{"tier":4,"outcome":"approve","content_version_id":"` + uuid.NewString() + `","section_record_version":1}`,
		"outcome":  `{"tier":2,"outcome":"maybe","content_version_id":"` + uuid.NewString() + `","section_record_version":1}`,
		"comments": `{"tier":2,"outcome":"return","content_version_id":"` + uuid.NewString() + `","section_record_version":1,"comments":[{}]}`,
		"returns":  `{"tier":2,"outcome":"return","content_version_id":"` + uuid.NewString() + `","section_record_version":1,"additional_returns":[{}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			c.Request.Header.Set("Idempotency-Key", "k")
			c.Request.Header.Set("Content-Type", "application/json")
			c.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}, {Key: "section_id", Value: uuid.NewString()}}
			h.outcome(c)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}

func TestOutcomeRoute_VersionBelowOneOrReturnsOnAnApprove_AnswersValidationFailedNamingTheField(t *testing.T) {
	reviews := "/tenders/{tender_id}/sections/{section_id}/reviews"
	version, other := uuid.NewString(), uuid.NewString()
	returns := `"additional_returns":[{"section_id":"` + other + `","content_version_id":"` + version + `","comments":[{"body":"x"}]}]`
	serveRefusals(t, []refusal{
		invalid("a Section record version of 0", http.MethodPost, reviews, "",
			`{"tier":2,"outcome":"approve","content_version_id":"`+version+`","section_record_version":0}`, "section_record_version", jsonKey...),
		invalid("a negative Section record version", http.MethodPost, reviews, "",
			`{"tier":2,"outcome":"return","content_version_id":"`+version+`","section_record_version":-1,"comments":[{"body":"x"}]}`, "section_record_version", jsonKey...),
		invalid("an approve that lists Sections to return", http.MethodPost, reviews, "",
			`{"tier":2,"outcome":"approve","content_version_id":"`+version+`","section_record_version":1,`+returns+`}`, "additional_returns", jsonKey...),
	})
}

func TestReviewRouteRefusals(t *testing.T) {
	submit := "/tenders/{tender_id}/deliverables/{deliverable_id}/review-submission"
	reviews := "/tenders/{tender_id}/sections/{section_id}/reviews"
	version := uuid.NewString()
	serveRefusals(t, slices.Concat(
		family(http.MethodPost, submit, true, true),
		family(http.MethodPost, reviews, true, true),
		[]refusal{
			invalid("a review submission with no record version", http.MethodPost, submit, "", `{}`, "record_version", jsonKey...),
			invalid("an outcome with no version", http.MethodPost, reviews, "", `{"tier":2,"outcome":"approve","section_record_version":1}`, "content_version_id", jsonKey...),
			invalid("an outcome with no Section record version", http.MethodPost, reviews, "",
				`{"tier":2,"outcome":"approve","content_version_id":"`+version+`"}`, "section_record_version", jsonKey...),
			invalid("an outcome with a comment that quotes too long a passage", http.MethodPost, reviews, "",
				`{"tier":2,"outcome":"return","content_version_id":"`+version+`","section_record_version":1,"comments":[{"body":"x","quoted_passage":"`+strings.Repeat("q", 2001)+`"}]}`,
				"comments.quoted_passage", jsonKey...),
		},
	))
}
