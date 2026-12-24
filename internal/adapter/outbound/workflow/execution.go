package workflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const cancelReason = "The Tender cancelled this Stage."

type Execution struct {
	peer                    *peer.Client
	read, writes, dashboard time.Duration
}

func NewExecution(p *peer.Client, read, write, dashboard time.Duration) *Execution {
	return &Execution{peer: p, read: read, writes: write, dashboard: dashboard}
}

type instanceJSON struct {
	ID              uuid.UUID  `json:"id"`
	SubjectID       string     `json:"subject_id"`
	BusinessKey     string     `json:"business_key"`
	Status          string     `json:"status"`
	RecordVersion   int64      `json:"record_version"`
	CurrentNodeKeys []string   `json:"current_node_keys"`
	BaseDate        *time.Time `json:"base_date"`
	Tasks           []taskJSON `json:"tasks"`
}

func (j instanceJSON) instance() portlc.Instance {
	inst := portlc.Instance{ID: j.ID, SubjectID: j.SubjectID, BusinessKey: j.BusinessKey, Status: lifecycle.InstanceStatus(j.Status), RecordVersion: j.RecordVersion, BaseDate: j.BaseDate}
	for _, t := range j.Tasks {
		inst.Tasks = append(inst.Tasks, t.step())
	}
	inst.LiveNodes = j.liveNodes()
	return inst
}

// liveNodes are the nodes of the open tasks and the current nodes no task names. A receive or wait node has no task and
// shows only in current_node_keys. The engine holds every live node in current_node_keys and drops the ended ones, but
// writes it in a step of its own after a move supersedes a task and before it creates the next task, so the open tasks
// are read too; a current node that has a task row is live only while the task is open (§6.2.3.11).
func (j instanceJSON) liveNodes() []string {
	var out []string
	named := map[string]bool{}
	for _, t := range j.Tasks {
		named[t.NodeKey] = true
		if t.open() {
			out = append(out, t.NodeKey)
		}
	}
	for _, k := range j.CurrentNodeKeys {
		if !named[k] {
			out = append(out, k)
		}
	}
	return out
}

// listed is an instance as a list returns it, which carries the nodes it holds and no tasks.
func (j instanceJSON) listed() portlc.Instance {
	inst := j.instance()
	inst.LiveNodes = j.CurrentNodeKeys
	return inst
}

// Start sends the start as the person who started the Stage, the same caller on every retry (§7.1.0 Peer identity item 2).
// Its idempotency key names the Stage and the base date sent, so a changed date is a new request to the engine. The
// subject type is what admits the instance to the engine's internal routes (§16.2.1).
func (e *Execution) Start(ctx context.Context, tenantID uuid.UUID, req portlc.StartRequest) (portlc.Instance, error) {
	ctx = identity.With(ctx, identity.Identity{TenantID: tenantID, UserID: req.StartedBy})
	body := map[string]any{
		"workflow_version_id": req.WorkflowVersionID, "subject_id": req.TenderID.String(),
		"business_key": req.StageID.String(), "subject_type": "tender", "context_json": map[string]any{},
	}
	if len(req.OverrideMap) > 0 && string(req.OverrideMap) != "{}" {
		body["override_map"] = req.OverrideMap
	}
	startKey := "stage-start-" + req.StageID.String()
	if req.BaseDate != nil {
		body["base_date"] = engineTime(*req.BaseDate)
		startKey += "-" + engineTime(*req.BaseDate)
	}
	var out instanceJSON
	err := e.peer.Do(ctx, peer.Call{
		Operation: "start_instance", Method: http.MethodPost, Path: "/api/v1/instances", Tenant: tenantID, Caller: peer.Person, Body: body,
		Header: key(startKey), Timeout: e.writes, Response: &out, KeepErrorBody: true,
	})
	if err != nil {
		return portlc.Instance{}, e.classify(err)
	}
	return out.instance(), nil
}

func (e *Execution) Instance(ctx context.Context, tenantID, instanceID uuid.UUID) (portlc.Instance, error) {
	var out instanceJSON
	err := e.peer.Do(ctx, peer.Call{
		Operation: "read_instance", Method: http.MethodGet, Path: "/api/v1/internal/instances/" + instanceID.String() + "?tenant_id=" + tenantID.String(),
		Tenant: tenantID, Caller: peer.SystemInternal,
		Timeout: e.read, Retries: 1, Response: &out,
	})
	if err != nil {
		return portlc.Instance{}, e.classify(err)
	}
	return out.instance(), nil
}

// FindByBusinessKey reads the instance started for the Stage (§7.1.20 step 8).
func (e *Execution) FindByBusinessKey(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (portlc.Instance, bool, error) {
	q := url.Values{"tenant_id": {tenantID.String()}, "subject_id": {tenderID.String()}, "business_key": {stageID.String()}}
	var page struct {
		Items []instanceJSON `json:"items"`
	}
	err := e.peer.Do(ctx, peer.Call{
		Operation: "list_instances", Method: http.MethodGet, Path: "/api/v1/internal/instances?" + q.Encode(), Tenant: tenantID, Caller: peer.SystemInternal,
		Timeout: e.read, Retries: 1, Response: &page,
	})
	if err != nil {
		return portlc.Instance{}, false, e.classify(err)
	}
	for _, it := range page.Items {
		if it.BusinessKey == stageID.String() {
			return it.instance(), true, nil
		}
	}
	return portlc.Instance{}, false, nil
}

const (
	// instancePage is the engine's largest page.
	instancePage = 100
	// maxInstancePages bounds the read of a tenant's instances at 100,000.
	maxInstancePages = 1000
)

// ListLiveInstances reads the tenant's instances page by page and keeps those that have not ended. The engine's status
// filter takes one status, so the filter runs here.
func (e *Execution) ListLiveInstances(ctx context.Context, tenantID uuid.UUID) ([]portlc.Instance, error) {
	q := url.Values{"tenant_id": {tenantID.String()}, "limit": {strconv.Itoa(instancePage)}}
	var out []portlc.Instance
	for range maxInstancePages {
		var page struct {
			Items      []instanceJSON `json:"items"`
			NextCursor string         `json:"next_cursor"`
		}
		err := e.peer.Do(ctx, peer.Call{
			Operation: "list_instances", Method: http.MethodGet, Path: "/api/v1/internal/instances?" + q.Encode(), Tenant: tenantID, Caller: peer.SystemInternal,
			Timeout: e.read, Retries: 1, Response: &page,
		})
		if err != nil {
			return nil, e.classify(err)
		}
		for _, it := range page.Items {
			if !lifecycle.InstanceStatus(it.Status).Ended() {
				out = append(out, it.listed())
			}
		}
		if page.NextCursor == "" {
			return out, nil
		}
		q.Set("cursor", page.NextCursor)
	}
	return nil, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TOO_MANY_INSTANCES"}
}

type taskJSON struct {
	ID            uuid.UUID  `json:"id"`
	InstanceID    uuid.UUID  `json:"workflow_instance_id"`
	NodeKey       string     `json:"node_key"`
	Status        string     `json:"status"`
	RecordVersion int64      `json:"record_version"`
	DueAt         *time.Time `json:"due_at"`
	Assignments   []struct {
		UserID      uuid.UUID  `json:"user_id"`
		IsActive    bool       `json:"is_active"`
		CompletedAt *time.Time `json:"completed_at"`
	} `json:"assignments"`
}

func (j taskJSON) open() bool { return j.Status == "READY" || j.Status == "IN_PROGRESS" }

func (j taskJSON) step() portlc.Step {
	return portlc.Step{ID: j.ID, InstanceID: j.InstanceID, NodeKey: j.NodeKey, Status: j.Status, RecordVersion: j.RecordVersion, DueAt: j.DueAt}
}

// holders are the users with an active assignment.
func (j taskJSON) holders() []uuid.UUID {
	var out []uuid.UUID
	for _, a := range j.Assignments {
		if a.IsActive {
			out = append(out, a.UserID)
		}
	}
	return out
}

func (j taskJSON) task() portlc.Task {
	t := portlc.Task{ID: j.ID, InstanceID: j.InstanceID, NodeKey: j.NodeKey, Status: j.Status, RecordVersion: j.RecordVersion}
	for _, a := range j.Assignments {
		t.Assignments = append(t.Assignments, portlc.Assignment{UserID: a.UserID, Active: a.IsActive, CompletedAt: a.CompletedAt})
	}
	return t
}

// Task reads one task with every assignment, with the caller's identity.
func (e *Execution) Task(ctx context.Context, caller identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	var out taskJSON
	err := e.get(identity.With(ctx, caller), caller.TenantID, "/api/v1/tasks/"+taskID.String(), &out)
	return out.task(), err
}

// SystemTask reads one task as the system caller, with every assignment, for a caller that holds no role at the task
// (§16.2.1). It answers TASK_NOT_FOUND for a task the engine no longer holds.
func (e *Execution) SystemTask(ctx context.Context, tenantID, taskID uuid.UUID) (portlc.Task, error) {
	var out taskJSON
	err := e.peer.Do(ctx, peer.Call{
		Operation: "read_task", Method: http.MethodGet, Path: "/api/v1/internal/tasks/" + taskID.String() + "?tenant_id=" + tenantID.String(),
		Tenant: tenantID, Caller: peer.SystemInternal, Timeout: e.read, Retries: 1, Response: &out,
	})
	if err != nil {
		return portlc.Task{}, e.classify(err)
	}
	return out.task(), nil
}

// CompleteTask sends a completion, which the engine answers 202 when it accepts the signal. It is never repeated
// blind: the caller reads the task back (§16.2.1).
func (e *Execution) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, result map[string]any, k string) error {
	return e.act(ctx, caller, "/api/v1/tasks/"+task.ID.String()+"/complete", map[string]any{
		"record_version": task.RecordVersion, "result_json": result,
	}, k)
}

// CompleteTaskAs completes a task as the system caller and records completedBy as the person who completed it, for a
// decision the Tender Service has already accepted from that person (§16.2.1). The engine checks no assignee, so the
// refusals it can answer are a task or instance state. Like CompleteTask it is read back, never repeated blind.
func (e *Execution) CompleteTaskAs(ctx context.Context, completedBy identity.Identity, task portlc.Task, result map[string]any, k string) error {
	return e.internal(ctx, completedBy.TenantID, "/api/v1/internal/tasks/"+task.ID.String()+"/complete", map[string]any{
		"completed_by_user_id": completedBy.UserID, "record_version": task.RecordVersion, "result_json": result,
	}, k, e.classifyStep)
}

func (e *Execution) DeferTask(ctx context.Context, caller identity.Identity, task portlc.Task, reason, k string) error {
	return e.act(ctx, caller, "/api/v1/tasks/"+task.ID.String()+"/defer", map[string]any{
		"record_version": task.RecordVersion, "reason": reason,
	}, k)
}

// InstanceView reads an instance with the caller's identity; its live nodes are those of Instance.
func (e *Execution) InstanceView(ctx context.Context, caller identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	var out instanceJSON
	if err := e.get(identity.With(ctx, caller), caller.TenantID, "/api/v1/instances/"+instanceID.String(), &out); err != nil {
		return portlc.InstanceView{}, err
	}
	return portlc.InstanceView{ID: out.ID, Status: out.Status, RecordVersion: out.RecordVersion, LiveNodes: out.liveNodes()}, nil
}

func (e *Execution) ForceBack(ctx context.Context, caller identity.Identity, inst portlc.InstanceView, k string) error {
	return e.act(ctx, caller, "/api/v1/instances/"+inst.ID.String()+"/force-back", map[string]any{"record_version": inst.RecordVersion}, k)
}

func (e *Execution) ForceForward(ctx context.Context, caller identity.Identity, inst portlc.InstanceView, target, k string) error {
	return e.act(ctx, caller, "/api/v1/instances/"+inst.ID.String()+"/force-forward", map[string]any{
		"record_version": inst.RecordVersion, "target_node_key": target,
	}, k)
}

func (e *Execution) OverrideAssignee(ctx context.Context, caller identity.Identity, task portlc.Task, newUser uuid.UUID, reason, k string) (*uuid.UUID, error) {
	var out struct {
		PreviousUserID *uuid.UUID `json:"previous_user_id"`
	}
	body := map[string]any{"new_user_id": newUser, "record_version": task.RecordVersion}
	if reason != "" {
		body["reason"] = reason
	}
	err := e.peer.Do(identity.With(ctx, caller), peer.Call{
		Operation: "override_node", Method: http.MethodPost, Path: "/api/v1/instances/" + task.InstanceID.String() + "/nodes/" + url.PathEscape(task.NodeKey) + "/override",
		Tenant: caller.TenantID, Caller: peer.PersonWithDepartments, Header: key(k), Timeout: e.writes, Retries: 1, Response: &out, KeepErrorBody: true,
		Body: body,
	})
	return out.PreviousUserID, e.classifyStep(err)
}

func (e *Execution) act(ctx context.Context, caller identity.Identity, path string, body map[string]any, k string) error {
	return e.send(ctx, caller, path, body, k, e.classifyStep)
}

func (e *Execution) send(ctx context.Context, caller identity.Identity, path string, body map[string]any, k string, classify func(error) error) error {
	err := e.peer.Do(identity.With(ctx, caller), peer.Call{
		Operation: "act_on_task", Method: http.MethodPost, Path: path, Tenant: caller.TenantID, Caller: peer.PersonWithDepartments, Body: body, Header: key(k), Timeout: e.writes,
		KeepErrorBody: true,
	})
	return classify(err)
}

// internal posts to an internal route as the system caller, which takes the tenant in the body.
func (e *Execution) internal(ctx context.Context, tenantID uuid.UUID, path string, body map[string]any, k string, classify func(error) error) error {
	body["tenant_id"] = tenantID
	err := e.peer.Do(ctx, peer.Call{
		Operation: "act_on_task_internal", Method: http.MethodPost, Path: path, Tenant: tenantID, Caller: peer.SystemInternal, Body: body, Header: key(k), Timeout: e.writes,
		KeepErrorBody: true,
	})
	return classify(err)
}

const (
	dashboardPage = 100
	// maxTaskPages bounds the open-step read at 2,000 tasks.
	maxTaskPages = 20
)

func (e *Execution) MyOpenSteps(ctx context.Context, caller identity.Identity) ([]portlc.Step, bool, error) {
	return e.assignedSteps(ctx, caller, "dashboard_tasks", e.dashboard, 0)
}

func (e *Execution) WorkListSteps(ctx context.Context, caller identity.Identity) ([]portlc.Step, bool, error) {
	return e.assignedSteps(ctx, caller, "work_list_tasks", e.read, 1)
}

// assignedSteps reads the caller's open tasks of both statuses at once (§16.2.1).
func (e *Execution) assignedSteps(ctx context.Context, caller identity.Identity, operation string, timeout time.Duration, retries int) ([]portlc.Step, bool, error) {
	ctx = identity.With(ctx, caller)
	statuses := []string{"READY", "IN_PROGRESS"}
	pages := make([][]taskJSON, len(statuses))
	errs := make([]error, len(statuses))
	var wg sync.WaitGroup
	for i, status := range statuses {
		wg.Go(func() {
			q := url.Values{"assignee_user_id": {caller.UserID.String()}, "status": {status}, "limit": {strconv.Itoa(dashboardPage)}}
			var page struct {
				Items []taskJSON `json:"items"`
			}
			errs[i] = e.classify(e.peer.Do(ctx, peer.Call{
				Operation: operation, Method: http.MethodGet, Path: "/api/v1/tasks?" + q.Encode(), Tenant: caller.TenantID, Caller: peer.PersonWithDepartments,
				Timeout: timeout, Retries: retries, Response: &page,
			}))
			pages[i] = page.Items
		})
	}
	wg.Wait()
	var out []portlc.Step
	complete := true
	for i := range statuses {
		if errs[i] != nil {
			return nil, false, errs[i]
		}
		if len(pages[i]) >= dashboardPage {
			complete = false
		}
		for _, it := range pages[i] {
			s := it.step()
			s.Holders = []uuid.UUID{caller.UserID}
			out = append(out, s)
		}
	}
	return out, complete, nil
}

// OpenSteps reads the open tasks. The engine's task list carries each task's active assignments, which are its holders
// (§16.2.1).
func (e *Execution) OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	ctx = identity.With(ctx, caller)
	q := url.Values{"limit": {"100"}}
	if instanceID != nil {
		q.Set("instance_id", instanceID.String())
	}
	if assignee != nil {
		q.Set("assignee_user_id", assignee.String())
	}
	var out []portlc.Step
	for range maxTaskPages {
		var page struct {
			Items      []taskJSON `json:"items"`
			NextCursor string     `json:"next_cursor"`
		}
		if err := e.get(ctx, caller.TenantID, "/api/v1/tasks?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			if !it.open() {
				continue
			}
			step := it.step()
			if assignee != nil {
				step.Holders = []uuid.UUID{*assignee}
			} else {
				step.Holders = it.holders()
			}
			out = append(out, step)
		}
		if page.NextCursor == "" {
			return out, nil
		}
		q.Set("cursor", page.NextCursor)
	}
	return nil, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TOO_MANY_TASKS"}
}

// RevokedUserSteps reads the internal task list as the system caller. The public list refuses the system caller, and
// the engine vacates the user's assignments on the same membership event, so include_vacated keeps the tasks the user
// held until then (§6.2.1.32).
func (e *Execution) RevokedUserSteps(ctx context.Context, tenantID, userID uuid.UUID) ([]portlc.Step, error) {
	q := url.Values{
		"tenant_id": {tenantID.String()}, "assignee_user_id": {userID.String()}, "include_vacated": {"true"}, "limit": {"100"},
	}
	var out []portlc.Step
	for range maxTaskPages {
		var page struct {
			Items      []taskJSON `json:"items"`
			NextCursor string     `json:"next_cursor"`
		}
		err := e.peer.Do(ctx, peer.Call{
			Operation: "list_tasks", Method: http.MethodGet, Path: "/api/v1/internal/tasks?" + q.Encode(), Tenant: tenantID, Caller: peer.SystemInternal,
			Timeout: e.read, Retries: 1, Response: &page,
		})
		if err != nil {
			return nil, e.classify(err)
		}
		for _, it := range page.Items {
			if it.open() {
				step := it.step()
				step.Holders = []uuid.UUID{userID}
				out = append(out, step)
			}
		}
		if page.NextCursor == "" {
			return out, nil
		}
		q.Set("cursor", page.NextCursor)
	}
	return nil, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TOO_MANY_TASKS"}
}

func (e *Execution) get(ctx context.Context, tenantID uuid.UUID, path string, out any) error {
	err := e.peer.Do(ctx, peer.Call{
		Operation: "read_as_person", Method: http.MethodGet, Path: path, Tenant: tenantID, Caller: peer.PersonWithDepartments, Timeout: e.read, Retries: 1, Response: out,
	})
	return e.classify(err)
}

func (e *Execution) Pause(ctx context.Context, tenantID uuid.UUID, inst portlc.Instance) error {
	return e.signal(ctx, tenantID, inst, "pause", map[string]any{"record_version": inst.RecordVersion, "reason": "The Tender is on hold."})
}

func (e *Execution) Resume(ctx context.Context, tenantID uuid.UUID, inst portlc.Instance) error {
	return e.signal(ctx, tenantID, inst, "resume", map[string]any{"record_version": inst.RecordVersion})
}

func (e *Execution) Cancel(ctx context.Context, tenantID uuid.UUID, inst portlc.Instance) error {
	return e.signal(ctx, tenantID, inst, "cancel", map[string]any{"record_version": inst.RecordVersion, "reason": cancelReason})
}

func (e *Execution) MoveBaseDate(ctx context.Context, tenantID uuid.UUID, inst portlc.Instance, baseDate time.Time) error {
	return e.signal(ctx, tenantID, inst, "base-date", map[string]any{"record_version": inst.RecordVersion, "base_date": engineTime(baseDate)})
}

func (e *Execution) signal(ctx context.Context, tenantID uuid.UUID, inst portlc.Instance, action string, body map[string]any) error {
	body["tenant_id"] = tenantID
	err := e.peer.Do(ctx, peer.Call{
		Operation: "instance_action", Method: http.MethodPost, Path: fmt.Sprintf("/api/v1/internal/instances/%s/%s", inst.ID, action), Tenant: tenantID,
		Caller: peer.SystemInternal, Body: body, Timeout: e.writes,
		Header: key(fmt.Sprintf("stage-%s-%s-%d", action, inst.ID, inst.RecordVersion)),
	})
	return e.classify(err)
}

// engineTime is a base date as the engine stores it, cut to microseconds (§16.2.1).
func engineTime(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

func key(k string) http.Header {
	return http.Header{"Idempotency-Key": {k}}
}

var refusals = map[string]bool{
	"ASSIGNEE_INELIGIBLE": true, "OVERRIDE_MAP_INVALID": true, "VERSION_NOT_FOUND": true,
	"VERSION_NOT_PUBLISHED": true, "VERSION_INVALID": true,
}

// engineCodes are the refusals the engine's mapping of §16.2.1 names. A refusal with another code is unmapped
// (§16.1.5 rule 4).
var engineCodes = map[string]bool{
	"RECORD_VERSION_CONFLICT": true, "INVALID_TASK_STATE": true, "TASK_ALREADY_CLAIMED": true, "NODE_ALREADY_RESOLVED": true,
	"INSTANCE_ALREADY_TERMINAL": true, "INVALID_INSTANCE_STATE": true, "NOT_ASSIGNEE": true, "TASK_NOT_FOUND": true,
	"INSTANCE_NOT_FOUND": true, "WAIT_NOT_FOUND": true, "NOT_WAITING": true, "OVERRIDE_NO_OP": true,
	"FORCE_BACK_NO_SAVED_BRANCH": true, "TARGET_NODE_NOT_FOUND": true,
	"ASSIGNEE_INELIGIBLE": true, "OVERRIDE_MAP_INVALID": true, "VERSION_NOT_FOUND": true,
	"VERSION_NOT_PUBLISHED": true, "VERSION_INVALID": true, "TENANT_NOT_ACTIVE": true, "DUPLICATE_BUSINESS_KEY": true,
	"IDEMPOTENCY_KEY_REPLAY": true,
}

// classifyStep is classify for a step action. §16.2.1 maps WAIT_NOT_FOUND and NOT_WAITING to a receive-step completion
// only, and of the refusals only ASSIGNEE_INELIGIBLE and OVERRIDE_MAP_INVALID to a step action, so any other refusal is
// unmapped there.
func (e *Execution) classifyStep(err error) error {
	out := e.classify(err)
	var ee *portlc.EngineError
	var se *peer.StatusError
	if !errors.As(out, &ee) || !errors.As(err, &se) {
		return out
	}
	waits := ee.Code == "WAIT_NOT_FOUND" || ee.Code == "NOT_WAITING"
	refused := ee.Kind == portlc.EngineRefused && ee.Code != "ASSIGNEE_INELIGIBLE" && ee.Code != "OVERRIDE_MAP_INVALID"
	if !waits && !refused {
		return out
	}
	return &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: ee.Code, Err: e.peer.Unmapped(se)}
}

// classify maps the engine's answers to the kinds of §16.2.1. A refusal the table does not name is counted and
// carries 500 INTERNAL_ERROR, which a request answers and a job retries.
func (e *Execution) classify(err error) error {
	if err == nil {
		return nil
	}
	var se *peer.StatusError
	if !errors.As(err, &se) {
		return &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE", Err: err}
	}
	kind := portlc.EngineUnavailable
	switch {
	case se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden:
		kind = portlc.EngineForbidden
	case se.Code == "DUPLICATE_BUSINESS_KEY":
		kind = portlc.EngineDuplicate
	case se.Code == "INSTANCE_ALREADY_TERMINAL":
		kind = portlc.EngineAlreadyTerminal
	case se.Code == "INVALID_INSTANCE_STATE":
		kind = portlc.EngineInvalidState
	case refusals[se.Code]:
		kind = portlc.EngineRefused
	case !engineCodes[se.Code]:
		return &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: se.Code, Err: e.peer.Unmapped(se)}
	}
	return &portlc.EngineError{Kind: kind, Code: se.Code, NodeKeys: nodeKeys(se), Err: err}
}

// maxNodeKeys is the longest node_keys list the Tender Service's problem carries.
const maxNodeKeys = 200

// nodeKeys reads the nodes an ASSIGNEE_INELIGIBLE refusal names from the validationErrors of the engine's problem.
func nodeKeys(se *peer.StatusError) []string {
	if se.Code != "ASSIGNEE_INELIGIBLE" || len(se.Body) == 0 {
		return nil
	}
	p, err := problem.Decode(bytes.NewReader(se.Body))
	if err != nil {
		return nil
	}
	var keys []string
	for _, f := range p.ValidationErrors {
		if f.Field != "" && len(keys) < maxNodeKeys {
			keys = append(keys, f.Field)
		}
	}
	return keys
}
