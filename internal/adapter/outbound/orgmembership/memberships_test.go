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
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestInAnyAsksDepartmentByDepartmentUntilOneHoldsThePerson(t *testing.T) {
	tenant, user, roads, rail, water := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	cases := []struct {
		name    string
		answers map[uuid.UUID]string
		asked   []uuid.UUID
		want    bool
	}{
		{name: "a member of the second department", want: true, asked: []uuid.UUID{roads, rail}, answers: map[uuid.UUID]string{
			roads: `{"eligible":false,"reason":"not_in_department"}`, rail: `{"eligible":true,"role_level":"preparator"}`}},
		{name: "a member of none", asked: []uuid.UUID{roads, rail, water}, answers: map[uuid.UUID]string{
			roads: `{"eligible":false,"reason":"not_in_department"}`, rail: `{"eligible":false,"reason":"department_not_active"}`,
			water: `{"eligible":false,"reason":"not_in_department"}`}},
		{name: "no member of the tenant", asked: []uuid.UUID{roads}, answers: map[uuid.UUID]string{roads: `{"eligible":false,"reason":"not_member"}`}},
		{name: "a member who is not active", asked: []uuid.UUID{roads}, answers: map[uuid.UUID]string{roads: `{"eligible":false,"reason":"member_not_active"}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var asked []uuid.UUID
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/members/"+user.String()+"/eligibility", r.URL.Path)
				assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
				assert.Equal(t, "preparator", r.URL.Query().Get("required_level"))
				department := uuid.MustParse(r.URL.Query().Get("department_id"))
				asked = append(asked, department)
				_, _ = w.Write([]byte(tc.answers[department]))
			}))
			d := NewDepartments(peer.New("org_membership", srv.URL, nil), mapCache(t), time.Minute)

			got, err := d.InAny(context.Background(), tenant, user, []uuid.UUID{roads, rail, water})

			srv.Close()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.asked, asked)
		})
	}
}

func TestInAnyAnswersAFailedRead(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		unmapped int
		want     errcode.Code
	}{
		{name: "an outage", status: http.StatusServiceUnavailable, want: errcode.DepartmentsUnavailable},
		{name: "a refusal that is not mapped", status: http.StatusForbidden, unmapped: 1, want: errcode.InternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			m.EXPECT().PeerUnmapped("org_membership", gomock.Any()).Times(tc.unmapped)
			d := NewDepartments(peer.New("org_membership", srv.URL, nil, peer.WithMetrics(m)), mapCache(t), time.Minute)

			_, err := d.InAny(context.Background(), uuid.New(), uuid.New(), []uuid.UUID{uuid.New()})

			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, e.Code)
		})
	}
}
