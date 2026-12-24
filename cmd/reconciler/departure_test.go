package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// depCalls is a peer that answers every call with one status and keeps what was asked.
type depCalls struct {
	mu     sync.Mutex
	status int
	calls  []string
}

func (p *depCalls) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, r.Method+" "+r.URL.Path)
	w.WriteHeader(p.status)
}

func (p *depCalls) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.calls...)
}

type depLog struct {
	port.Logger
	fields []map[string]any
}

func (l *depLog) Info(_ string, fields map[string]any) { l.fields = append(l.fields, fields) }

func depRun(t *testing.T, mailURL string, log port.Logger, tenant uuid.UUID) error {
	t.Helper()
	others := httptest.NewServer(&depCalls{status: http.StatusNoContent})
	t.Cleanup(others.Close)
	peers := map[string]config.Peer{"EMAIL_INGESTION": {BaseURL: mailURL, Timeouts: map[string]time.Duration{"": 10 * time.Second}}}
	for _, name := range []string{"DOMAIN_PROFILE", "COMPANY_RECORDS", "TENDER_REPORTING"} {
		peers[name] = config.Peer{BaseURL: others.URL, Timeouts: map[string]time.Duration{"": 10 * time.Second, "DELETE": 10 * time.Second}}
	}
	for _, d := range departureDeleters(&config.Config{Peers: peers}, port.NopMetrics{}, log) {
		if err := d.DeleteTenantData(context.Background(), tenant); err != nil {
			return err
		}
	}
	return nil
}

// §19.6 destruction step 2.
func TestDepartureDeletersDeleteTheMailRecordsWhereTheIntakeServiceIsDeployed(t *testing.T) {
	mail := &depCalls{status: http.StatusNoContent}
	srv := httptest.NewServer(mail)
	t.Cleanup(srv.Close)
	tenant := uuid.New()

	require.NoError(t, depRun(t, srv.URL, &depLog{}, tenant))
	assert.Equal(t, []string{"DELETE /api/v1/internal/tenants/" + tenant.String() + "/records"}, mail.seen())

	mail.mu.Lock()
	mail.status = http.StatusAccepted
	mail.mu.Unlock()
	assert.Error(t, depRun(t, srv.URL, &depLog{}, tenant), "only 204 says the records are gone, so the step is run again")
}

func TestDepartureDeletersRecordTheMailDeleteAsNotApplicableWithoutTheIntakeService(t *testing.T) {
	log, tenant := &depLog{}, uuid.New()

	require.NoError(t, depRun(t, "", log, tenant), "the departure goes on to the key destruction")

	require.Len(t, log.fields, 1)
	assert.Equal(t, tenant.String(), log.fields[0]["tenant_id"])
	assert.Equal(t, "not_applicable", log.fields[0]["outcome"])
}
