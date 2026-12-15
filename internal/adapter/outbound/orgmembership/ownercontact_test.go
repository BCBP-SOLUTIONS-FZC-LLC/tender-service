package orgmembership

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
)

type ocFake struct {
	owners   []uuid.UUID
	users    string
	orgCode  int
	profCode int
	body     map[string]any
	gotUser  string
}

func (f *ocFake) clients(t *testing.T, tenant uuid.UUID) *OwnerContacts {
	t.Helper()
	org := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.gotUser = r.Header.Get("x-user-id")
		if r.URL.Path != "/api/v1/internal/tenants/"+tenant.String()+"/owner-contact" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if f.orgCode != 0 {
			w.WriteHeader(f.orgCode)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"owner_user_ids": f.owners})
	}))
	prof := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/users:notification-context" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&f.body)
		if f.profCode != 0 {
			w.WriteHeader(f.profCode)
			return
		}
		_, _ = w.Write([]byte(f.users))
	}))
	t.Cleanup(org.Close)
	t.Cleanup(prof.Close)
	return NewOwnerContacts(peer.New("org", org.URL, nil), peer.New("profile", prof.URL, nil), time.Second)
}

func TestOwnerEmailReadsTheOwnersThenTheirAddress(t *testing.T) {
	tenant, a, b := uuid.New(), uuid.MustParse("00000000-0000-0000-0000-00000000000a"), uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	f := &ocFake{owners: []uuid.UUID{b, a}, users: `{"users":[
		{"user_id":"` + b.String() + `","email":"b@example.com","status":"active"},
		{"user_id":"` + a.String() + `","email":null,"status":"active"}]}`}
	got, err := f.clients(t, tenant).OwnerEmail(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, "b@example.com", got, "the owner with no address is skipped")
	assert.Equal(t, "iam-system", f.gotUser)
	assert.Equal(t, tenant.String(), f.body["tenant_id"])
	assert.Len(t, f.body["user_ids"], 2)
}

func TestOwnerEmailPicksTheLeastUserIdWhenSeveralOwnersHaveAnAddress(t *testing.T) {
	tenant, a, b := uuid.New(), uuid.MustParse("00000000-0000-0000-0000-00000000000a"), uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	f := &ocFake{owners: []uuid.UUID{b, a}, users: `{"users":[
		{"user_id":"` + b.String() + `","email":"b@example.com","status":"active"},
		{"user_id":"` + a.String() + `","email":"a@example.com","status":"active"}]}`}
	got, err := f.clients(t, tenant).OwnerEmail(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, "a@example.com", got)
}

func TestOwnerEmailFailsWhenNoOwnerHasAnAddress(t *testing.T) {
	tenant, a := uuid.New(), uuid.New()
	for name, f := range map[string]*ocFake{
		"no owner":         {owners: nil},
		"a disabled owner": {owners: []uuid.UUID{a}, users: `{"users":[{"user_id":"` + a.String() + `","email":"a@example.com","status":"disabled"}]}`},
		"an unknown owner": {owners: []uuid.UUID{a}, users: `{"users":[]}`},
	} {
		_, err := f.clients(t, tenant).OwnerEmail(context.Background(), tenant)
		assert.ErrorIs(t, err, ErrNoOwnerAddress, name)
	}
}

func TestOwnerEmailFailsWhenAPeerFails(t *testing.T) {
	tenant, a := uuid.New(), uuid.New()
	_, err := (&ocFake{orgCode: http.StatusNotFound}).clients(t, tenant).OwnerEmail(context.Background(), tenant)
	assert.Error(t, err, "an unknown tenant")
	_, err = (&ocFake{owners: []uuid.UUID{a}, profCode: http.StatusServiceUnavailable}).clients(t, tenant).OwnerEmail(context.Background(), tenant)
	assert.Error(t, err, "User Profile down")
}
