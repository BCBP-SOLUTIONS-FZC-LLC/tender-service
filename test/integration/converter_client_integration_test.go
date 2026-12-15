//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/converter"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

func TestConverterAgainstGotenberg(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "gotenberg/gotenberg:9.14.0@sha256:8edd96f0388e01c5f6b1ea84fe53d5f98abcd68a444030260004551f84433cf9",
			ExposedPorts: []string{"3000/tcp"},
			WaitingFor:   wait.ForHTTP("/health").WithPort("3000/tcp").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.PortEndpoint(ctx, "3000/tcp", "http")
	require.NoError(t, err)

	client := converter.New(base, nil, 1<<20, 2*time.Minute)
	for _, format := range []string{commercial.FormatPDF, commercial.FormatPDFA} {
		out, err := client.Convert(ctx, "note.txt", []byte("A submission note.\n"), format)
		require.NoError(t, err, format)
		assert.True(t, commercial.IsPDF(out), format)
	}

	// A pdf_a result passes the converter's own PDF/A-2b validation (LLD §7.4.26 step 4).
	pdfa, err := client.Convert(ctx, "note.txt", []byte("A submission note.\n"), commercial.FormatPDFA)
	require.NoError(t, err)
	verdict := convValidate(t, base, pdfa)
	assert.True(t, verdict.Compliant, "violations: %v", verdict.Violations)

	// A PDF input under pdf_a goes through the pipe and is validated as well.
	again, err := client.Convert(ctx, "in.pdf", pdfa, commercial.FormatPDFA)
	require.NoError(t, err)
	assert.True(t, convValidate(t, base, again).Compliant)
}

type convertConverterVerdict struct {
	Compliant  bool              `json:"compliant"`
	Violations []json.RawMessage `json:"violations"`
}

// convValidate asks Gotenberg itself whether a PDF is PDF/A-2b.
func convValidate(t *testing.T, base string, pdf []byte) convertConverterVerdict {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("files", "check.pdf")
	require.NoError(t, err)
	_, err = part.Write(pdf)
	require.NoError(t, err)
	require.NoError(t, w.WriteField("profile", "PDF/A-2b"))
	require.NoError(t, w.Close())
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/forms/pdf/validate", &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out map[string]convertConverterVerdict
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.Contains(t, out, "check.pdf")
	return out["check.pdf"]
}
