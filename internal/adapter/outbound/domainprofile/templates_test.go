package domainprofile

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
)

func TestTemplateFileReadsTheVersionsBytes(t *testing.T) {
	tenant := uuid.New()
	// A template is larger than any JSON answer of a peer.
	want := bytes.Repeat([]byte("word"), 2<<20)
	var path, caller string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, caller = r.URL.EscapedPath(), r.Header.Get("x-user-id")
		_, _ = w.Write(want)
	}))
	defer srv.Close()

	got, err := NewTemplates(peer.New("domain-profile", srv.URL, nil), 10*time.Second).TemplateFile(context.Background(), tenant, "letter/head", "3")

	require.NoError(t, err)
	assert.Len(t, got, len(want))
	assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/domains/tender/rendering-templates/letter%2Fhead/versions/3/content", path)
	assert.Equal(t, "iam-system", caller)
}

func TestTemplateFileAnswersAFailedRead(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))

		_, err := NewTemplates(peer.New("domain-profile", srv.URL, nil), 10*time.Second).TemplateFile(context.Background(), uuid.New(), "letter", "3")

		assert.Error(t, err, status)
		srv.Close()
	}
}
