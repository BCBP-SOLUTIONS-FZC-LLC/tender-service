package converter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

const (
	convertRoute  = "/forms/libreoffice/convert"
	pipeRoute     = "/forms/pdf/pipe"
	validateRoute = "/forms/pdf/validate"
	validatedName = "converted.pdf"
	// pdfaProfile is the PDF/A level every pdf_a rule asks for (LLD §2.13.9 item 8).
	pdfaProfile = "PDF/A-2b"
	// stages is the Gotenberg 9 post-processing of a pdf_a rule.
	stages = `[{"op":"remediate","profile":"PDF/A-2b"}]`
	// residualHeader is set by a converter that validates its output and finds a rule it could not fix.
	residualHeader = "Gotenberg-Remediation-Residual"
	maxAnswer      = 4 << 30
)

// Client converts a file through the converter pod (LLD §7.4.26 step 4).
type Client struct {
	base     string
	http     *http.Client
	maxBytes int64
	// maxAnswer is maxAnswer; a test lowers it.
	maxAnswer int64
	timeout   time.Duration
	metrics   peer.Metrics
	recorder  peer.Recorder
}

// dependency is the converter's `dependency` value (LLD §13.1).
const dependency = "converter"

type nopMetrics struct{}

func (nopMetrics) PeerUnmapped(string, string) {}

// New builds a client of the converter at base. maxBytes is PACKAGE_CONVERSION_MAX_BYTES and timeout
// PACKAGE_CONVERSION_TIMEOUT, the time one file may take.
func New(base string, hc *http.Client, maxBytes int64, timeout time.Duration) *Client {
	if hc == nil {
		hc = &http.Client{}
	}
	return &Client{base: strings.TrimRight(base, "/"), http: hc, maxBytes: maxBytes, maxAnswer: maxAnswer, timeout: timeout, metrics: nopMetrics{}}
}

// WithMetrics sets where the client counts the answers no mapping covers, under the converter dependency, and records
// its calls when m is a peer.Recorder (LLD §13.1).
func (c *Client) WithMetrics(m peer.Metrics) *Client {
	c.metrics = m
	c.recorder, _ = m.(peer.Recorder)
	return c
}

// record puts one request on the dependency metric. A refusal of the file is a failure; a converter that did not answer,
// or ran out of the file's time, is an error.
func (c *Client) record(path string, started time.Time, err error) {
	if c.recorder == nil {
		return
	}
	outcome := "success"
	switch {
	case errors.Is(err, portcomm.ErrConversionFailed):
		outcome = "failure"
	case err != nil:
		outcome = "error"
	}
	operation := "convert"
	if path == validateRoute {
		operation = "validate"
	}
	c.recorder.DependencyRequest(dependency, operation, outcome, time.Since(started))
}

var _ portcomm.Converter = (*Client)(nil)

// Convert answers the PDF of the file, PDF/A-2b when format is pdf_a. A pdf_a file is converted with the remediate stage
// and the result is validated against PDF/A-2b; a residual violation or a non compliant verdict is ErrConversionInvalid
// (LLD §2.13.9 item 8, §7.4.26 step 4). A file over the size limit is refused before it is sent. A refusal of the file is
// ErrConversionFailed, ErrConversionTooLarge, ErrConversionTimeout or ErrConversionInvalid; any other error is a converter
// that did not answer.
func (c *Client) Convert(ctx context.Context, name string, body []byte, format string) ([]byte, error) {
	if int64(len(body)) > c.maxBytes {
		return nil, portcomm.ErrConversionTooLarge
	}
	pdfIn := commercial.IsPDF(body)
	if pdfIn && format != commercial.FormatPDFA {
		return body, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	path, fields := convertRoute, map[string]string(nil)
	if pdfIn {
		path = pipeRoute
	}
	if format == commercial.FormatPDFA {
		fields = map[string]string{"stages": stages}
	}
	out, header, err := c.post(ctx, path, name, body, fields)
	if err != nil {
		return nil, err
	}
	if !commercial.IsPDF(out) {
		return nil, fmt.Errorf("%w: the answer is not a PDF", portcomm.ErrConversionFailed)
	}
	if format != commercial.FormatPDFA {
		return out, nil
	}
	if v := header.Get(residualHeader); v != "" && v != "0" {
		return nil, fmt.Errorf("%w: %d residual findings", portcomm.ErrConversionInvalid, atoi(v))
	}
	if err := c.validate(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// validate asks the converter to check the PDF against PDF/A-2b.
func (c *Client) validate(ctx context.Context, pdf []byte) error {
	out, _, err := c.post(ctx, validateRoute, validatedName, pdf, map[string]string{"profile": pdfaProfile})
	if err != nil {
		return err
	}
	var verdicts map[string]struct {
		Compliant bool `json:"compliant"`
	}
	if err := json.Unmarshal(out, &verdicts); err != nil {
		return fmt.Errorf("%w: the validation answer is unreadable: %w", portcomm.ErrConverterUnavailable, err)
	}
	v, ok := verdicts[validatedName]
	if !ok {
		return fmt.Errorf("%w: the validation answer lacks the file", portcomm.ErrConverterUnavailable)
	}
	if !v.Compliant {
		return fmt.Errorf("%w: the file is not PDF/A-2b", portcomm.ErrConversionInvalid)
	}
	return nil
}

// post sends one multipart request and answers the body and headers of a 200.
func (c *Client) post(ctx context.Context, path, name string, body []byte, fields map[string]string) (_ []byte, _ http.Header, err error) {
	defer func(started time.Time) { c.record(path, started, err) }(time.Now())
	payload, contentType := form(name, body, fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, payload)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, c.transport(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusGatewayTimeout, http.StatusRequestTimeout:
		return nil, nil, portcomm.ErrConversionTimeout
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusInternalServerError:
		return nil, nil, fmt.Errorf("%w: status %d", portcomm.ErrConversionFailed, resp.StatusCode)
	default:
		c.metrics.PeerUnmapped(dependency, strconv.Itoa(resp.StatusCode))
		return nil, nil, fmt.Errorf("%w: status %d", portcomm.ErrConverterUnavailable, resp.StatusCode)
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, c.maxAnswer+1))
	if err != nil {
		return nil, nil, c.transport(ctx, err)
	}
	if int64(len(out)) > c.maxAnswer {
		return nil, nil, fmt.Errorf("%w: the answer is over the size limit", portcomm.ErrConversionFailed)
	}
	return out, resp.Header, nil
}

// transport tells the time limit of one file from a converter that is down.
func (c *Client) transport(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return portcomm.ErrConversionTimeout
	}
	return fmt.Errorf("%w: %w", portcomm.ErrConverterUnavailable, err)
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 1
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// form is the multipart request. Writes to a buffer do not fail.
func form(name string, body []byte, fields map[string]string) (*bytes.Buffer, string) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename=%q`, safeName(name)))
	h.Set("Content-Type", "application/octet-stream")
	part, _ := w.CreatePart(h)
	_, _ = part.Write(body)
	for k, v := range fields {
		_ = w.WriteField(k, v)
	}
	_ = w.Close()
	return &buf, w.FormDataContentType()
}

// safeName keeps the extension the converter chooses its reader by and nothing the form could be confused by.
func safeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '"' || r == '\\' || r == '/' || r < 0x20 {
			r = '_'
		}
		b.WriteRune(r)
	}
	return b.String()
}
