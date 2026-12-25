//go:build e2e

package e2e_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// The departments every tenant's Org and Membership fake lists as active.
var (
	e2eEngDept = uuid.MustParse("0199a0e2-0000-7000-8000-00000000e001")
	e2eFinDept = uuid.MustParse("0199a0e2-0000-7000-8000-00000000f001")
)

// e2ePeers are the peer base URL variables of internal/config, each served by its own fake.
var e2ePeers = []string{"WORKFLOW_EXECUTION", "WORKFLOW_DEFINITION", "TENDER_ACL", "CATALOG", "ORG_MEMBERSHIP", "USER_PROFILE",
	"TOKEN_SERVICE", "ENTITLEMENTS", "LLM_GENERATION", "INGESTION", "DOMAIN_PROFILE", "AUDIT_LOG", "COMPANY_RECORDS", "TENDER_REPORTING"}

// e2eFakes are the HTTP peers of LLD §11, keyed by tenant so parallel tests never read each other's answers. A call no
// handler serves answers 404 E2E_FAKE_UNHANDLED and is recorded, so a test that reaches an unexpected peer fails loudly.
type e2eFakes struct {
	mu            sync.Mutex
	servers       map[string]*httptest.Server
	signature     *httptest.Server
	signatureHost string
	signatureCA   []byte
	image         []byte
	tenants       map[uuid.UUID]*e2eTenantFake
	workflows     map[uuid.UUID]*e2eWorkflow
	instances     map[uuid.UUID]*e2eInstance
	tasks         map[uuid.UUID]*e2eTask
	unhandled     []string
	renderer      *httptest.Server
	rendererURL   string
	converted     []string
}

// e2eTenantFake is one tenant's peer state.
type e2eTenantFake struct {
	f           *e2eFakes
	id          uuid.UUID
	profile     []byte
	templates   map[string][]byte
	version     string
	tenderBD    uuid.UUID
	principal   uuid.UUID
	extractions map[string]json.RawMessage
	requested   []map[string]any
	unhandled   []string
	// contacts are the client ids Company Records answers for a sender's address.
	contacts map[string][]uuid.UUID
}

// e2eNode is one node of a fake workflow version and the people its task goes to.
type e2eNode struct {
	// Wait makes the node a receive node: it opens no task and shows only in the instance's current_node_keys, and the
	// internal node completion ends it.
	Wait    bool
	Key     string
	Dept    uuid.UUID
	Level   string
	Tier    string
	Holders []uuid.UUID
}

type e2eWorkflow struct {
	id, version, tenant uuid.UUID
	nodes               []e2eNode
}

type e2eInstance struct {
	id, tenant, subject, business, version uuid.UUID
	status                                 string
	rv                                     int
	plan                                   []e2eNode
	next                                   int
	tasks                                  []*e2eTask
	signals                                []string
	// waiting is the receive node the instance holds.
	waiting string
}

type e2eTask struct {
	id, instance uuid.UUID
	node         string
	status       string
	rv           int
	holders      []uuid.UUID
	// pending is a completion the engine accepted with 202 and has not applied; it applies at the second read after the
	// 202, as the engine does some hundred milliseconds later. polled counts the reads since.
	pending   bool
	pendingBy uuid.UUID
	polled    bool
}

func e2eStartFakes() (*e2eFakes, error) {
	f := &e2eFakes{
		servers: map[string]*httptest.Server{}, tenants: map[uuid.UUID]*e2eTenantFake{}, workflows: map[uuid.UUID]*e2eWorkflow{},
		instances: map[uuid.UUID]*e2eInstance{}, tasks: map[uuid.UUID]*e2eTask{},
	}
	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	img.Set(1, 1, color.Black)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	f.image = buf.Bytes()
	routes := map[string]func(*http.ServeMux){
		"WORKFLOW_EXECUTION": f.engineRoutes, "WORKFLOW_DEFINITION": f.definitionRoutes, "TENDER_ACL": f.aclRoutes,
		"CATALOG": f.catalogRoutes, "ORG_MEMBERSHIP": f.orgRoutes, "USER_PROFILE": f.profileRoutes, "TOKEN_SERVICE": f.tokenRoutes,
		"ENTITLEMENTS": f.entitlementRoutes, "LLM_GENERATION": f.generationRoutes, "INGESTION": f.ingestionRoutes,
		"DOMAIN_PROFILE": f.domainProfileRoutes, "AUDIT_LOG": f.auditLogRoutes,
		"COMPANY_RECORDS": f.companyRecordsRoutes, "TENDER_REPORTING": func(*http.ServeMux) {},
	}
	for _, name := range e2ePeers {
		mux := http.NewServeMux()
		routes[name](mux)
		mux.HandleFunc("/", f.unhandledCall(name))
		f.servers[name] = httptest.NewServer(mux)
	}
	f.signature = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/signatures/") {
			f.unhandledCall("SIGNATURE_IMAGE")(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(f.image)
	}))
	f.signatureHost = f.signature.Listener.Addr().String()
	f.renderer = httptest.NewServer(http.HandlerFunc(f.convert))
	f.rendererURL = f.renderer.URL
	f.signatureCA = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.signature.Certificate().Raw})
	return f, nil
}

func (f *e2eFakes) close() {
	for _, s := range f.servers {
		s.Close()
	}
	f.signature.Close()
	f.renderer.Close()
}

func (f *e2eFakes) baseURLs() map[string]string {
	out := map[string]string{}
	for name, s := range f.servers {
		out[name+"_BASE_URL"] = s.URL
	}
	return out
}

// register gives a tenant its Domain Profile and its system departments.
func (f *e2eFakes) register(tenant uuid.UUID, profileJSON string) *e2eTenantFake {
	var head struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal([]byte(profileJSON), &head)
	tf := &e2eTenantFake{f: f, id: tenant, profile: []byte(profileJSON), version: head.Version, tenderBD: uuid.New(), principal: uuid.New(),
		extractions: map[string]json.RawMessage{}}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants[tenant] = tf
	return tf
}

func (tf *e2eTenantFake) serveTemplate(id, version string, file []byte) {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	tf.templates = map[string][]byte{id + "@" + version: file}
}

func (tf *e2eTenantFake) unhandledCalls() []string {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	return slices.Clone(tf.unhandled)
}

// tenantOf finds the tenant of a call: the identity header, the tenant path segment, the tenant_id query parameter or
// the tenant_id body field of a system call that carries no tenant header.
func (f *e2eFakes) tenantOf(r *http.Request) *e2eTenantFake {
	candidates := []string{r.Header.Get("x-tenant-id"), r.URL.Query().Get("tenant_id"), r.PathValue("tenant")}
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var body struct {
			TenantID string `json:"tenant_id"`
		}
		if json.Unmarshal(b, &body) == nil {
			candidates = append(candidates, body.TenantID)
		}
	}
	parts := strings.Split(r.URL.Path, "/")
	for i, p := range parts {
		if p == "tenants" && i+1 < len(parts) {
			candidates = append(candidates, parts[i+1])
		}
	}
	for _, c := range candidates {
		if id, err := uuid.Parse(c); err == nil {
			if tf := f.tenants[id]; tf != nil {
				return tf
			}
		}
	}
	return nil
}

func (f *e2eFakes) unhandledCall(peer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		call := peer + " " + r.Method + " " + r.URL.RequestURI()
		if tf := f.tenantOf(r); tf != nil {
			tf.unhandled = append(tf.unhandled, call)
		} else {
			f.unhandled = append(f.unhandled, call)
		}
		f.mu.Unlock()
		e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "E2E_FAKE_UNHANDLED", "detail": call})
	}
}

func e2eWrite(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func e2eDecode(r *http.Request) map[string]any {
	var out map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &out)
	return out
}

// locked serves a handler under the fakes' lock with the caller's tenant, or answers 404 for a tenant no test made.
func (f *e2eFakes) locked(peer string, h func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		tf := f.tenantOf(r)
		if tf == nil {
			f.mu.Unlock()
			f.unhandledCall(peer)(w, r)
			return
		}
		defer f.mu.Unlock()
		h(w, r, tf)
	}
}

func (f *e2eFakes) companyRecordsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/internal/tenants/{tenant}/clients:match",
		f.locked("COMPANY_RECORDS", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			address, _ := e2eDecode(r)["address"].(string)
			e2eWrite(w, http.StatusOK, map[string]any{"client_ids": append([]uuid.UUID{}, tf.contacts[address]...)})
		}))
}

func (tf *e2eTenantFake) contact(address string, client uuid.UUID) {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	tf.contacts = map[string][]uuid.UUID{address: {client}}
}

// workflow registers a published workflow of the tenant with the given nodes; a task of a node goes to its holders.
func (tf *e2eTenantFake) workflow(nodes ...e2eNode) uuid.UUID {
	wf := &e2eWorkflow{id: uuid.New(), version: uuid.New(), tenant: tf.id, nodes: nodes}
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	tf.f.workflows[wf.id] = wf
	return wf.id
}

// instanceOf answers the engine instance a Stage started, by the Stage id the service sends as the business key.
func (tf *e2eTenantFake) instanceOf(stage uuid.UUID) (uuid.UUID, bool) {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	for _, in := range tf.f.instances {
		if in.tenant == tf.id && in.business == stage {
			return in.id, true
		}
	}
	return uuid.Nil, false
}

// openTask answers the open task of an instance and its node.
func (tf *e2eTenantFake) openTask(instance uuid.UUID) (uuid.UUID, string, bool) {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	in := tf.f.instances[instance]
	if in == nil {
		return uuid.Nil, "", false
	}
	for _, task := range in.tasks {
		if task.status == "READY" {
			return task.id, task.node, true
		}
	}
	return uuid.Nil, "", false
}

// instanceStatus answers an instance's status and the signals the service sent it.
func (tf *e2eTenantFake) instanceStatus(instance uuid.UUID) (string, []string) {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	in := tf.f.instances[instance]
	if in == nil {
		return "", nil
	}
	return in.status, slices.Clone(in.signals)
}

// extraction sets what the generation service answers for an artefact version, as the ExtractionCompleted event names it.
func (tf *e2eTenantFake) extraction(artefact, version string, body any) {
	b, _ := json.Marshal(body)
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	tf.extractions[artefact+"/"+version] = b
}

// extractionRequests answers the extraction starts the service sent for the tenant.
func (tf *e2eTenantFake) extractionRequests() []map[string]any {
	tf.f.mu.Lock()
	defer tf.f.mu.Unlock()
	return slices.Clone(tf.requested)
}

// open opens the task of the instance's next node, or completes the instance after its last node.
func (in *e2eInstance) open(f *e2eFakes) {
	if in.next >= len(in.plan) {
		in.status = "COMPLETED"
		in.rv++
		return
	}
	n := in.plan[in.next]
	in.next++
	if n.Wait {
		in.waiting = n.Key
		in.rv++
		return
	}
	task := &e2eTask{id: uuid.New(), instance: in.id, node: n.Key, status: "READY", rv: 1, holders: slices.Clone(n.Holders)}
	in.tasks = append(in.tasks, task)
	f.tasks[task.id] = task
	in.rv++
}

// live are the nodes of the open tasks and the receive node the instance holds, which has no task.
func (in *e2eInstance) live() []string {
	var out []string
	for _, t := range in.tasks {
		if t.status == "READY" {
			out = append(out, t.node)
		}
	}
	if in.waiting != "" {
		out = append(out, in.waiting)
	}
	return out
}

func (t *e2eTask) json() map[string]any {
	assignments := make([]map[string]any, len(t.holders))
	for i, h := range t.holders {
		a := map[string]any{"user_id": h, "is_active": true}
		if t.status == "COMPLETED" {
			a["completed_at"] = "2026-01-01T00:00:00Z"
		}
		assignments[i] = a
	}
	return map[string]any{"id": t.id, "workflow_instance_id": t.instance, "node_key": t.node, "status": t.status,
		"record_version": t.rv, "assignments": assignments}
}

func (in *e2eInstance) json() map[string]any {
	tasks := make([]map[string]any, len(in.tasks))
	for i, t := range in.tasks {
		tasks[i] = t.json()
	}
	return map[string]any{"id": in.id, "subject_id": in.subject, "business_key": in.business, "status": in.status,
		"record_version": in.rv, "current_node_keys": in.live(), "tasks": tasks}
}

// settle applies the completions the engine accepted: the first read after the 202 shows the old state and the second
// shows the applied one, so a service that reads back once at once sees the task open.
func (f *e2eFakes) settle(instance uuid.UUID) {
	in := f.instances[instance]
	if in == nil {
		return
	}
	for _, t := range in.tasks {
		switch {
		case !t.pending:
		case !t.polled:
			t.polled = true
		default:
			t.pending, t.polled = false, false
			if t.pendingBy != uuid.Nil {
				t.holders = []uuid.UUID{t.pendingBy}
			}
			f.complete(t)
		}
	}
}

// complete closes a task and opens the next node, as a sequential workflow does.
func (f *e2eFakes) complete(task *e2eTask) {
	task.status = "COMPLETED"
	task.rv++
	if in := f.instances[task.instance]; in != nil {
		in.open(f)
	}
}

func (f *e2eFakes) engineRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/instances", f.locked("WORKFLOW_EXECUTION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
		body := e2eDecode(r)
		if body["subject_type"] != "tender" {
			e2eWrite(w, http.StatusBadRequest, map[string]any{"errorCode": "BAD_REQUEST"})
			return
		}
		version, _ := uuid.Parse(body["workflow_version_id"].(string))
		subject, _ := uuid.Parse(body["subject_id"].(string))
		business, _ := uuid.Parse(body["business_key"].(string))
		for _, in := range f.instances {
			if in.tenant == tf.id && in.business == business {
				e2eWrite(w, http.StatusCreated, in.json())
				return
			}
		}
		var plan []e2eNode
		for _, wf := range f.workflows {
			if wf.version == version {
				plan = wf.nodes
			}
		}
		if plan == nil {
			e2eWrite(w, http.StatusUnprocessableEntity, map[string]any{"errorCode": "VERSION_NOT_FOUND"})
			return
		}
		in := &e2eInstance{id: uuid.New(), tenant: tf.id, subject: subject, business: business, version: version, status: "RUNNING", plan: plan}
		in.open(f)
		f.instances[in.id] = in
		e2eWrite(w, http.StatusCreated, in.json())
	}))
	instance := func(h func(w http.ResponseWriter, r *http.Request, in *e2eInstance)) http.HandlerFunc {
		return f.locked("WORKFLOW_EXECUTION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			id, _ := uuid.Parse(r.PathValue("id"))
			in := f.instances[id]
			if in == nil || in.tenant != tf.id {
				e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "INSTANCE_NOT_FOUND"})
				return
			}
			if r.Method == http.MethodGet {
				f.settle(in.id)
			}
			h(w, r, in)
		})
	}
	mux.HandleFunc("GET /api/v1/instances/{id}", instance(func(w http.ResponseWriter, _ *http.Request, in *e2eInstance) {
		e2eWrite(w, http.StatusOK, in.json())
	}))
	mux.HandleFunc("GET /api/v1/internal/instances/{id}", instance(func(w http.ResponseWriter, _ *http.Request, in *e2eInstance) {
		e2eWrite(w, http.StatusOK, in.json())
	}))
	mux.HandleFunc("POST /api/v1/internal/instances/{id}/{signal}", instance(func(w http.ResponseWriter, r *http.Request, in *e2eInstance) {
		signal := r.PathValue("signal")
		in.signals = append(in.signals, signal)
		switch signal {
		case "pause":
			in.status = "PAUSED"
		case "resume":
			in.status = "RUNNING"
		case "cancel":
			in.status = "TERMINATED"
		}
		in.rv++
		w.WriteHeader(http.StatusAccepted)
	}))
	mux.HandleFunc("GET /api/v1/internal/instances", f.locked("WORKFLOW_EXECUTION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
		q := r.URL.Query()
		items := []map[string]any{}
		for _, in := range f.instances {
			if in.tenant != tf.id || (q.Get("business_key") != "" && in.business.String() != q.Get("business_key")) {
				continue
			}
			if q.Get("business_key") == "" && (in.status == "COMPLETED" || in.status == "TERMINATED" || in.status == "FAILED") {
				continue
			}
			items = append(items, in.json())
		}
		e2eWrite(w, http.StatusOK, map[string]any{"items": items, "next_cursor": ""})
	}))
	task := func(h func(w http.ResponseWriter, r *http.Request, t *e2eTask)) http.HandlerFunc {
		return f.locked("WORKFLOW_EXECUTION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			id, _ := uuid.Parse(r.PathValue("id"))
			t := f.tasks[id]
			if t == nil || f.instances[t.instance].tenant != tf.id {
				e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "TASK_NOT_FOUND"})
				return
			}
			if r.Method == http.MethodGet {
				f.settle(t.instance)
			}
			h(w, r, t)
		})
	}
	// The public task read admits a caller with a role or an assignment at the task, as the engine does: a person with no
	// role who is not assigned, and the system caller, are refused.
	mux.HandleFunc("GET /api/v1/tasks/{id}", task(func(w http.ResponseWriter, r *http.Request, t *e2eTask) {
		user := r.Header.Get("x-user-id")
		assigned := slices.ContainsFunc(t.holders, func(h uuid.UUID) bool { return h.String() == user })
		if user == "iam-system" || (!assigned && strings.TrimSpace(r.Header.Get("x-tenant-roles")) == "") {
			e2eWrite(w, http.StatusForbidden, map[string]any{"errorCode": "FORBIDDEN"})
			return
		}
		e2eWrite(w, http.StatusOK, t.json())
	}))
	mux.HandleFunc("GET /api/v1/internal/tasks/{id}", task(func(w http.ResponseWriter, r *http.Request, t *e2eTask) {
		if r.Header.Get("x-user-id") != "iam-system" || r.URL.Query().Get("tenant_id") == "" {
			e2eWrite(w, http.StatusForbidden, map[string]any{"errorCode": "FORBIDDEN"})
			return
		}
		e2eWrite(w, http.StatusOK, t.json())
	}))
	mux.HandleFunc("POST /api/v1/tasks/{id}/complete", task(func(w http.ResponseWriter, _ *http.Request, t *e2eTask) {
		if t.status != "READY" {
			e2eWrite(w, http.StatusConflict, map[string]any{"errorCode": "INVALID_TASK_STATE"})
			return
		}
		t.pending = true
		w.WriteHeader(http.StatusAccepted)
	}))
	// The internal completions admit only the system caller, and name the tenant in the body.
	mux.HandleFunc("POST /api/v1/internal/tasks/{id}/complete", task(func(w http.ResponseWriter, r *http.Request, t *e2eTask) {
		body := e2eDecode(r)
		by, err := uuid.Parse(fmt.Sprint(body["completed_by_user_id"]))
		if r.Header.Get("x-user-id") != "iam-system" || err != nil || body["tenant_id"] == nil {
			e2eWrite(w, http.StatusBadRequest, map[string]any{"errorCode": "BAD_REQUEST"})
			return
		}
		if t.status != "READY" {
			e2eWrite(w, http.StatusConflict, map[string]any{"errorCode": "INVALID_TASK_STATE"})
			return
		}
		t.pending, t.pendingBy = true, by
		w.WriteHeader(http.StatusAccepted)
	}))
	mux.HandleFunc("POST /api/v1/internal/instances/{id}/nodes/{node}/complete", instance(func(w http.ResponseWriter, r *http.Request, in *e2eInstance) {
		if r.Header.Get("x-user-id") != "iam-system" || e2eDecode(r)["tenant_id"] == nil {
			e2eWrite(w, http.StatusBadRequest, map[string]any{"errorCode": "BAD_REQUEST"})
			return
		}
		if in.waiting != "" && in.waiting == r.PathValue("node") {
			in.waiting = ""
			in.open(f)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		for _, t := range in.tasks {
			if t.node == r.PathValue("node") && t.status == "READY" {
				f.complete(t)
				w.WriteHeader(http.StatusAccepted)
				return
			}
		}
		e2eWrite(w, http.StatusConflict, map[string]any{"errorCode": "NOT_WAITING"})
	}))
	// The engine refuses the system caller on the public task list and admits only it on the internal one.
	mux.HandleFunc("GET /api/v1/tasks", f.locked("WORKFLOW_EXECUTION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
		if r.Header.Get("x-user-id") == "iam-system" {
			e2eWrite(w, http.StatusUnauthorized, map[string]any{"errorCode": "UNAUTHENTICATED"})
			return
		}
		f.listTasks(w, r, tf)
	}))
	mux.HandleFunc("GET /api/v1/internal/tasks", f.locked("WORKFLOW_EXECUTION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
		if r.Header.Get("x-user-id") != "iam-system" {
			e2eWrite(w, http.StatusForbidden, map[string]any{"errorCode": "FORBIDDEN"})
			return
		}
		f.listTasks(w, r, tf)
	}))
}

// listTasks answers a task list of the tenant. The fake never vacates an assignment, so include_vacated changes nothing.
func (f *e2eFakes) listTasks(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
	q := r.URL.Query()
	items := []map[string]any{}
	for _, in := range f.instances {
		if in.tenant == tf.id {
			f.settle(in.id)
		}
		if in.tenant != tf.id || (q.Get("instance_id") != "" && in.id.String() != q.Get("instance_id")) {
			continue
		}
		for _, t := range in.tasks {
			if q.Get("status") != "" && t.status != q.Get("status") {
				continue
			}
			if a := q.Get("assignee_user_id"); a != "" && !slices.ContainsFunc(t.holders, func(h uuid.UUID) bool { return h.String() == a }) {
				continue
			}
			items = append(items, t.json())
		}
	}
	e2eWrite(w, http.StatusOK, map[string]any{"items": items, "next_cursor": ""})
}

func (f *e2eFakes) definitionRoutes(mux *http.ServeMux) {
	workflow := func(h func(w http.ResponseWriter, r *http.Request, wf *e2eWorkflow)) http.HandlerFunc {
		return f.locked("WORKFLOW_DEFINITION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			id, _ := uuid.Parse(r.PathValue("wf"))
			wf := f.workflows[id]
			if wf == nil || wf.tenant != tf.id {
				e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "WORKFLOW_NOT_FOUND"})
				return
			}
			h(w, r, wf)
		})
	}
	mux.HandleFunc("GET /api/v1/workflows/{wf}", workflow(func(w http.ResponseWriter, _ *http.Request, wf *e2eWorkflow) {
		e2eWrite(w, http.StatusOK, map[string]any{"id": wf.id, "active_version_id": wf.version})
	}))
	mux.HandleFunc("GET /api/v1/workflows/{wf}/versions/{ver}/nodes", workflow(func(w http.ResponseWriter, _ *http.Request, wf *e2eWorkflow) {
		nodes := make([]map[string]any, len(wf.nodes))
		for i, n := range wf.nodes {
			dept := map[string]any{"iam_department_id": nil}
			if n.Dept != uuid.Nil {
				dept["iam_department_id"] = n.Dept
			}
			successors := []string{}
			if i+1 < len(wf.nodes) {
				successors = append(successors, wf.nodes[i+1].Key)
			}
			nodes[i] = map[string]any{"node_key": n.Key, "role_level": n.Level, "department": dept, "extras": map[string]any{"tier": n.Tier}, "successors": successors}
		}
		e2eWrite(w, http.StatusOK, map[string]any{"nodes": nodes})
	}))
}

func (f *e2eFakes) aclRoutes(mux *http.ServeMux) {
	grant := map[string]any{"has_access": true, "access_level": "approve", "expires_at": nil}
	mux.HandleFunc("GET /internal/tenants/{tenant}/tenders/{tender}/acl/{user}", f.locked("TENDER_ACL",
		func(w http.ResponseWriter, _ *http.Request, _ *e2eTenantFake) { e2eWrite(w, http.StatusOK, grant) }))
	mux.HandleFunc("POST /internal/tenants/{tenant}/acl/batch-check", f.locked("TENDER_ACL",
		func(w http.ResponseWriter, r *http.Request, _ *e2eTenantFake) {
			items, _ := e2eDecode(r)["items"].([]any)
			results := make([]map[string]any, len(items))
			for i := range results {
				results[i] = grant
			}
			e2eWrite(w, http.StatusOK, map[string]any{"results": results})
		}))
	// The person list admits a Tender Admin, Tenant Admin or Tenant Owner and refuses the system caller; the internal
	// list admits only the system caller.
	mux.HandleFunc("GET /api/v1/tenants/{tenant}/tenders/{tender}/acl", f.locked("TENDER_ACL",
		func(w http.ResponseWriter, r *http.Request, _ *e2eTenantFake) {
			if r.Header.Get("x-user-id") == "iam-system" {
				e2eWrite(w, http.StatusForbidden, map[string]any{"errorCode": "INSUFFICIENT_ROLE"})
				return
			}
			e2eWrite(w, http.StatusOK, map[string]any{"entries": []any{}, "has_more": false})
		}))
	mux.HandleFunc("GET /internal/tenants/{tenant}/tenders/{tender}/acl", f.locked("TENDER_ACL",
		func(w http.ResponseWriter, r *http.Request, _ *e2eTenantFake) {
			if r.Header.Get("x-user-id") != "iam-system" {
				e2eWrite(w, http.StatusForbidden, map[string]any{"errorCode": "FORBIDDEN"})
				return
			}
			e2eWrite(w, http.StatusOK, map[string]any{"entries": []any{}, "has_more": false})
		}))
}

func (f *e2eFakes) catalogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/departments", f.locked("CATALOG", func(w http.ResponseWriter, _ *http.Request, tf *e2eTenantFake) {
		e2eWrite(w, http.StatusOK, map[string]any{"departments": []map[string]any{{"id": tf.tenderBD, "code": "TENDER_BD"}}})
	}))
	mux.HandleFunc("GET /api/v1/internal/roles", f.locked("CATALOG", func(w http.ResponseWriter, _ *http.Request, _ *e2eTenantFake) {
		role := func(id, name string, active bool) map[string]any {
			return map[string]any{"id": id, "name": name, "display_name": name, "tenant_id": nil, "requires_mfa": false,
				"is_active": active, "is_assignable": true}
		}
		e2eWrite(w, http.StatusOK, map[string]any{"roles": []map[string]any{
			role("0e2e0000-0000-4000-8000-00000000d1d1", "director", true),
			role("0e2e0000-0000-4000-8000-00000000d2d2", "managing_director", true),
			role("0e2e0000-0000-4000-8000-00000000d3d3", "former_head", false),
		}})
	}))
}

func (f *e2eFakes) orgRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/tenants/{tenant}/departments", f.locked("ORG_MEMBERSHIP",
		func(w http.ResponseWriter, _ *http.Request, _ *e2eTenantFake) {
			e2eWrite(w, http.StatusOK, map[string]any{"items": []map[string]any{
				{"department_id": e2eEngDept, "name": "Engineering", "is_active": true},
				{"department_id": e2eFinDept, "name": "Finance", "is_active": true},
			}})
		}))
}

// auditLogRoutes answers the restore reconciliation's tenant entry read with no entries, for every tenant.
func (f *e2eFakes) auditLogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/audit/events", func(w http.ResponseWriter, _ *http.Request) {
		e2eWrite(w, http.StatusOK, map[string]any{"events": []any{}, "next_cursor": nil})
	})
}

func (f *e2eFakes) profileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/users/{user}/signature", f.locked("USER_PROFILE",
		func(w http.ResponseWriter, r *http.Request, _ *e2eTenantFake) {
			sum := sha256.Sum256(f.image)
			e2eWrite(w, http.StatusOK, map[string]any{
				"signature_url":        "https://" + f.signatureHost + "/signatures/" + r.PathValue("user") + ".png",
				"signature_image_hash": hex.EncodeToString(sum[:]),
			})
		}))
}

func (f *e2eFakes) tokenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/tenants/{tenant}/service-accounts/platform-automation", f.locked("TOKEN_SERVICE",
		func(w http.ResponseWriter, _ *http.Request, tf *e2eTenantFake) {
			e2eWrite(w, http.StatusOK, map[string]any{"principal_id": tf.principal, "principal_sub": "platform-automation", "status": "active",
				"record_version": 1})
		}))
}

func (f *e2eFakes) entitlementRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/tenants/{tenant}/entitlements", f.locked("ENTITLEMENTS",
		func(w http.ResponseWriter, _ *http.Request, _ *e2eTenantFake) {
			e2eWrite(w, http.StatusOK, map[string]any{"version": "1", "plan": "enterprise", "state": "active", "feature_flags": []string{},
				"limits": map[string]any{"concurrent_tender_limit": map[string]any{"value": nil}}})
		}))
}

func (f *e2eFakes) generationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/extractions/async", f.locked("LLM_GENERATION", func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
		tf.requested = append(tf.requested, e2eDecode(r))
		w.WriteHeader(http.StatusAccepted)
	}))
	mux.HandleFunc("GET /api/v1/artefacts/{artefact}/versions/{version}", f.locked("LLM_GENERATION",
		func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			b, ok := tf.extractions[r.PathValue("artefact")+"/"+r.PathValue("version")]
			if !ok {
				e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "ARTEFACT_NOT_FOUND"})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		}))
}

func (f *e2eFakes) ingestionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/reindex/{version}", f.locked("INGESTION", func(w http.ResponseWriter, _ *http.Request, _ *e2eTenantFake) {
		w.WriteHeader(http.StatusAccepted)
	}))
}

func (f *e2eFakes) domainProfileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/internal/tenants/{tenant}/domains/tender/profile", f.locked("DOMAIN_PROFILE",
		func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			if v := r.URL.Query().Get("version"); v != "" && v != tf.version {
				e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "PROFILE_VERSION_NOT_FOUND"})
				return
			}
			if r.URL.Query().Get("held_version") == tf.version {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(tf.profile)
		}))
	mux.HandleFunc("GET /api/v1/internal/tenants/{tenant}/domains/tender/rendering-templates/{template}/versions/{version}/content", f.locked("DOMAIN_PROFILE",
		func(w http.ResponseWriter, r *http.Request, tf *e2eTenantFake) {
			file, ok := tf.templates[r.PathValue("template")+"@"+r.PathValue("version")]
			if !ok {
				e2eWrite(w, http.StatusNotFound, map[string]any{"errorCode": "RENDERING_TEMPLATE_NOT_FOUND"})
				return
			}
			_, _ = w.Write(file)
		}))
}

// convert stands in for the renderer pod: it answers a PDF of the text of the Word file it got. The real converter is
// covered in test/integration.
func (f *e2eFakes) convert(w http.ResponseWriter, r *http.Request) {
	file, _, err := r.FormFile("files")
	if r.URL.Path != "/forms/libreoffice/convert" || err != nil {
		f.unhandledCall("RENDERER")(w, r)
		return
	}
	body, _ := io.ReadAll(file)
	text, err := e2eWordText(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	pdf, err := svcseal.Plain(portauth.RenderSource{Title: "Converted", Sections: []portauth.RenderSection{{Title: "Text", Text: text}}})
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.converted = append(f.converted, text)
	f.mu.Unlock()
	_, _ = w.Write(pdf)
}

// convertedWith reports whether a converted file held every text.
func (f *e2eFakes) convertedWith(texts ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.converted, func(got string) bool {
		return !slices.ContainsFunc(texts, func(want string) bool { return !strings.Contains(got, want) })
	})
}

var e2eTag = regexp.MustCompile(`<[^>]*>`)

func e2eWordText(file []byte) (string, error) {
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return "", err
	}
	part, err := z.Open("word/document.xml")
	if err != nil {
		return "", err
	}
	xml, err := io.ReadAll(part)
	return strings.TrimSpace(e2eTag.ReplaceAllString(strings.ReplaceAll(string(xml), "</w:p>", "\n"), "")), err
}

// e2eWordTemplate is a company template with a Section block after its opening paragraph.
func e2eWordTemplate(t *testing.T, opening string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	var body strings.Builder
	for _, s := range []string{opening, "{{#sections}}", "{{section.title}}", "{{section.text}}", "{{/sections}}"} {
		body.WriteString(`<w:p><w:r><w:t>` + s + `</w:t></w:r></w:p>`)
	}
	for name, part := range map[string]string{
		"[Content_Types].xml": `<Types><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` + body.String() + `</w:body></w:document>`,
	} {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, part)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	return buf.Bytes()
}
