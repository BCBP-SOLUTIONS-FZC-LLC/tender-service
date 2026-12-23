//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// engineTask is one workflow task of lateEngine.
type engineTask struct {
	instance, holder uuid.UUID
	node             string
	accepted         bool
	reads            int
}

// lateEngine answers a completion 202 and shows the task open for the next two reads, as an engine that applies an
// accepted signal after its answer does (LLD §16.2.1).
type lateEngine struct {
	mu    sync.Mutex
	tasks map[uuid.UUID]*engineTask
}

const readsBeforeApplied = 2

func (e *lateEngine) view(id uuid.UUID, t *engineTask) map[string]any {
	status, assignment := "READY", map[string]any{"user_id": t.holder, "is_active": true}
	if t.accepted && t.reads > readsBeforeApplied {
		status, assignment["completed_at"] = "COMPLETED", time.Unix(1_800_000_000, 0).UTC()
	}
	return map[string]any{
		"id": id, "workflow_instance_id": t.instance, "node_key": t.node, "status": status, "record_version": 2,
		"assignments": []map[string]any{assignment},
	}
}

func (e *lateEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	for id, t := range e.tasks {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/instances/"+t.instance.String():
			_ = json.NewEncoder(w).Encode(map[string]any{"id": t.instance, "status": "RUNNING", "record_version": 1, "tasks": []any{e.view(id, t)}})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/tasks/"+id.String():
			if t.accepted {
				t.reads++
			}
			_ = json.NewEncoder(w).Encode(e.view(id, t))
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/tasks/"+id.String()+"/complete":
			t.accepted = true
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

const stepRolePassword = "decision-step"

// stepDatabase is a migrated database of this test's own, with the admin's and the loop role's connection strings.
func stepDatabase(t *testing.T) (adminDSN, loopDSN string) {
	t.Helper()
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, "postgres:19.0-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f",
		tcpostgres.WithDatabase("tender"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(3*time.Minute)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	adminDSN, err = c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, postgres.Migrate(ctx, adminDSN, migrations.FS, nopLog{}))
	stepExec(t, adminDSN, fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", postgres.RoleLoop, stepRolePassword))
	u, err := url.Parse(adminDSN)
	require.NoError(t, err)
	return adminDSN, fmt.Sprintf("postgres://%s:%s@%s/tender?sslmode=disable", postgres.RoleLoop, stepRolePassword, u.Host)
}

// stepAdmin runs fn as the superuser, which no row-level security policy limits.
func stepAdmin(t *testing.T, adminDSN string, fn func(context.Context, pgx.Tx) error) {
	t.Helper()
	pool, err := pgcommon.NewPool(context.Background(), pgcommon.Config{DSN: adminDSN, PoolName: "admin", MaxConns: 1})
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, pgcommon.RunInTx(context.Background(), pool, pgx.TxOptions{}, fn))
}

func stepExec(t *testing.T, adminDSN, sql string, args ...any) {
	t.Helper()
	stepAdmin(t, adminDSN, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// stepConfig is the decision step job's configuration over the database and the engine. Every other peer refuses.
func stepConfig(t *testing.T, loopDSN, engineURL string) *config.Config {
	t.Helper()
	sealingEnv(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	ca, err := os.ReadFile(os.Getenv("TSA_TRUST_BUNDLE_ROOTS_FILE"))
	require.NoError(t, err)
	refused := "http://127.0.0.1:1"
	env := map[string]string{
		"APP_ENV": "dev", "OTEL_EXPORTER_OTLP_ENDPOINT": "x", "LOOP_DATABASE_URL_FILE": write("loop", loopDSN),
		"VALKEY_ADDR": "127.0.0.1:1", "VALKEY_PASSWORD_FILE": write("valkey", "x"), "AWS_REGION": "us-east-1",
		"DOCUMENT_BUCKET": "documents", "ARTIFACT_BUCKET": "artifacts", "OBJECT_STORE_SIGNATURE_HOST": "signatures.invalid",
		"OPENBAO_ADDR": "https://127.0.0.1:1", "OPENBAO_CA_FILE": write("ca.pem", string(ca)), "TRANSIT_MOUNT": "transit",
		"TRANSIT_ERASURE_KEY_TEMPLATE": "erasure-{tenant_id}", "TRANSIT_DOCUMENT_KEY_TEMPLATE": "document-{tenant_id}",
		"TRANSIT_SEALING_KEY_TEMPLATE": "sealing-{tenant_id}", "TRANSIT_SEALING_CHAIN_PATH_TEMPLATE": "chain/{tenant_id}",
		"TSA_URL": refused, "TSA_POLICY_OID": "1.2.3.4", "AUGMENTER_URL": refused, "SEALING_ALLOW_NO_SIGNING_BUNDLE": "true",
		"TSA_TRUST_BUNDLE_ROOTS_FILE": os.Getenv("TSA_TRUST_BUNDLE_ROOTS_FILE"), "RENDERER_BASE_URL": refused,
		"WORKFLOW_EXECUTION_BASE_URL": engineURL, "WORKFLOW_EXECUTION_READ_TIMEOUT": "30s", "WORKFLOW_EXECUTION_WRITE_TIMEOUT": "30s",
	}
	for _, p := range []string{"WORKFLOW_DEFINITION", "TENDER_ACL", "CATALOG", "ORG_MEMBERSHIP", "USER_PROFILE", "TOKEN_SERVICE", "ENTITLEMENTS",
		"LLM_GENERATION", "INGESTION", "DOMAIN_PROFILE", "AUDIT_LOG", "COMPANY_RECORDS", "TENDER_REPORTING",
		"CONVERTER"} {
		env[p+"_BASE_URL"] = refused
	}
	cfg, err := config.Load(config.Reconciler, config.MapSource(env))
	require.NoError(t, err)
	return cfg
}

// TestDecisionStepJobConfirmsCompletionsTheEngineAppliesLate runs the job over PostgreSQL against an engine that
// accepts each completion and applies it later: a sealed decision's step and an answered participation question are both
// confirmed in the one run (LLD §7.3.29 step 13, §7.4.9 step 8).
func TestDecisionStepJobConfirmsCompletionsTheEngineAppliesLate(t *testing.T) {
	adminDSN, loopDSN := stepDatabase(t)
	tenant, user := uuid.New(), uuid.New()
	decisionTask, questionTask := uuid.New(), uuid.New()
	engine := &lateEngine{tasks: map[uuid.UUID]*engineTask{
		decisionTask: {instance: uuid.New(), holder: user, node: "BidDecision"},
		questionTask: {instance: uuid.New(), holder: user, node: "Fin/Ask"},
	}}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)

	stage := func(task uuid.UUID) (tender, id uuid.UUID) {
		tender, id = uuid.New(), uuid.New()
		stepExec(t, adminDSN, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, tender, tenant)
		stepExec(t, adminDSN, `INSERT INTO stage (id, tenant_id, tender_id, stage_type, workflow_id, workflow_version_id, started_by_subject_id,
			workflow_instance_id, engine_applied) VALUES ($1, $2, $3, 'bid_no_bid', $4, $5, $6, $7, 'running')`,
			id, tenant, tender, uuid.New(), uuid.New(), user, engine.tasks[task].instance)
		return tender, id
	}
	decision, question := uuid.New(), uuid.New()
	decisionTender, decisionStage := stage(decisionTask)
	stepExec(t, adminDSN, `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, stage_id, step_key, accountable_subject_id,
		taken_at, auth_time, inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
		VALUES ($1, $2, $3, 'bid', 'bid', 'sealed', $4, 'BidDecision', $5, now(), now(), '{}', 'r', 'c', '\x00', 1, now() - interval '1 minute', 'p')`,
		decision, tenant, decisionTender, decisionStage, user)
	questionTender, questionStage := stage(questionTask)
	stepExec(t, adminDSN, `INSERT INTO participation_question (id, tenant_id, tender_id, stage_id, deliverable_key, department_id, node_key,
		profile_version, plan) VALUES ($1, $2, $3, $4, 'boq', $5, 'Fin/Ask', '1', '{}')`,
		question, tenant, questionTender, questionStage, uuid.New())
	stepExec(t, adminDSN, `UPDATE participation_question SET state = 'declined', answered_by_subject_id = $2,
		answered_at = now() - interval '1 minute' WHERE id = $1`, question, user)

	n, err := decisionStep(context.Background(), stepConfig(t, loopDSN, srv.URL), port.NopMetrics{}, nopLog{})

	require.NoError(t, err)
	assert.Equal(t, 2, n, "one participation step and one decision step are confirmed")
	var decided, answered bool
	stepAdmin(t, adminDSN, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT step_completed_at IS NOT NULL FROM decision_record WHERE id = $1),
			(SELECT step_completed_at IS NOT NULL FROM participation_question WHERE id = $2)`, decision, question).Scan(&decided, &answered)
	})
	assert.True(t, decided, "the decision records its confirmed completion")
	assert.True(t, answered, "the question records its confirmed completion")
}

// TestConnectorRecordsAreWiredWithAuthoringAndPartners checks the collaborators the sealed record of a connector send
// reads its partners and roled Deliverables from (LLD §7.4.15 step 13, §7.4.17 step 7). Sealing one needs a key store,
// so the wiring is read off the built service.
func TestConnectorRecordsAreWiredWithAuthoringAndPartners(t *testing.T) {
	cfg := stepConfig(t, "postgres://unused", "http://127.0.0.1:1")

	records, err := connectorRecords(context.Background(), cfg, nil, port.NopMetrics{}, nopLog{})

	require.NoError(t, err)
	deps := reflect.ValueOf(records).Elem().FieldByName("d").FieldByName("Submissions").Elem().FieldByName("d")
	for _, name := range strings.Fields("Authoring Partners") {
		assert.False(t, deps.FieldByName(name).IsNil(), name)
	}
}
