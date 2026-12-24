package converter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var pdfBody = []byte("%PDF-1.7 converted")

// fake is a Gotenberg 9 stand-in that records the routes it was called on and answers each route with its handler.
type fake struct {
	mu       sync.Mutex
	paths    []string
	handlers map[string]http.HandlerFunc
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Path)
	f.mu.Unlock()
	h, ok := f.handlers[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

func (f *fake) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func answer(residual string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if residual != "" {
			w.Header().Set(residualHeader, residual)
		}
		_, _ = w.Write(pdfBody)
	}
}

func verdict(compliant bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{validatedName: map[string]any{"profile": "PDF/A-2b", "compliant": compliant, "violations": []string{}}})
	}
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func TestConvert(t *testing.T) {
	docx := []byte("docx")
	pdfIn := []byte("%PDF-1.4 in")
	tests := []struct {
		name      string
		format    string
		in        []byte
		handlers  map[string]http.HandlerFunc
		wantErr   error
		wantPaths []string
		want      []byte
	}{
		{name: "pdf rule sends no stage and is not validated", format: commercial.FormatPDF, in: docx, wantPaths: []string{convertRoute}, want: pdfBody,
			handlers: map[string]http.HandlerFunc{convertRoute: func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, r.ParseMultipartForm(1<<20))
				assert.Empty(t, r.MultipartForm.Value["stages"])
				assert.Empty(t, r.MultipartForm.Value["pdfa"])
				f, h, err := r.FormFile("files")
				require.NoError(t, err)
				_ = f.Close()
				assert.Equal(t, "in.docx", h.Filename)
				_, _ = w.Write(pdfBody)
			}}},
		{name: "pdf rule leaves a PDF as it is", format: commercial.FormatPDF, in: pdfIn, want: pdfIn},
		{name: "pdf_a converts with the remediate stage then validates", format: commercial.FormatPDFA, in: docx, want: pdfBody, wantPaths: []string{convertRoute, validateRoute},
			handlers: map[string]http.HandlerFunc{
				convertRoute: func(w http.ResponseWriter, r *http.Request) {
					require.NoError(t, r.ParseMultipartForm(1<<20))
					assert.Equal(t, []string{`[{"op":"remediate","profile":"PDF/A-2b"}]`}, r.MultipartForm.Value["stages"])
					assert.Empty(t, r.MultipartForm.Value["pdfa"])
					answer("0")(w, r)
				},
				validateRoute: func(w http.ResponseWriter, r *http.Request) {
					require.NoError(t, r.ParseMultipartForm(1<<20))
					assert.Equal(t, []string{"PDF/A-2b"}, r.MultipartForm.Value["profile"])
					f, h, err := r.FormFile("files")
					require.NoError(t, err)
					_ = f.Close()
					assert.Equal(t, validatedName, h.Filename)
					verdict(true)(w, r)
				},
			}},
		{name: "pdf_a PDF input goes through the pipe", format: commercial.FormatPDFA, in: pdfIn, want: pdfBody, wantPaths: []string{pipeRoute, validateRoute},
			handlers: map[string]http.HandlerFunc{
				pipeRoute: func(w http.ResponseWriter, r *http.Request) {
					require.NoError(t, r.ParseMultipartForm(1<<20))
					assert.Equal(t, []string{`[{"op":"remediate","profile":"PDF/A-2b"}]`}, r.MultipartForm.Value["stages"])
					answer("0")(w, r)
				},
				validateRoute: verdict(true),
			}},
		{name: "a missing residual header counts as none", format: commercial.FormatPDFA, in: docx, want: pdfBody, wantPaths: []string{convertRoute, validateRoute},
			handlers: map[string]http.HandlerFunc{convertRoute: answer(""), validateRoute: verdict(true)}},
		{name: "residual violations fail validation without a validate call", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConversionInvalid, wantPaths: []string{convertRoute},
			handlers: map[string]http.HandlerFunc{convertRoute: answer("3")}},
		{name: "an unreadable residual count fails", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConversionInvalid, wantPaths: []string{convertRoute},
			handlers: map[string]http.HandlerFunc{convertRoute: answer("x")}},
		{name: "a non compliant verdict fails validation", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConversionInvalid, wantPaths: []string{convertRoute, validateRoute},
			handlers: map[string]http.HandlerFunc{convertRoute: answer("0"), validateRoute: verdict(false)}},
		{name: "unprocessable file", format: commercial.FormatPDF, in: docx, wantErr: portcomm.ErrConversionFailed, handlers: map[string]http.HandlerFunc{convertRoute: status(http.StatusUnprocessableEntity)}},
		{name: "converter error on the file", format: commercial.FormatPDF, in: docx, wantErr: portcomm.ErrConversionFailed, handlers: map[string]http.HandlerFunc{convertRoute: status(http.StatusInternalServerError)}},
		{name: "gateway timeout", format: commercial.FormatPDF, in: docx, wantErr: portcomm.ErrConversionTimeout, handlers: map[string]http.HandlerFunc{convertRoute: status(http.StatusGatewayTimeout)}},
		{name: "converter unavailable", format: commercial.FormatPDF, in: docx, wantErr: portcomm.ErrConverterUnavailable, handlers: map[string]http.HandlerFunc{convertRoute: status(http.StatusServiceUnavailable)}},
		{name: "answer is not a PDF", format: commercial.FormatPDF, in: docx, wantErr: portcomm.ErrConversionFailed,
			handlers: map[string]http.HandlerFunc{convertRoute: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }}},
		{name: "answer cut short", format: commercial.FormatPDF, in: docx, wantErr: portcomm.ErrConverterUnavailable,
			handlers: map[string]http.HandlerFunc{convertRoute: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				_, _ = w.Write(pdfBody)
			}}},
		{name: "validate answer is not JSON", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConverterUnavailable,
			handlers: map[string]http.HandlerFunc{convertRoute: answer("0"), validateRoute: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("nope")) }}},
		{name: "validate answer lacks the file", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConverterUnavailable,
			handlers: map[string]http.HandlerFunc{convertRoute: answer("0"), validateRoute: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }}},
		{name: "validate route unavailable", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConverterUnavailable,
			handlers: map[string]http.HandlerFunc{convertRoute: answer("0"), validateRoute: status(http.StatusBadGateway)}},
		{name: "validate route refuses the file", format: commercial.FormatPDFA, in: docx, wantErr: portcomm.ErrConversionFailed,
			handlers: map[string]http.HandlerFunc{convertRoute: answer("0"), validateRoute: status(http.StatusBadRequest)}},
		{name: "pipe unavailable", format: commercial.FormatPDFA, in: pdfIn, wantErr: portcomm.ErrConverterUnavailable, handlers: map[string]http.HandlerFunc{pipeRoute: status(http.StatusServiceUnavailable)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake{handlers: tt.handlers}
			srv := httptest.NewServer(f)
			defer srv.Close()
			c := New(srv.URL+"/", srv.Client(), 1<<20, time.Minute)
			out, err := c.Convert(context.Background(), "in.docx", tt.in, tt.format)
			if tt.wantPaths != nil {
				assert.Equal(t, tt.wantPaths, f.called())
			}
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, out)
		})
	}
}

// cvMetrics records the answers the client counted as unmapped.
type cvMetrics struct {
	mu   sync.Mutex
	seen [][2]string
}

func (m *cvMetrics) PeerUnmapped(dependency, code string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen = append(m.seen, [2]string{dependency, code})
}

func TestConvertCountsAnAnswerNoMappingCoversUnderTheConverterDependency(t *testing.T) {
	f := &fake{handlers: map[string]http.HandlerFunc{
		convertRoute: status(http.StatusServiceUnavailable),
	}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	m := &cvMetrics{}

	_, err := New(srv.URL, nil, 1<<20, time.Minute).WithMetrics(m).Convert(context.Background(), "a.docx", []byte("docx"), commercial.FormatPDF)

	require.ErrorIs(t, err, portcomm.ErrConverterUnavailable)
	assert.Equal(t, [][2]string{{"converter", "503"}}, m.seen)
}

// cvCalls records the dependency metric's labels beside the unmapped answers.
type cvCalls struct {
	cvMetrics
	calls []string
}

func (m *cvCalls) DependencyRequest(dependency, operation, outcome string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, dependency+" "+operation+" "+outcome)
}

func TestConvertRecordsItsRequestsOnTheDependencyMetric(t *testing.T) {
	f := &fake{handlers: map[string]http.HandlerFunc{convertRoute: status(http.StatusBadRequest)}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	m := &cvCalls{}

	_, err := New(srv.URL, nil, 1<<20, time.Minute).WithMetrics(m).Convert(context.Background(), "a.docx", []byte("docx"), commercial.FormatPDF)

	require.ErrorIs(t, err, portcomm.ErrConversionFailed)
	assert.Equal(t, []string{"converter convert failure"}, m.calls)
}

func TestConvertOversizeIsNotSent(t *testing.T) {
	f := &fake{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	_, err := New(srv.URL, srv.Client(), 10, time.Minute).Convert(context.Background(), "in.docx", make([]byte, 11), commercial.FormatPDF)
	assert.ErrorIs(t, err, portcomm.ErrConversionTooLarge)
	assert.Empty(t, f.called())
}

func TestConvertAnswerSizeLimit(t *testing.T) {
	cases := []struct {
		name  string
		limit int64
		want  error
	}{
		{name: "an answer of exactly the limit is kept", limit: int64(len(pdfBody))},
		{name: "an answer one byte over the limit is refused, not cut", limit: int64(len(pdfBody)) - 1, want: portcomm.ErrConversionFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(&fake{handlers: map[string]http.HandlerFunc{convertRoute: answer("")}})
			defer srv.Close()
			c := New(srv.URL, srv.Client(), 1<<20, time.Minute)
			c.maxAnswer = tc.limit

			out, err := c.Convert(context.Background(), "in.docx", []byte("docx"), commercial.FormatPDF)

			if tc.want == nil {
				require.NoError(t, err)
				assert.Equal(t, pdfBody, out)
				return
			}
			assert.ErrorIs(t, err, tc.want)
			assert.ErrorContains(t, err, "the answer is over the size limit")
			assert.Nil(t, out)
		})
	}
}

func TestConvertTimeLimit(t *testing.T) {
	for _, format := range []string{commercial.FormatPDF, commercial.FormatPDFA} {
		t.Run(format, func(t *testing.T) {
			release := make(chan struct{})
			slow := func(_ http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}
			srv := httptest.NewServer(&fake{handlers: map[string]http.HandlerFunc{convertRoute: slow}})
			defer srv.Close()
			defer close(release)
			_, err := New(srv.URL, srv.Client(), 10, 50*time.Millisecond).Convert(context.Background(), "in.docx", []byte("abc"), format)
			assert.ErrorIs(t, err, portcomm.ErrConversionTimeout)
		})
	}
}

func TestConvertValidateTimeLimit(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(&fake{handlers: map[string]http.HandlerFunc{
		convertRoute: answer("0"),
		validateRoute: func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		},
	}})
	defer srv.Close()
	defer close(release)
	_, err := New(srv.URL, srv.Client(), 10, 50*time.Millisecond).Convert(context.Background(), "in.docx", []byte("abc"), commercial.FormatPDFA)
	assert.ErrorIs(t, err, portcomm.ErrConversionTimeout)
}

func TestConvertUnreachable(t *testing.T) {
	c := New("http://127.0.0.1:1", nil, 10, time.Minute)
	_, err := c.Convert(context.Background(), "in.docx", []byte("abc"), commercial.FormatPDF)
	assert.ErrorIs(t, err, portcomm.ErrConverterUnavailable)

	_, err = New("http://bad host", nil, 10, time.Minute).Convert(context.Background(), "in.docx", []byte("abc"), commercial.FormatPDF)
	assert.Error(t, err, "an address that is not a URL")
}

func TestSafeName(t *testing.T) {
	assert.Equal(t, `a_b_c_.docx`, safeName("a\"b/c\n.docx"))
}
