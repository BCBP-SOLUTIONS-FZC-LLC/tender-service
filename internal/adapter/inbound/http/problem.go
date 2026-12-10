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

const problemDomain = "tender"

var problemTypes = buildProblemTypes()

func buildProblemTypes() map[string]problem.Type {
	out := map[string]problem.Type{}
	for _, c := range errcode.All() {
		out[c.Name()] = problem.MustType(problemDomain, typeName(c.Name()), title(c.Name()), c.Status(), c.Name())
	}
	return out
}

func typeName(code string) string {
	return strings.ReplaceAll(strings.ToLower(code), "_", "-")
}

func title(code string) string {
	words := strings.ToLower(strings.ReplaceAll(code, "_", " "))
	return strings.ToUpper(words[:1]) + words[1:]
}

func ProblemType(c errcode.Code) problem.Type { return problemTypes[c.Name()] }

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

// refusalKey holds the code name of the refusal a request answered.
const refusalKey = "tender.refusal_code"

// securityEventOf names the security event a refusal code is (§12.16 rule 9).
var securityEventOf = map[string]string{
	errcode.CallerNotAdmitted.Name():           "caller_not_admitted",
	errcode.FreshAuthenticationRequired.Name(): "fresh_auth_refused",
	errcode.TenantPathMismatch.Name():          "tenancy_violation",
}

func AbortWithError(c *gin.Context, err error) {
	e, ok := errcode.As(err)
	if !ok {
		gincommon.AbortWithProblem(c, err)
		return
	}
	c.Set(refusalKey, e.Code.Name())
	status := e.Code.Status()
	if e.RetryAfter > 0 && (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable) {
		secs := int(math.Ceil(e.RetryAfter.Seconds()))
		c.Header("Retry-After", strconv.Itoa(secs))
	}
	gincommon.AbortWithProblem(c, toProblem(e))
}
