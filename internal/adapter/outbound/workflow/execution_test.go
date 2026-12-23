package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func engine(t *testing.T, h http.HandlerFunc, opts ...peer.Option) *Execution {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewExecution(peer.New("workflow_execution", srv.URL, nil, opts...), time.Second, time.Second, time.Second)
}

func TestStart(t *testing.T) {
	tenant, tender, stage, starter := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	inst := uuid.New()
	base := time.Date(2026, 12, 20, 9, 0, 0, 123456789, time.UTC)
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/instances", r.URL.Path)
		assert.Equal(t, starter.String(), r.Header.Get("x-user-id"), "the person who started the Stage")
		assert.Equal(t, "stage-start-"+stage.String()+"-2026-12-20T09:00:00.123456Z", r.Header.Get("Idempotency-Key"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, tender.String(), body["subject_id"])
		assert.Equal(t, stage.String(), body["business_key"])
		assert.Equal(t, "tender", body["subject_type"], "the internal routes answer only instances that name a Tender")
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

func TestStartKeyNamesTheStageAndTheBaseDateSent(t *testing.T) {
	stage := uuid.New()
	first := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	second := first.Add(24 * time.Hour)
	var keys []string
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","status":"RUNNING"}`))
	})
	start := func(base *time.Time) {
		_, err := e.Start(context.Background(), uuid.New(), portlc.StartRequest{TenderID: uuid.New(), StageID: stage, StartedBy: uuid.New(), BaseDate: base})
		require.NoError(t, err)
	}

	start(&first)
	start(&first)
	start(&second)
	start(nil)

	require.Len(t, keys, 4)
	assert.Equal(t, keys[0], keys[1], "a retry with the same date repeats the key")
	assert.NotEqual(t, keys[0], keys[2], "a changed date is a new request")
	assert.Contains(t, keys[3], stage.String())
	assert.NotEqual(t, keys[0], keys[3])
}

func TestFindByBusinessKeyReadsTheBaseDate(t *testing.T) {
	stage, inst := uuid.New(), uuid.New()
	e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"id":"` + inst.String() + `","business_key":"` + stage.String() + `","status":"RUNNING","base_date":"2026-12-20T09:00:00.123456Z"}]}`))
	})

	got, ok, err := e.FindByBusinessKey(context.Background(), uuid.New(), uuid.New(), stage)

	require.NoError(t, err)
	require.True(t, ok)
	want := time.Date(2026, 12, 20, 9, 0, 0, 123456000, time.UTC)
	require.NotNil(t, got.BaseDate)
	assert.True(t, want.Equal(*got.BaseDate))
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

func TestListLiveInstancesFollowsTheCursorAndKeepsTheLiveOnes(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	running, paused, degraded, done, killed := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	item := func(id uuid.UUID, status, key, nodes string) string {
		return `{"id":"` + id.String() + `","subject_id":"` + tender.String() + `","business_key":"` + key + `","status":"` + status +
			`","record_version":3,"current_node_keys":[` + nodes + `]}`
	}
	var cursors []string
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "/api/v1/internal/instances", r.URL.Path)
		assert.Equal(t, tenant.String(), q.Get("tenant_id"))
		assert.Equal(t, "100", q.Get("limit"), "the engine's largest page")
		internalCaller(t, r)
		cursors = append(cursors, q.Get("cursor"))
		switch q.Get("cursor") {
		case "":
			_, _ = w.Write([]byte(`{"items":[` + item(running, "RUNNING", "k1", `"Eng/Prep"`) + `,` + item(done, "COMPLETED", "k2", "") + `],"next_cursor":"c1"}`))
		case "c1":
			_, _ = w.Write([]byte(`{"items":[` + item(paused, "PAUSED", "no-stage", `"Eng/Review","Eng/Prep"`) + `,` + item(killed, "TERMINATED", "k3", "") + `],"next_cursor":"c2"}`))
		default:
			_, _ = w.Write([]byte(`{"items":[` + item(degraded, "DEGRADED", "k4", `"Eng/Approve"`) + `],"next_cursor":null}`))
		}
	})
	got, err := e.ListLiveInstances(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "c1", "c2"}, cursors, "each read names the cursor of the answer before it, and the last answer ends the read")
	assert.Equal(t, []portlc.Instance{
		{ID: running, SubjectID: tender.String(), BusinessKey: "k1", Status: lifecycle.InstanceRunning, RecordVersion: 3, LiveNodes: []string{"Eng/Prep"}},
		{ID: paused, SubjectID: tender.String(), BusinessKey: "no-stage", Status: lifecycle.InstancePaused, RecordVersion: 3, LiveNodes: []string{"Eng/Review", "Eng/Prep"}},
		{ID: degraded, SubjectID: tender.String(), BusinessKey: "k4", Status: lifecycle.InstanceDegraded, RecordVersion: 3, LiveNodes: []string{"Eng/Approve"}},
	}, got, "an ended instance is dropped and the nodes come from current_node_keys")
}

func TestListLiveInstancesOfAnEmptyTenantAndOfAnEmptyCursor(t *testing.T) {
	e := engine(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"items":[],"next_cursor":""}`)) })
	got, err := e.ListLiveInstances(context.Background(), uuid.New())
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestListLiveInstancesBoundsThePagesAndMapsAnswers(t *testing.T) {
	var reads int
	endless := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		reads++
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":"more"}`))
	})
	got, err := endless.ListLiveInstances(context.Background(), uuid.New())
	var ee *portlc.EngineError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, portlc.EngineUnavailable, ee.Kind)
	assert.Equal(t, "TOO_MANY_INSTANCES", ee.Code)
	assert.Nil(t, got)
	assert.Equal(t, maxInstancePages, reads, "the read stops at its page bound")

	for _, tt := range []struct {
		status int
		want   portlc.EngineErrorKind
	}{{http.StatusForbidden, portlc.EngineForbidden}, {http.StatusServiceUnavailable, portlc.EngineUnavailable}} {
		var calls int
		e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				_, _ = w.Write([]byte(`{"items":[{"id":"` + uuid.NewString() + `","status":"RUNNING"}],"next_cursor":"c1"}`))
				return
			}
			w.WriteHeader(tt.status)
		})
		got, err := e.ListLiveInstances(context.Background(), uuid.New())
		kind, ok := portlc.EngineErrorKindOf(err)
		require.True(t, ok, tt.status)
		assert.Equal(t, tt.want, kind, "a later page that fails fails the read")
		assert.Nil(t, got, "a half-read list is never returned")
	}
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
	id, tenant, prep, review := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, tenant.String(), r.URL.Query().Get("tenant_id"))
		internalCaller(t, r)
		_, _ = w.Write([]byte(`{"id":"` + id.String() + `","status":"COMPLETED","record_version":9,
			"current_node_keys":["Eng/Review","Sub/Answer"],
			"tasks":[{"id":"` + prep.String() + `","node_key":"Eng/Prep","status":"READY","record_version":3},
				{"id":"` + review.String() + `","node_key":"Eng/Review","status":"COMPLETED","record_version":5}]}`))
	})
	got, err := e.Instance(context.Background(), tenant, id)
	require.NoError(t, err)
	assert.True(t, got.Status.Ended())
	assert.Equal(t, []string{"Eng/Prep", "Sub/Answer"}, got.LiveNodes,
		"the live nodes are the open tasks' nodes and the current nodes no task names, which is a receive or wait node (§6.2.3.11)")
	assert.Equal(t, []portlc.Step{
		{ID: prep, NodeKey: "Eng/Prep", Status: "READY", RecordVersion: 3},
		{ID: review, NodeKey: "Eng/Review", Status: "COMPLETED", RecordVersion: 5},
	}, got.Tasks, "the read carries every task of the instance")
}

func TestSystemTaskReadsTheTaskThroughTheInternalRoute(t *testing.T) {
	tenant, task, inst, user := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	done := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/internal/tasks/"+task.String(), r.URL.Path)
		assert.Equal(t, tenant.String(), r.URL.Query().Get("tenant_id"))
		internalCaller(t, r)
		_, _ = w.Write([]byte(`{"id":"` + task.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"Tender/Decision",
			"status":"COMPLETED","record_version":4,"assignments":[{"user_id":"` + user.String() + `","is_active":false,
			"completed_at":"` + done.Format(time.RFC3339) + `","result_json":{"outcome":"go"}}]}`))
	})

	got, err := e.SystemTask(context.Background(), tenant, task)

	require.NoError(t, err)
	assert.Equal(t, portlc.Task{ID: task, InstanceID: inst, NodeKey: "Tender/Decision", Status: "COMPLETED", RecordVersion: 4,
		Assignments: []portlc.Assignment{{UserID: user, CompletedAt: &done}}}, got)
	assert.True(t, got.CompletedBy(user))
}

func TestSystemTaskOfAGoneTaskAnswersTaskNotFound(t *testing.T) {
	e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errorCode":"TASK_NOT_FOUND","status":404}`))
	})

	_, err := e.SystemTask(context.Background(), uuid.New(), uuid.New())

	var ee *portlc.EngineError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, "TASK_NOT_FOUND", ee.Code)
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

// An answer §16.2.1 does not map is unmapped: it answers 500 INTERNAL_ERROR in a request and is counted. A mapped answer
// is not counted, and a 401 is counted once, by the client.
func TestUnmappedAnswersAreCounted(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted string
		want    portlc.EngineErrorKind
	}{
		{status: 400, code: "BAD_QUERY", counted: "BAD_QUERY", want: portlc.EngineUnmapped},
		{status: 404, code: "", counted: "404", want: portlc.EngineUnmapped},
		{status: 401, code: "", counted: "401", want: portlc.EngineForbidden},
		{status: 403, code: "NOT_ASSIGNEE", want: portlc.EngineForbidden},
		{status: 404, code: "TASK_NOT_FOUND", want: portlc.EngineUnavailable},
		{status: 409, code: "RECORD_VERSION_CONFLICT", want: portlc.EngineUnavailable},
		{status: 400, code: "OVERRIDE_NO_OP", want: portlc.EngineUnavailable},
		{status: 409, code: "IDEMPOTENCY_KEY_REPLAY", want: portlc.EngineUnavailable},
		{status: 409, code: "FORCE_BACK_NO_SAVED_BRANCH", want: portlc.EngineUnavailable},
		{status: 409, code: "TARGET_NODE_NOT_FOUND", want: portlc.EngineUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.code+"_"+http.StatusText(tt.status), func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("workflow_execution", tt.counted)
			}
			e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}, peer.WithMetrics(m))

			err := e.Cancel(context.Background(), uuid.New(), portlc.Instance{ID: uuid.New(), RecordVersion: 1})
			kind, ok := portlc.EngineErrorKindOf(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, kind)
			if tt.want == portlc.EngineUnmapped {
				ec, ok := errcode.As(err)
				require.True(t, ok)
				assert.Equal(t, errcode.InternalError, ec.Code, "the unmapped answer carries its 500")
			}
		})
	}
}

func TestOpenSteps(t *testing.T) {
	inst, open, done, holder := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, caller.UserID.String(), r.Header.Get("x-user-id"), "the caller's identity")
		switch r.URL.Path {
		case "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"items":[` +
				`{"id":"` + open.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"prep","status":"IN_PROGRESS","assignments":[` +
				`{"user_id":"` + holder.String() + `","is_active":true},{"user_id":"` + uuid.NewString() + `","is_active":false}]},` +
				`{"id":"` + done.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"review","status":"COMPLETED"}]}`))
		default:
			t.Errorf("unexpected %s: the holders come with the list, one read for the page", r.URL.Path)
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

func TestRevokedUserSteps(t *testing.T) {
	tenant, user, inst := uuid.New(), uuid.New(), uuid.New()
	ready, vacated, done := uuid.New(), uuid.New(), uuid.New()
	var cursors []string
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "/api/v1/internal/tasks", r.URL.Path)
		assert.Equal(t, tenant.String(), q.Get("tenant_id"))
		assert.Equal(t, user.String(), q.Get("assignee_user_id"))
		assert.Equal(t, "true", q.Get("include_vacated"), "the engine vacates the assignments on the same event")
		assert.Equal(t, "100", q.Get("limit"))
		internalCaller(t, r)
		cursors = append(cursors, q.Get("cursor"))
		if q.Get("cursor") == "" {
			_, _ = w.Write([]byte(`{"items":[` +
				`{"id":"` + ready.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"prep","status":"READY"},` +
				`{"id":"` + done.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"review","status":"COMPLETED"}],"next_cursor":"c1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"` + vacated.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"approve","status":"IN_PROGRESS"}]}`))
	})
	steps, err := e.RevokedUserSteps(context.Background(), tenant, user)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "c1"}, cursors, "the second read names the cursor of the first answer")
	require.Len(t, steps, 2, "a completed task is left out")
	assert.Equal(t, ready, steps[0].ID)
	assert.Equal(t, vacated, steps[1].ID)
	for _, s := range steps {
		assert.Equal(t, inst, s.InstanceID)
		assert.Equal(t, []uuid.UUID{user}, s.Holders, "the revoked user holds the step until it is reassigned")
	}
}

func TestRevokedUserStepsBoundsThePagesAndFailsWithTheRead(t *testing.T) {
	var reads int
	endless := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		reads++
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":"more"}`))
	})
	steps, err := endless.RevokedUserSteps(context.Background(), uuid.New(), uuid.New())
	var ee *portlc.EngineError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, "TOO_MANY_TASKS", ee.Code)
	assert.Nil(t, steps)
	assert.Equal(t, maxTaskPages, reads, "the read stops at its page bound")

	down := engine(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	steps, err = down.RevokedUserSteps(context.Background(), uuid.New(), uuid.New())
	_, ok := portlc.EngineErrorKindOf(err)
	assert.True(t, ok, "a refused read is an engine error")
	assert.Nil(t, steps)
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

// openStepsServer fails the first read of each status as unavailable and answers the second with no task.
func openStepsServer(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		status := r.URL.Query().Get("status")
		seen[status]++
		if seen[status] == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A second attempt would take the dashboard over its share of 500 ms (LLD §14.2 dashboard batch).
func TestOpenStepsOfTheCallerAreReadOnceForTheDashboard(t *testing.T) {
	srv := openStepsServer(t)
	e := NewExecution(peer.New("workflow_execution", srv.URL, nil), time.Minute, time.Minute, time.Minute)

	_, complete, err := e.MyOpenSteps(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()})

	kind, ok := portlc.EngineErrorKindOf(err)
	require.True(t, ok, "the first failed attempt is the answer")
	assert.Equal(t, portlc.EngineUnavailable, kind)
	assert.False(t, complete)
}

// The work list is no dashboard: it has the read timeout. A dashboard timeout of one nanosecond has always expired.
func TestWorkListStepsReadWithTheReadTimeoutAndOneRetry(t *testing.T) {
	srv := openStepsServer(t)
	e := NewExecution(peer.New("workflow_execution", srv.URL, nil), time.Minute, time.Minute, time.Nanosecond)

	_, complete, err := e.WorkListSteps(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()})

	require.NoError(t, err)
	assert.True(t, complete)
}

func TestStepActions(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"tender_admin"}}
	task, inst := uuid.New(), uuid.New()
	done := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	seen := map[string]map[string]any{}
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, caller.UserID.String(), r.Header.Get("x-user-id"), "step actions carry the acting person (§7.3.1 rule 8)")
		if r.Method == http.MethodPost {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			body["idempotency_key"] = r.Header.Get("Idempotency-Key")
			seen[r.URL.Path] = body
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch r.URL.Path {
		case "/api/v1/tasks/" + task.String():
			_, _ = w.Write([]byte(`{"id":"` + task.String() + `","workflow_instance_id":"` + inst.String() + `","node_key":"Eng/Review",
				"status":"COMPLETED","record_version":4,"assignments":[{"user_id":"` + caller.UserID.String() + `","is_active":true,
				"completed_at":"` + done.Format(time.RFC3339) + `"}]}`))
		case "/api/v1/instances/" + inst.String():
			_, _ = w.Write([]byte(`{"id":"` + inst.String() + `","status":"RUNNING","record_version":9,"tasks":[
				{"id":"` + uuid.NewString() + `","node_key":"Eng/Prep","status":"READY"},
				{"id":"` + uuid.NewString() + `","node_key":"Eng/Review","status":"COMPLETED"}]}`))
		}
	})
	ctx := context.Background()
	got, err := e.Task(ctx, caller, task)
	require.NoError(t, err)
	assert.Equal(t, "Eng/Review", got.NodeKey)
	assert.Equal(t, int64(4), got.RecordVersion)
	require.Len(t, got.Assignments, 1)
	assert.Equal(t, &done, got.Assignments[0].CompletedAt)

	require.NoError(t, e.CompleteTask(ctx, caller, got, map[string]any{"outcome": "reviewed"}, "k1"))
	assert.Equal(t, map[string]any{"record_version": float64(4), "result_json": map[string]any{"outcome": "reviewed"}, "idempotency_key": "k1"},
		seen["/api/v1/tasks/"+task.String()+"/complete"])
	require.NoError(t, e.DeferTask(ctx, caller, got, "Rework the scope.", "k2"))
	assert.Equal(t, "Rework the scope.", seen["/api/v1/tasks/"+task.String()+"/defer"]["reason"])

	view, err := e.InstanceView(ctx, caller, inst)
	require.NoError(t, err)
	assert.Equal(t, int64(9), view.RecordVersion)
	assert.Equal(t, []string{"Eng/Prep"}, view.LiveNodes, "the live nodes are the open tasks' nodes")

	require.NoError(t, e.ForceBack(ctx, caller, view, "k3"))
	assert.Equal(t, float64(9), seen["/api/v1/instances/"+inst.String()+"/force-back"]["record_version"])
	require.NoError(t, e.ForceForward(ctx, caller, view, "Eng/Next", "k4"))
	assert.Equal(t, "Eng/Next", seen["/api/v1/instances/"+inst.String()+"/force-forward"]["target_node_key"])
}

func TestCallsInsideAPersonsRequestCarryTheirDepartments(t *testing.T) {
	dept := uuid.New()
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{dept: identity.LevelReviewer}}
	task, inst := portlc.Task{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "n"}, portlc.InstanceView{ID: uuid.New()}
	calls := map[string]func(e *Execution) error{
		"task": func(e *Execution) error { _, err := e.Task(context.Background(), caller, task.ID); return err },
		"complete": func(e *Execution) error {
			return e.CompleteTask(context.Background(), caller, task, nil, "k")
		},
		"defer":      func(e *Execution) error { return e.DeferTask(context.Background(), caller, task, "r", "k") },
		"view":       func(e *Execution) error { _, err := e.InstanceView(context.Background(), caller, inst.ID); return err },
		"force back": func(e *Execution) error { return e.ForceBack(context.Background(), caller, inst, "k") },
		"force forward": func(e *Execution) error {
			return e.ForceForward(context.Background(), caller, inst, "t", "k")
		},
		"override": func(e *Execution) error {
			_, err := e.OverrideAssignee(context.Background(), caller, task, uuid.New(), "r", "k")
			return err
		},
		"open steps of an instance": func(e *Execution) error {
			_, err := e.OpenSteps(context.Background(), caller, &inst.ID, nil)
			return err
		},
		"my open steps": func(e *Execution) error { _, _, err := e.MyOpenSteps(context.Background(), caller); return err },
	}
	for name, run := range calls {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			e := engine(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, r.Header.Get("x-departments"))
				mu.Unlock()
				_, _ = w.Write([]byte(`{"items":[]}`))
			})

			require.NoError(t, run(e))

			require.NotEmpty(t, got)
			for _, h := range got {
				assert.Equal(t, dept.String()+":reviewer", h)
			}
		})
	}
}

func TestAssigneeIneligibleCarriesTheNodesTheEngineNames(t *testing.T) {
	body := `{"errorCode":"ASSIGNEE_INELIGIBLE","validationErrors":[{"field":"review_finance","message":"x"},{"field":"Eng/Review","message":"y"}]}`
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	task := portlc.Task{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "n"}
	calls := map[string]func(e *Execution) error{
		"start": func(e *Execution) error {
			_, err := e.Start(context.Background(), caller.TenantID, portlc.StartRequest{TenderID: uuid.New(), StageID: uuid.New(), StartedBy: caller.UserID})
			return err
		},
		"completion": func(e *Execution) error { return e.CompleteTask(context.Background(), caller, task, nil, "k") },
		"deferral":   func(e *Execution) error { return e.DeferTask(context.Background(), caller, task, "r", "k") },
		"override": func(e *Execution) error {
			_, err := e.OverrideAssignee(context.Background(), caller, task, uuid.New(), "", "k")
			return err
		},
	}
	for name, run := range calls {
		t.Run(name, func(t *testing.T) {
			e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(body))
			})

			err := run(e)

			var ee *portlc.EngineError
			require.ErrorAs(t, err, &ee)
			assert.Equal(t, "ASSIGNEE_INELIGIBLE", ee.Code)
			assert.Equal(t, []string{"review_finance", "Eng/Review"}, ee.NodeKeys)
		})
	}
}

func TestOtherRefusalsCarryNoNodes(t *testing.T) {
	e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"errorCode":"OVERRIDE_MAP_INVALID","validationErrors":[{"field":"x","message":"y"}]}`))
	})

	_, err := e.Start(context.Background(), uuid.New(), portlc.StartRequest{TenderID: uuid.New(), StageID: uuid.New(), StartedBy: uuid.New()})

	var ee *portlc.EngineError
	require.ErrorAs(t, err, &ee)
	assert.Empty(t, ee.NodeKeys)
}

func TestStartSendsAnOverrideMap(t *testing.T) {
	var body map[string]any
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","status":"RUNNING"}`))
	})
	_, err := e.Start(context.Background(), uuid.New(), portlc.StartRequest{TenderID: uuid.New(), StageID: uuid.New(), StartedBy: uuid.New(),
		OverrideMap: json.RawMessage(`{"Eng/Prep":"` + uuid.NewString() + `"}`)})
	require.NoError(t, err)
	assert.IsType(t, map[string]any{}, body["override_map"], "a non-empty map goes to the engine as an object")
	assert.NotContains(t, body, "base_date", "no base date unless the Stage has one")
}

func TestReadsAndStartMapRefusals(t *testing.T) {
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"errorCode":"VERSION_NOT_FOUND"}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errorCode":"FORBIDDEN"}`))
	})
	ctx, id := context.Background(), uuid.New()
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}

	_, err := e.Start(ctx, uuid.New(), portlc.StartRequest{TenderID: id, StageID: id, StartedBy: id})
	kind, ok := portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineRefused, kind)

	_, err = e.Instance(ctx, caller.TenantID, id)
	kind, ok = portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineForbidden, kind)

	found, exists, err := e.FindByBusinessKey(ctx, caller.TenantID, id, id)
	kind, ok = portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineForbidden, kind)
	assert.False(t, exists)
	assert.Equal(t, portlc.Instance{}, found)

	_, err = e.InstanceView(ctx, caller, id)
	kind, ok = portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineForbidden, kind)
}

func TestMyOpenStepsFailsWhenEitherStatusReadFails(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("status") == "IN_PROGRESS" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"` + uuid.NewString() + `","status":"READY"}]}`))
	})
	steps, complete, err := e.MyOpenSteps(context.Background(), caller)
	kind, ok := portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineForbidden, kind)
	assert.Nil(t, steps, "a half-read list is never returned")
	assert.False(t, complete)
}

func TestOpenStepsFollowsTheCursorAndBoundsThePages(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	assignee := uuid.New()
	task := func() string {
		return `{"id":"` + uuid.NewString() + `","node_key":"prep","status":"READY"}`
	}

	var cursors []string
	paged := engine(t, func(w http.ResponseWriter, r *http.Request) {
		cursors = append(cursors, r.URL.Query().Get("cursor"))
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(`{"items":[` + task() + `],"next_cursor":"c1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[` + task() + `]}`))
	})
	steps, err := paged.OpenSteps(context.Background(), caller, nil, &assignee)
	require.NoError(t, err)
	assert.Len(t, steps, 2, "both pages are read")
	assert.Equal(t, []string{"", "c1"}, cursors, "the second read names the cursor of the first answer")

	var reads int
	endless := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		reads++
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":"more"}`))
	})
	steps, err = endless.OpenSteps(context.Background(), caller, nil, &assignee)
	var ee *portlc.EngineError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, portlc.EngineUnavailable, ee.Kind)
	assert.Equal(t, "TOO_MANY_TASKS", ee.Code)
	assert.Nil(t, steps)
	assert.Equal(t, maxTaskPages, reads, "the read stops at its page bound")
}

func TestOpenStepsFailsWhenTheReadFails(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}

	listDown := engine(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	steps, err := listDown.OpenSteps(context.Background(), caller, nil, nil)
	kind, ok := portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineForbidden, kind, "the task list is refused")
	assert.Nil(t, steps)
}

func TestCompleteTaskAsRecordsThePersonThroughTheInternalRoute(t *testing.T) {
	decider := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	task := uuid.New()
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/internal/tasks/"+task.String()+"/complete", r.URL.Path)
		internalCaller(t, r)
		assert.Equal(t, "decision-step-d1", r.Header.Get("Idempotency-Key"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]any{
			"tenant_id": decider.TenantID.String(), "completed_by_user_id": decider.UserID.String(), "record_version": float64(4),
			"result_json": map[string]any{"outcome": "go"},
		}, body)
		w.WriteHeader(http.StatusAccepted)
	})
	require.NoError(t, e.CompleteTaskAs(context.Background(), decider, portlc.Task{ID: task, RecordVersion: 4}, map[string]any{"outcome": "go"}, "decision-step-d1"))
}

// The internal completion has no assignee check, so a refusal it can answer is a task or instance state, which the
// callers read back.
func TestCompleteTaskAsMapsTheAnswersOfTheInternalRoute(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted bool
		want    portlc.EngineErrorKind
	}{
		{status: 403, code: "FORBIDDEN", want: portlc.EngineForbidden},
		{status: 404, code: "TASK_NOT_FOUND", want: portlc.EngineUnavailable},
		{status: 409, code: "INVALID_TASK_STATE", want: portlc.EngineUnavailable},
		{status: 409, code: "RECORD_VERSION_CONFLICT", want: portlc.EngineUnavailable},
		{status: 409, code: "INVALID_INSTANCE_STATE", want: portlc.EngineInvalidState},
		{status: 409, code: "TASK_NOT_HUMAN_ACTIONABLE", counted: true, want: portlc.EngineUnmapped},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted {
				m.EXPECT().PeerUnmapped("workflow_execution", tt.code)
			}
			e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}, peer.WithMetrics(m))
			err := e.CompleteTaskAs(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, portlc.Task{ID: uuid.New()}, nil, "k")
			kind, ok := portlc.EngineErrorKindOf(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, kind)
			var ee *portlc.EngineError
			require.ErrorAs(t, err, &ee)
			assert.Equal(t, tt.code, ee.Code)
		})
	}
}

func TestOverrideAssignee(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"tender_admin"}}
	inst, prev, next := uuid.New(), uuid.New(), uuid.New()
	var path, key string
	var body map[string]any
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		path, key = r.URL.EscapedPath(), r.Header.Get("Idempotency-Key")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = w.Write([]byte(`{"previous_user_id":"` + prev.String() + `"}`))
	})
	got, err := e.OverrideAssignee(context.Background(), caller, portlc.Task{InstanceID: inst, NodeKey: "Ops/Check one", RecordVersion: 3}, next, "on leave", "k")
	require.NoError(t, err)
	assert.Equal(t, &prev, got)
	assert.Equal(t, "k", key, "the engine gets the caller's key")
	assert.Equal(t, "/api/v1/instances/"+inst.String()+"/nodes/Ops%2FCheck%20one/override", path, "the node key is one escaped segment")
	assert.Equal(t, map[string]any{"new_user_id": next.String(), "reason": "on leave", "record_version": float64(3)}, body)
}

func TestOverrideAssigneeLeavesOutAnEmptyReason(t *testing.T) {
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"tender_admin"}}
	next := uuid.New()
	var body map[string]any
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = w.Write([]byte(`{}`))
	})
	_, err := e.OverrideAssignee(context.Background(), caller, portlc.Task{InstanceID: uuid.New(), NodeKey: "n", RecordVersion: 3}, next, "", "k")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"new_user_id": next.String(), "record_version": float64(3)}, body)
}

// A step action the engine refuses with a code §16.2.1 does not map to it is unmapped and counted; the two refusals it
// maps are not.
func TestStepActionRefusalsTheMappingDoesNotNameAreUnmapped(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted bool
		want    portlc.EngineErrorKind
	}{
		{status: 404, code: "WAIT_NOT_FOUND", counted: true, want: portlc.EngineUnmapped},
		{status: 409, code: "NOT_WAITING", counted: true, want: portlc.EngineUnmapped},
		{status: 404, code: "VERSION_NOT_FOUND", counted: true, want: portlc.EngineUnmapped},
		{status: 422, code: "OVERRIDE_MAP_INVALID", want: portlc.EngineRefused},
		{status: 422, code: "ASSIGNEE_INELIGIBLE", want: portlc.EngineRefused},
	}
	actions := map[string]func(e *Execution) error{
		"completion": func(e *Execution) error {
			return e.CompleteTask(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, portlc.Task{ID: uuid.New()}, nil, "k")
		},
		"override": func(e *Execution) error {
			_, err := e.OverrideAssignee(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()},
				portlc.Task{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "n"}, uuid.New(), "", "k")
			return err
		},
	}
	for action, run := range actions {
		for _, tt := range tests {
			t.Run(action+"_"+tt.code, func(t *testing.T) {
				m := mocks.NewMockMetrics(gomock.NewController(t))
				if tt.counted {
					m.EXPECT().PeerUnmapped("workflow_execution", tt.code)
				}
				e := engine(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
				}, peer.WithMetrics(m))

				err := run(e)

				kind, ok := portlc.EngineErrorKindOf(err)
				require.True(t, ok)
				assert.Equal(t, tt.want, kind)
				if tt.want == portlc.EngineUnmapped {
					ec, ok := errcode.As(err)
					require.True(t, ok)
					assert.Equal(t, errcode.InternalError, ec.Code)
				}
			})
		}
	}
}

func TestACallTheEngineNeverAnswersIsUnavailable(t *testing.T) {
	e := NewExecution(peer.New("workflow_execution", "http://127.0.0.1:1", nil), time.Second, time.Second, time.Second)

	err := e.Cancel(context.Background(), uuid.New(), portlc.Instance{ID: uuid.New(), RecordVersion: 1})

	var ee *portlc.EngineError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, portlc.EngineUnavailable, ee.Kind)
	assert.Equal(t, "UNAVAILABLE", ee.Code)
}
