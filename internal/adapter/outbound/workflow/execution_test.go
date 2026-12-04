package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func engine(t *testing.T, h http.HandlerFunc) *Execution {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewExecution(peer.New("workflow_execution", srv.URL, nil), time.Second, time.Second, time.Second)
}

func TestStart(t *testing.T) {
	tenant, tender, stage, starter := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	inst := uuid.New()
	base := time.Date(2026, 12, 20, 9, 0, 0, 123456789, time.UTC)
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/instances", r.URL.Path)
		assert.Equal(t, starter.String(), r.Header.Get("x-user-id"), "the person who started the Stage")
		assert.Equal(t, "stage-start-"+stage.String(), r.Header.Get("Idempotency-Key"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, tender.String(), body["subject_id"])
		assert.Equal(t, stage.String(), body["business_key"])
		assert.Equal(t, "2026-12-20T09:00:00.123456Z", body["base_date"], "cut to microseconds")
		assert.NotContains(t, body, "override_map")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + inst.String() + `","status":"RUNNING","record_version":1}`))
	})
	got, err := e.Start(context.Background(), tenant, portlc.StartRequest{TenderID: tender, StageID: stage, StartedBy: starter, BaseDate: &base, OverrideMap: json.RawMessage(`{}`)})
	require.NoError(t, err)
	assert.Equal(t, portlc.Instance{ID: inst, Status: lifecycle.InstanceRunning, RecordVersion: 1}, got)
}

// internalCaller checks the system-caller headers of an internal route, which take the tenant in tenant_id.
func internalCaller(t *testing.T, r *http.Request) {
	t.Helper()
	assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
	assert.Equal(t, "iam-system", r.Header.Get("x-tenant-roles"))
	assert.Empty(t, r.Header.Get("x-tenant-id"), "the tenant travels in tenant_id")
}

func TestFindByBusinessKey(t *testing.T) {
	tenant, tender, stage, inst := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/internal/instances", r.URL.Path)
		assert.Equal(t, tender.String(), r.URL.Query().Get("subject_id"))
		assert.Equal(t, tenant.String(), r.URL.Query().Get("tenant_id"))
		internalCaller(t, r)
		if r.URL.Query().Get("business_key") != stage.String() {
			_, _ = w.Write([]byte(`{"items":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"` + inst.String() + `","business_key":"` + stage.String() + `","status":"PAUSED","record_version":4}]}`))
	})
	got, ok, err := e.FindByBusinessKey(context.Background(), tenant, tender, stage)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, inst, got.ID)

	_, ok, err = e.FindByBusinessKey(context.Background(), tenant, tender, uuid.New())
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestSignals(t *testing.T) {
	inst := portlc.Instance{ID: uuid.New(), RecordVersion: 7}
	tenant := uuid.New()
	var seen []string
	var baseDate any
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, float64(7), body["record_version"])
		assert.Equal(t, tenant.String(), body["tenant_id"])
		internalCaller(t, r)
		if strings.HasSuffix(r.URL.Path, "/base-date") {
			baseDate = body["base_date"]
		}
		seen = append(seen, r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	})
	ctx := context.Background()
	require.NoError(t, e.Pause(ctx, tenant, inst))
	require.NoError(t, e.Resume(ctx, tenant, inst))
	require.NoError(t, e.Cancel(ctx, tenant, inst))
	require.NoError(t, e.MoveBaseDate(ctx, tenant, inst, time.Date(2027, 1, 22, 12, 0, 0, 999, time.UTC)))
	p := "/api/v1/internal/instances/" + inst.ID.String()
	assert.Equal(t, []string{p + "/pause", p + "/resume", p + "/cancel", p + "/base-date"}, seen)
	assert.Equal(t, "2027-01-22T12:00:00Z", baseDate, "cut to microseconds")
}

func TestInstanceRead(t *testing.T) {
	id, tenant := uuid.New(), uuid.New()
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, tenant.String(), r.URL.Query().Get("tenant_id"))
		internalCaller(t, r)
		_, _ = w.Write([]byte(`{"id":"` + id.String() + `","status":"COMPLETED","record_version":9}`))
	})
	got, err := e.Instance(context.Background(), tenant, id)
	require.NoError(t, err)
	assert.True(t, got.Status.Ended())
}

func TestAnswerKinds(t *testing.T) {
	tests := []struct {
		status int
		code   string
		want   portlc.EngineErrorKind
	}{
		{status: 503, code: "", want: portlc.EngineUnavailable},
		{status: 409, code: "TENANT_NOT_ACTIVE", want: portlc.EngineUnavailable},
		{status: 409, code: "DUPLICATE_BUSINESS_KEY", want: portlc.EngineDuplicate},
		{status: 409, code: "INSTANCE_ALREADY_TERMINAL", want: portlc.EngineAlreadyTerminal},
		{status: 409, code: "INVALID_INSTANCE_STATE", want: portlc.EngineInvalidState},
		{status: 422, code: "ASSIGNEE_INELIGIBLE", want: portlc.EngineRefused},
		{status: 409, code: "VERSION_NOT_PUBLISHED", want: portlc.EngineRefused},
		{status: 403, code: "FORBIDDEN", want: portlc.EngineForbidden},
		{status: 401, code: "", want: portlc.EngineForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			})
			err := e.Cancel(context.Background(), uuid.New(), portlc.Instance{ID: uuid.New(), RecordVersion: 1})
			kind, ok := portlc.EngineErrorKindOf(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, kind)
			assert.Contains(t, err.Error(), "workflow engine")
		})
	}
	_, ok := portlc.EngineErrorKindOf(nil)
	assert.False(t, ok)
}

func TestOpenSteps(t *testing.T) {
	inst, open, done, holder := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, caller.UserID.String(), r.Header.Get("x-user-id"), "the caller's identity")
		switch r.URL.Path {
		case "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"items":[` +
				`{"id":"` + open.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"prep","status":"IN_PROGRESS"},` +
				`{"id":"` + done.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"review","status":"COMPLETED"}]}`))
		case "/api/v1/tasks/" + open.String():
			_, _ = w.Write([]byte(`{"id":"` + open.String() + `","assignments":[{"user_id":"` + holder.String() + `","is_active":true},` +
				`{"user_id":"` + uuid.NewString() + `","is_active":false}]}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	steps, err := e.OpenSteps(context.Background(), caller, &inst, nil)
	require.NoError(t, err)
	require.Len(t, steps, 1, "completed tasks are left out")
	assert.Equal(t, []uuid.UUID{holder}, steps[0].Holders, "only active assignments hold the step")

	byUser, err := e.OpenSteps(context.Background(), caller, nil, &holder)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{holder}, byUser[0].Holders)
}

func TestMyOpenSteps(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	full := strings.Repeat(`{"id":"`+uuid.NewString()+`","status":"READY"},`, 99) + `{"id":"` + uuid.NewString() + `","status":"READY"}`
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, caller.UserID.String(), r.URL.Query().Get("assignee_user_id"))
		assert.Equal(t, "100", r.URL.Query().Get("limit"))
		if r.URL.Query().Get("status") == "READY" {
			_, _ = w.Write([]byte(`{"items":[` + full + `]}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"` + uuid.NewString() + `","status":"IN_PROGRESS"}]}`))
	})
	steps, complete, err := e.MyOpenSteps(context.Background(), caller)
	require.NoError(t, err)
	assert.Len(t, steps, 101)
	assert.False(t, complete, "a full page marks the list incomplete (§7.1.4 step 8)")
}
