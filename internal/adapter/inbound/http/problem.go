package http

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// problemDomain is the type URI segment of every Tender problem type:
// https://errors.company.com/tender/<code in lower case with - for _> (§17.1.1 rule 5).
const problemDomain = "tender"

// problemTypes holds one problem type per Appendix A code, built once at start.
var problemTypes = buildProblemTypes()

func buildProblemTypes() map[string]problem.Type {
	out := map[string]problem.Type{}
	for _, c := range errcode.All() {
		out[c.Name()] = problem.MustType(problemDomain, typeName(c.Name()), title(c.Name()), c.Status(), c.Name())
	}
	return out
}

// typeName is the code in lower case with - for _.
func typeName(code string) string {
	return strings.ReplaceAll(strings.ToLower(code), "_", "-")
}

// title is the fixed title of a code: its words in sentence case (§9.1 rule 4).
func title(code string) string {
	words := strings.ToLower(strings.ReplaceAll(code, "_", " "))
	return strings.ToUpper(words[:1]) + words[1:]
}

// ProblemType returns the problem type of a code.
func ProblemType(c errcode.Code) problem.Type { return problemTypes[c.Name()] }

// toProblem converts a domain error into the platform problem error. A 500
// carries neither detail nor extension members (§9.1 rule 6, §17.1.1 rule 7).
func toProblem(e *errcode.Error) *problem.Error {
	p := problem.NewError(ProblemType(e.Code), e.Detail)
	p.Err = e
	if e.Code.Status() == http.StatusInternalServerError {
		p.Detail = ""
		return p
	}
	for _, f := range e.Fields {
		p.ValidationErrors = append(p.ValidationErrors, problem.FieldError{Field: f.Field, Message: f.Message})
	}
	if len(e.Extensions) > 0 {
		p.Extensions = make(map[string]any, len(e.Extensions))
		for k, v := range e.Extensions {
			p.Extensions[k] = v
		}
	}
	return p
}

// AbortWithError renders err as a problem and stops the chain. A domain error
// becomes its own problem type; any other error is classified by the platform
// library, which answers an unclassified error with a bare 500. Retry-After is
// set on a 429 or 503 that carries an interval (§9.1 rule 9).
func AbortWithError(c *gin.Context, err error) {
	e, ok := errcode.As(err)
	if !ok {
		gincommon.AbortWithProblem(c, err)
		return
	}
	status := e.Code.Status()
	if e.RetryAfter > 0 && (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable) {
		secs := int(math.Ceil(e.RetryAfter.Seconds()))
		c.Header("Retry-After", strconv.Itoa(secs))
	}
	gincommon.AbortWithProblem(c, toProblem(e))
}
