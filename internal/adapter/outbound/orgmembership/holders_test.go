package orgmembership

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

var _ port.RoleHolders = (*Departments)(nil)

func TestHoldersReadsEveryPageOfTheRolesMembers(t *testing.T) {
	tenant, role := uuid.New(), uuid.New()
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/members", r.URL.Path)
		assert.Equal(t, role.String(), r.URL.Query().Get("role_id"))
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		switch r.URL.Query().Get("cursor") {
		case "":
			_, _ = w.Write([]byte(`{"items":[{"user_id":"` + a.String() + `"},{"user_id":"` + b.String() + `"}],"next_cursor":"p2"}`))
		case "p2":
			_, _ = w.Write([]byte(`{"items":[{"user_id":"` + c.String() + `"}],"next_cursor":null}`))
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
		}
	}))
	defer srv.Close()
	d := NewDepartments(peer.New("org-membership", srv.URL, nil), nil, time.Second)
	got, err := d.Holders(context.Background(), tenant, role)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a, b, c}, got)
}

func TestHoldersAnswersAnyFailureAsAnError(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			defer srv.Close()
			d := NewDepartments(peer.New("org-membership", srv.URL, nil), nil, time.Second)
			got, err := d.Holders(context.Background(), uuid.New(), uuid.New())
			assert.Error(t, err, "the caller adds no holder on any failure (§16.4 rule 3)")
			assert.Nil(t, got)
		})
	}
}

func TestHoldersStopsAtThePageBound(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"items":[{"user_id":"` + uuid.NewString() + `"}],"next_cursor":"again"}`))
	}))
	defer srv.Close()
	d := NewDepartments(peer.New("org-membership", srv.URL, nil), nil, time.Second)
	_, err := d.Holders(context.Background(), uuid.New(), uuid.New())
	assert.Error(t, err, "a cursor that never ends is an error, not an endless read")
	assert.Equal(t, holderPages, calls)
}
