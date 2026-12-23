package peer

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestCallHeaders(t *testing.T) {
	tenant, user, dep := uuid.New(), uuid.New(), uuid.New()
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := New("acl", srv.URL, nil)
	ctx := identity.With(context.Background(), identity.Identity{
		TenantID: tenant, UserID: user, Roles: []string{"tender_admin"},
		Departments: map[uuid.UUID]identity.Level{dep: identity.LevelReviewer},
		RequestID:   "req-1", CorrelationID: "cor-1",
	})
	tests := []struct {
		name   string
		caller Caller
		want   map[string]string
	}{
		{name: "system caller (§16.1.1 rule 3)", caller: System, want: map[string]string{"x-user-id": "iam-system", "x-tenant-roles": "iam-system", "x-tenant-id": tenant.String(), "x-departments": ""}},
		{name: "acting person", caller: Person, want: map[string]string{"x-user-id": user.String(), "x-tenant-roles": "tender_admin", "x-tenant-id": tenant.String(), "x-departments": ""}},
		{name: "workload identity only", caller: Workload, want: map[string]string{"x-user-id": "", "x-tenant-id": "", "x-tenant-roles": ""}},
		{name: "acting person with departments", caller: PersonWithDepartments, want: map[string]string{"x-user-id": user.String(), "x-departments": dep.String() + ":reviewer"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, c.Do(ctx, Call{Method: http.MethodGet, Path: "/x", Tenant: tenant, Caller: tt.caller, Timeout: time.Second}))
			for k, v := range tt.want {
				assert.Equal(t, v, got.Get(k), k)
			}
			assert.Equal(t, "req-1", got.Get("x-request-id"))
			assert.Equal(t, "cor-1", got.Get("x-correlation-id"))
			assert.Equal(t, "application/json", got.Get("Accept"))
		})
	}
}

func TestBodyAndAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]int
		_ = json.NewDecoder(r.Body).Decode(&in)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		_ = json.NewEncoder(w).Encode(map[string]int{"double": in["n"] * 2})
	}))
	defer srv.Close()
	var out struct{ Double int }
	err := New("p", srv.URL+"/", nil).Do(context.Background(), Call{Method: http.MethodPost, Path: "/d", Body: map[string]int{"n": 21}, Response: &out, Timeout: time.Second})
	require.NoError(t, err)
	assert.Equal(t, 42, out.Double)
}

func TestFailures(t *testing.T) {
	var calls atomic.Int32
	status := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errorCode":"DUPLICATE_GRANT"}`))
	}))
	defer srv.Close()
	c := New("acl", srv.URL, nil)
	ctx := context.Background()

	err := c.Do(ctx, Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Retries: 1})
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, int32(2), calls.Load(), "a 5xx is retried once")

	calls.Store(0)
	status = http.StatusConflict
	err = c.Do(ctx, Call{Method: http.MethodPost, Path: "/x", Timeout: time.Second, Retries: 1})
	var se *StatusError
	require.True(t, errors.As(err, &se))
	assert.Equal(t, "DUPLICATE_GRANT", se.Code)
	assert.Equal(t, 409, se.Status)
	assert.Equal(t, int32(1), calls.Load(), "a 4xx is never retried")
	assert.Contains(t, se.Error(), "acl answered 409")

	err = c.Do(ctx, Call{Method: http.MethodGet, Path: "/slow", Timeout: 50 * time.Millisecond})
	assert.ErrorIs(t, err, ErrUnavailable, "a timeout counts as unavailability (§16.1.2 rule 4)")

	err = New("bad", "http://127.0.0.1:1", nil).Do(ctx, Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second})
	assert.ErrorIs(t, err, ErrUnavailable)

	err = c.Do(ctx, Call{Method: http.MethodPost, Path: "/x", Body: func() {}, Timeout: time.Second})
	assert.ErrorContains(t, err, "encode request")
}

// answering serves status to every request and counts them.
func answering(t *testing.T, status int, calls *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestOnlyAGatewayOrUnavailableAnswerIsRetriedAfterAJitteredWait(t *testing.T) {
	for status, want := range map[int]int32{500: 1, 501: 1, 502: 2, 503: 2, 504: 2, 429: 1} {
		var calls atomic.Int32
		var waits []time.Duration
		c := New("p", answering(t, status, &calls), nil, WithWait(func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		}))

		err := c.Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Retries: 1})

		assert.Error(t, err, status)
		assert.Equal(t, want, calls.Load(), "%d (§16.1.3 rule 3)", status)
		assert.Len(t, waits, int(want-1), "%d", status)
		for _, d := range waits {
			assert.GreaterOrEqual(t, d, 100*time.Millisecond, "§16.1.3 rule 4")
			assert.Less(t, d, 200*time.Millisecond)
		}
	}
}

func TestARetryNeedsTwiceTheTimeoutLeftInTheRequestBudget(t *testing.T) {
	for timeout, want := range map[time.Duration]int32{time.Second: 2, 6 * time.Minute: 1} {
		var calls atomic.Int32
		c := New("p", answering(t, http.StatusServiceUnavailable, &calls), nil,
			WithWait(func(context.Context, time.Duration) error { return nil }))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		err := c.Do(ctx, Call{Method: http.MethodGet, Path: "/x", Timeout: timeout, Retries: 1})

		assert.ErrorIs(t, err, ErrUnavailable)
		assert.Equal(t, want, calls.Load(), "a timeout of %s (§16.1.3 rule 5)", timeout)
	}
}

func TestTheWaitBeforeARetryEndsWithTheContext(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	c := New("p", answering(t, http.StatusServiceUnavailable, &calls), nil,
		WithWait(func(context.Context, time.Duration) error {
			cancel()
			return ctx.Err()
		}))

	err := c.Do(ctx, Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Retries: 1})

	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, int32(1), calls.Load())
	done, stop := context.WithCancel(context.Background())
	stop()
	assert.ErrorIs(t, sleep(done, time.Hour), context.Canceled)
	assert.NoError(t, sleep(context.Background(), 0))
}

func TestAnAnswerThatStopsWhileItIsReadCountsAsUnavailability(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/broken" {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = w.Write([]byte(`{"double":`))
		_ = http.NewResponseController(w).Flush()
		switch r.URL.Path {
		case "/broken":
			panic(http.ErrAbortHandler)
		case "/slow":
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	c := New("p", srv.URL, nil, WithWait(func(context.Context, time.Duration) error { return nil }))
	var out struct{ Double int }

	for path, timeout := range map[string]time.Duration{"/broken": 10 * time.Second, "/slow": 2 * time.Second} {
		calls.Store(0)
		err := c.Do(context.Background(), Call{Method: http.MethodGet, Path: path, Timeout: timeout, Retries: 1, Response: &out})

		assert.ErrorIs(t, err, ErrUnavailable, "%s (§16.1.2 rule 4)", path)
		assert.Equal(t, int32(2), calls.Load(), path)
	}

	calls.Store(0)
	err := c.Do(context.Background(), Call{Method: http.MethodGet, Path: "/malformed", Timeout: 10 * time.Second, Retries: 1, Response: &out})

	assert.ErrorContains(t, err, "decode answer")
	assert.NotErrorIs(t, err, ErrUnavailable, "the peer answered what it meant to")
	assert.Equal(t, int32(1), calls.Load())
}

func TestUnmappedAnswersInternalErrorAndCountsTheCodeElseTheStatus(t *testing.T) {
	tests := []struct {
		name string
		se   *StatusError
		code string
	}{
		{"the peer's code", &StatusError{Peer: "tender-acl", Status: http.StatusForbidden, Code: "GRANT_FROZEN"}, "GRANT_FROZEN"},
		{"no code in the answer", &StatusError{Peer: "tender-acl", Status: http.StatusTeapot}, "418"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			m.EXPECT().PeerUnmapped("tender-acl", tt.code)

			err := New("tender-acl", "http://127.0.0.1:1", nil, WithMetrics(m)).Unmapped(tt.se)

			var e *errcode.Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, errcode.InternalError, e.Code)
			assert.ErrorIs(t, err, tt.se, "the peer's answer stays in the cause for the log")
		})
	}
}

func TestPeerCodeIsTheAnsweredCodeElseTheStatus(t *testing.T) {
	assert.Equal(t, "PACK_INVALID", (&StatusError{Status: http.StatusUnprocessableEntity, Code: "PACK_INVALID"}).PeerCode())
	assert.Equal(t, "418", (&StatusError{Status: http.StatusTeapot}).PeerCode())
}

// A 401 means the service sent the wrong identity (§16.1.5 rule 5), so the client counts it whichever mapping follows,
// and Unmapped does not count it a second time.
func TestUnauthorizedAnswerIsCountedOnceByTheClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errorCode":"MISSING_IDENTITY_HEADERS"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("token", "MISSING_IDENTITY_HEADERS").Times(2)
	c := New("token", srv.URL, nil, WithMetrics(m))

	err := c.Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Retries: 1})
	var se *StatusError
	require.ErrorAs(t, err, &se)
	var e *errcode.Error
	require.ErrorAs(t, c.Unmapped(se), &e)
	assert.Equal(t, errcode.InternalError, e.Code)

	body, err := c.Stream(context.Background(), Call{Method: http.MethodGet, Path: "/s", Timeout: time.Second})
	assert.Nil(t, body)
	assert.ErrorAs(t, err, &se)
}

func TestRefusalBodyIsKeptOnlyOnRequest(t *testing.T) {
	const body = `{"errors":["encryption key not found"]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := New("transit", srv.URL, nil)
	for _, keep := range []bool{false, true} {
		var se *StatusError
		err := c.Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, KeepErrorBody: keep})
		require.ErrorAs(t, err, &se)
		if keep {
			assert.Equal(t, body, string(se.Body))
		} else {
			assert.Nil(t, se.Body)
		}
		assert.NotContains(t, se.Error(), "encryption key", "the error text leaves the body out")
	}
}

func TestUnmappedWithoutMetricsStillAnswersInternalError(t *testing.T) {
	err := New("p", "http://127.0.0.1:1", nil).Unmapped(&StatusError{Peer: "p", Status: http.StatusBadRequest})
	var e *errcode.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, errcode.InternalError, e.Code)
}

func TestDecodeFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{")) }))
	defer srv.Close()
	var out map[string]any
	err := New("p", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/", Response: &out, Timeout: time.Second})
	assert.ErrorContains(t, err, "decode answer")
}

func TestNotModified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()
	var out map[string]any
	err := New("profile", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Response: &out})
	assert.ErrorIs(t, err, ErrNotModified, "a 304 has no body to decode (§16.12)")
}

// recorded is one attempt as the dependency metric gets it.
type recorded struct{ dependency, operation, outcome string }

// recorder keeps the attempts a client records. The tests call the client from one goroutine.
type recorder struct{ calls []recorded }

func (*recorder) PeerUnmapped(string, string) {}

func (r *recorder) DependencyRequest(dependency, operation, outcome string, _ time.Duration) {
	r.calls = append(r.calls, recorded{dependency, operation, outcome})
}

// Every attempt and every stream is recorded (LLD §13.1): a refusal is a failure, a missing or unreadable answer an
// error, anything else a success.
func TestEveryAttemptIsRecordedByItsOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/refused":
			w.WriteHeader(http.StatusConflict)
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/unchanged":
			w.WriteHeader(http.StatusNotModified)
		case "/garbled":
			_, _ = w.Write([]byte("{"))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	m := &recorder{}
	c := New("catalog", srv.URL, nil, WithMetrics(m))
	call := func(path string, retries int) {
		var out map[string]any
		_ = c.Do(context.Background(), Call{Method: http.MethodGet, Path: path, Operation: "read", Retries: retries, Timeout: time.Second, Response: &out})
	}
	stream := func(path string) {
		body, err := c.Stream(context.Background(), Call{Method: http.MethodPost, Path: path, Operation: "draft", Timeout: time.Second})
		if err == nil {
			require.NoError(t, body.Close())
		}
	}

	call("/ok", 0)
	call("/unchanged", 0)
	call("/refused", 1)
	call("/down", 1)
	call("/garbled", 0)
	stream("/ok")
	stream("/refused")
	stream("/down")

	read := func(outcome string) recorded { return recorded{"catalog", "read", outcome} }
	draft := func(outcome string) recorded { return recorded{"catalog", "draft", outcome} }
	assert.Equal(t, []recorded{
		read("success"), read("success"), read("failure"), read("error"), read("error"), read("error"),
		draft("success"), draft("failure"), draft("error"),
	}, m.calls)
}

// Every call an adapter builds names its operation, so the dependency metric tells the calls of one peer apart.
func TestEveryPeerCallNamesItsOperation(t *testing.T) {
	files, err := filepath.Glob("../*/*.go")
	require.NoError(t, err)
	seen := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Call" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "peer" {
				return true
			}
			seen++
			assert.True(t, slices.ContainsFunc(lit.Elts, func(e ast.Expr) bool {
				kv, ok := e.(*ast.KeyValueExpr)
				if !ok {
					return false
				}
				key, ok := kv.Key.(*ast.Ident)
				return ok && key.Name == "Operation"
			}), "%s names no Operation", fset.Position(lit.Pos()))
			return true
		})
	}
	assert.NotZero(t, seen, "the adapters' calls are found")
}

// Every client a binary builds is given the service's metrics, so its calls reach the dependency metric.
func TestEveryPeerClientOfABinaryIsGivenMetrics(t *testing.T) {
	var files []string
	for _, pattern := range []string{"../../../../cmd/*/*.go", "../../../../cmd/internal/*/*.go"} {
		found, err := filepath.Glob(pattern)
		require.NoError(t, err)
		files = append(files, found...)
	}
	seen := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "New" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "peer" {
				return true
			}
			seen++
			assert.Len(t, call.Args, 4, "%s builds a peer client without metrics", fset.Position(call.Pos()))
			return true
		})
	}
	assert.NotZero(t, seen, "the binaries' clients are found")
}

func TestProblemCode(t *testing.T) {
	tests := []struct{ body, want string }{
		{`{"type":"x","errorCode":"DUPLICATE_GRANT","code":"OLD"}`, "DUPLICATE_GRANT"},
		{`{"code":"QUOTA_EXHAUSTED"}`, "QUOTA_EXHAUSTED"},
		{`not json`, ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, problemCode(strings.NewReader(tt.body)), tt.body)
	}
}

func TestRawBodyAndAnswer(t *testing.T) {
	var gotType, gotAccept string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotType, gotAccept = r.Header.Get("Content-Type"), r.Header.Get("Accept")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/timestamp-reply")
		_, _ = w.Write([]byte{0x30, 0x03, 0x02, 0x01, 0x00})
	}))
	defer srv.Close()
	var answer []byte
	err := New("tsa", srv.URL, nil).Do(context.Background(), Call{
		Method: http.MethodPost, Caller: Workload, Timeout: time.Second,
		Body: Raw{Type: "application/timestamp-query", Data: []byte{0x30, 0x00}}, Response: &answer,
	})
	require.NoError(t, err)
	assert.Equal(t, "application/timestamp-query", gotType)
	assert.Equal(t, "*/*", gotAccept, "a raw answer accepts any media type")
	assert.Equal(t, []byte{0x30, 0x00}, gotBody, "a raw body is sent as is")
	assert.Equal(t, []byte{0x30, 0x03, 0x02, 0x01, 0x00}, answer, "a raw answer is read as is")
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var followed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	var answer []byte
	err := New("img", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Caller: Workload, Timeout: time.Second, Response: &answer})
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusFound, se.Status)
	assert.False(t, followed, "a peer's redirect is an answer, never followed")
}

func TestRawAnswerCutShortIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("abc"))
	}))
	defer srv.Close()
	var answer []byte
	err := New("img", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Caller: Workload, Timeout: time.Second, Response: &answer})
	assert.ErrorIs(t, err, ErrUnavailable, "an answer that ends before its declared length is an outage")
	assert.ErrorContains(t, err, "read answer")
}

func TestInvalidMethodBuildsNoRequest(t *testing.T) {
	c := New("p", "http://127.0.0.1:1", nil)
	err := c.Do(context.Background(), Call{Method: "BAD METHOD", Path: "/x", Timeout: time.Second})
	assert.ErrorContains(t, err, "build request")
	assert.NotErrorIs(t, err, ErrUnavailable, "a request never built is not a peer outage, so it is not retried")

	body, err := c.Stream(context.Background(), Call{Method: "BAD METHOD", Path: "/x", Timeout: time.Second})
	assert.Nil(t, body)
	assert.ErrorContains(t, err, "build request")
}

func TestStreamAnswers(t *testing.T) {
	status, code := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errorCode":"` + code + `"}`))
			return
		}
		_, _ = io.WriteString(w, "event: draft\n\n")
	}))
	defer srv.Close()
	c := New("llm", srv.URL, nil)
	call := Call{Method: http.MethodPost, Path: "/s", Caller: Workload, Timeout: time.Second}

	body, err := c.Stream(context.Background(), call)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, "event: draft\n\n", string(got))
	require.NoError(t, body.Close())

	status, code = http.StatusUnprocessableEntity, "PACK_INVALID"
	body, err = c.Stream(context.Background(), call)
	assert.Nil(t, body, "a refused stream opens no body")
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnprocessableEntity, se.Status)
	assert.Equal(t, "PACK_INVALID", se.Code)
	assert.Equal(t, 7*time.Second, se.RetryAfter)

	status, code = http.StatusFound, ""
	body, err = c.Stream(context.Background(), call)
	assert.Nil(t, body, "a redirect opens no stream")
	se = nil
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusFound, se.Status)

	status = http.StatusBadGateway
	body, err = c.Stream(context.Background(), call)
	assert.Nil(t, body)
	assert.ErrorIs(t, err, ErrUnavailable, "a 5xx is an outage, not a refusal")
	assert.ErrorContains(t, err, "answered 502")

	body, err = New("llm", "http://127.0.0.1:1", nil).Stream(context.Background(), call)
	assert.Nil(t, body)
	assert.ErrorIs(t, err, ErrUnavailable, "a refused connection")
}

func TestStreamWaitsForHeadersOnlyUnderItsTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	body, err := New("llm", srv.URL, nil).Stream(context.Background(), Call{Method: http.MethodPost, Path: "/s", Caller: Workload, Timeout: 50 * time.Millisecond})
	assert.Nil(t, body)
	assert.ErrorIs(t, err, ErrUnavailable, "no headers within the call timeout")
}

func TestServerError_AnswerBody_KeepsItsErrorCodeAndStaysUnavailable(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"a problem body", `{"errorCode":"PACK_UNAVAILABLE"}`, "PACK_UNAVAILABLE"},
		{"the older code member", `{"code":"OLD_CODE"}`, "OLD_CODE"},
		{"a body that is not a problem", `upstream down`, ""},
		{"no body", ``, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := New("llm", srv.URL, nil)
			_, streamErr := c.Stream(context.Background(), Call{Method: http.MethodPost, Path: "/s", Timeout: time.Second})
			answers := []struct {
				name string
				err  error
			}{
				{"Do", c.Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second})},
				{"Stream", streamErr},
			}

			for _, a := range answers {
				require.ErrorIs(t, a.err, ErrUnavailable, a.name)
				var ue *UnavailableError
				require.ErrorAs(t, a.err, &ue, a.name)
				assert.Equal(t, tc.want, ue.Code, a.name)
				assert.Equal(t, http.StatusServiceUnavailable, ue.Status, a.name)
				var se *StatusError
				assert.False(t, errors.As(a.err, &se), "%s: a 5xx stays an outage, not a refusal", a.name)
				assert.Contains(t, a.err.Error(), "llm answered 503", a.name)
			}
		})
	}
}

func TestRetryAfterOfARefusalIsReadInSeconds(t *testing.T) {
	for header, want := range map[string]time.Duration{"7": 7 * time.Second, "0": 0, "soon": 0, "": 0} {
		t.Run(header, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", header)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer srv.Close()

			err := New("catalog", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second})

			var se *StatusError
			require.ErrorAs(t, err, &se)
			assert.Equal(t, want, se.RetryAfter)
		})
	}
}
