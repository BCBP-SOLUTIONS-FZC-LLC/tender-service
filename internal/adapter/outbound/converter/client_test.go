package converter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var pdfBody = []byte("%PDF-1.7 converted")

func TestConvert(t *testing.T) {
	tests := []struct {
		name    string
		format  string
		body    int
		handler func(t *testing.T, release <-chan struct{}) http.HandlerFunc
		wantErr error
		check   func(t *testing.T, out []byte)
	}{
		{name: "pdf sends no profile", format: commercial.FormatPDF, handler: func(t *testing.T, _ <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, route, r.URL.Path)
				require.NoError(t, r.ParseMultipartForm(1<<20))
				assert.Empty(t, r.MultipartForm.Value["pdfa"])
				f, h, err := r.FormFile("files")
				require.NoError(t, err)
				_ = f.Close()
				assert.Equal(t, "in.docx", h.Filename)
				_, _ = w.Write(pdfBody)
			}
		}, check: func(t *testing.T, out []byte) { assert.Equal(t, pdfBody, out) }},
		{name: "pdf_a asks for the profile", format: commercial.FormatPDFA, handler: func(t *testing.T, _ <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, r.ParseMultipartForm(1<<20))
				assert.Equal(t, []string{"PDF/A-2b"}, r.MultipartForm.Value["pdfa"])
				_, _ = w.Write(pdfBody)
			}
		}},
		{name: "residual findings fail validation", format: commercial.FormatPDFA, wantErr: portcomm.ErrConversionInvalid, handler: func(*testing.T, <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(residualHeader, "3")
				_, _ = w.Write(pdfBody)
			}
		}},
		{name: "zero residual passes", format: commercial.FormatPDFA, handler: func(*testing.T, <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(residualHeader, "0")
				_, _ = w.Write(pdfBody)
			}
		}},
		{name: "an unreadable residual count still fails", format: commercial.FormatPDFA, wantErr: portcomm.ErrConversionInvalid, handler: func(*testing.T, <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(residualHeader, "x")
				_, _ = w.Write(pdfBody)
			}
		}},
		{name: "unprocessable file", format: commercial.FormatPDF, wantErr: portcomm.ErrConversionFailed, handler: status(http.StatusUnprocessableEntity)},
		{name: "converter error on the file", format: commercial.FormatPDF, wantErr: portcomm.ErrConversionFailed, handler: status(http.StatusInternalServerError)},
		{name: "gateway timeout", format: commercial.FormatPDF, wantErr: portcomm.ErrConversionTimeout, handler: status(http.StatusGatewayTimeout)},
		{name: "converter unavailable", format: commercial.FormatPDF, wantErr: portcomm.ErrConverterUnavailable, handler: status(http.StatusServiceUnavailable)},
		{name: "answer is not a PDF", format: commercial.FormatPDF, wantErr: portcomm.ErrConversionFailed, handler: func(*testing.T, <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }
		}},
		{name: "answer cut short", format: commercial.FormatPDF, wantErr: portcomm.ErrConverterUnavailable, handler: func(*testing.T, <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				_, _ = w.Write(pdfBody)
			}
		}},
		{name: "oversize input is not sent", format: commercial.FormatPDF, body: 11, wantErr: portcomm.ErrConversionTooLarge, handler: func(t *testing.T, _ <-chan struct{}) http.HandlerFunc {
			return func(http.ResponseWriter, *http.Request) { t.Error("the converter must not be called") }
		}},
		{name: "time limit of one file", format: commercial.FormatPDF, wantErr: portcomm.ErrConversionTimeout, handler: func(_ *testing.T, release <-chan struct{}) http.HandlerFunc {
			return func(_ http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(tt.handler(t, release))
			defer srv.Close()
			defer close(release)
			timeout := time.Minute
			if tt.wantErr == portcomm.ErrConversionTimeout && tt.name == "time limit of one file" {
				timeout = 50 * time.Millisecond
			}
			c := New(srv.URL+"/", srv.Client(), 10, timeout)
			body := make([]byte, max(tt.body, 3))
			out, err := c.Convert(context.Background(), "in.docx", body, tt.format)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.check != nil {
				tt.check(t, out)
			}
		})
	}
}

func status(code int) func(*testing.T, <-chan struct{}) http.HandlerFunc {
	return func(*testing.T, <-chan struct{}) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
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
