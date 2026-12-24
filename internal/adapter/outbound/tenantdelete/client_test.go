package tenantdelete

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type seen struct {
	method, path, tenantHeader, user, roles string
}

func fake(t *testing.T, status int, got *seen) *peer.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = seen{r.Method, r.URL.Path, r.Header.Get("x-tenant-id"), r.Header.Get("x-user-id"), r.Header.Get("x-tenant-roles")}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		if status >= 400 {
			_, _ = w.Write([]byte(`{"errorCode":"X"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return peer.New("peer", srv.URL, nil)
}

func TestDeleteTenantDataCallsTheRouteWithTheSystemCallerHeaders(t *testing.T) {
	tenant := uuid.New()
	for _, suffix := range []string{DomainProfileOverrides, CompanyRecordsRecords, ReportingReadModel, MailRecords} {
		var got seen
		c := New(fake(t, http.StatusNoContent, &got), suffix, time.Second, false)
		require.NoError(t, c.DeleteTenantData(context.Background(), tenant), suffix)
		assert.Equal(t, seen{http.MethodDelete, "/api/v1/internal/tenants/" + tenant.String() + suffix, tenant.String(), "iam-system", "iam-system"}, got)
	}
}

type infoLog struct {
	port.Logger
	fields []map[string]any
}

func (l *infoLog) Info(_ string, fields map[string]any) { l.fields = append(l.fields, fields) }

func TestAPeerThatIsNotDeployedIsRecordedAsNotApplicable(t *testing.T) {
	log, tenant := &infoLog{}, uuid.New()

	require.NoError(t, NotDeployed{Peer: "email-ingestion", Log: log}.DeleteTenantData(context.Background(), tenant))

	assert.Equal(t, []map[string]any{{"tenant_id": tenant.String(), "peer": "email-ingestion", "outcome": "not_applicable"}}, log.fields)
}

func TestDeleteTenantDataIsDoneOnlyOn204(t *testing.T) {
	var got seen
	for _, status := range []int{http.StatusOK, http.StatusAccepted} {
		err := New(fake(t, status, &got), ReportingReadModel, time.Second, true).DeleteTenantData(context.Background(), uuid.New())
		assert.Error(t, err, "status %d does not say the data is gone (§19.6 destruction step 2)", status)
	}
}

func TestDeleteTenantDataTreatsAnAbsentTenantAsDoneOnlyWhereTheContractSaysSo(t *testing.T) {
	var got seen
	assert.NoError(t, New(fake(t, http.StatusNotFound, &got), DomainProfileOverrides, time.Second, true).DeleteTenantData(context.Background(), uuid.New()))
	assert.Error(t, New(fake(t, http.StatusNotFound, &got), CompanyRecordsRecords, time.Second, false).DeleteTenantData(context.Background(), uuid.New()))
}

func TestDeleteTenantDataFailsOnARefusalAndOnAnOutage(t *testing.T) {
	var got seen
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		err := New(fake(t, status, &got), ReportingReadModel, time.Second, false).DeleteTenantData(context.Background(), uuid.New())
		assert.Error(t, err, "status %d leaves the deletion for the next run", status)
	}
	refused := New(peer.New("peer", "http://127.0.0.1:1", nil), ReportingReadModel, time.Second, false)
	assert.Error(t, refused.DeleteTenantData(context.Background(), uuid.New()), "a peer that cannot be reached")
}
