//go:build e2e

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tcexec "github.com/testcontainers/testcontainers-go/exec"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/pades"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/transit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/trust"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

// e2eEnvironment writes the secret files and returns the variables every binary reads (internal/config), pointed at
// the containers and the fakes. The loop and relay intervals are short so a test waits seconds, not the defaults.
func e2eEnvironment(dir string, infra *e2eInfra, fakes *e2eFakes) (map[string]string, error) {
	secrets := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return nil, err
	}
	files := map[string]string{
		"database_url":           e2eRoleDSN(infra, postgres.RoleApp),
		"loop_database_url":      e2eRoleDSN(infra, postgres.RoleLoop),
		"system_database_url":    e2eRoleDSN(infra, postgres.RoleSystem),
		"purge_database_url":     e2eRoleDSN(infra, postgres.RolePurge),
		"relay_database_url":     e2eRoleDSN(infra, postgres.RoleRelay),
		"migration_database_url": infra.adminDSN,
		"valkey_password":        e2eValkeyPass,
		"openbao_token":          e2eBaoToken,
		"signature-ca.pem":       string(fakes.signatureCA),
	}
	path := func(name string) string { return filepath.Join(secrets, name) }
	pki := func(name string) string { return filepath.Join(infra.pkiDir, name) }
	for name, content := range files {
		if err := os.WriteFile(path(name), []byte(content), 0o600); err != nil {
			return nil, err
		}
	}
	env := map[string]string{
		"APP_ENV": "local", "LOG_LEVEL": "info", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1", "OTEL_TRACES_EXPORTER": "none",
		"DATABASE_URL_FILE": path("database_url"), "LOOP_DATABASE_URL_FILE": path("loop_database_url"),
		"SYSTEM_DATABASE_URL_FILE": path("system_database_url"), "PURGE_DATABASE_URL_FILE": path("purge_database_url"),
		"OUTBOX_RELAY_DATABASE_URL_FILE": path("relay_database_url"), "MIGRATION_DATABASE_URL_FILE": path("migration_database_url"),
		"PG_BOUNCER_MODE": "false",
		"VALKEY_ADDR":     infra.valkey, "VALKEY_PASSWORD_FILE": path("valkey_password"),
		"TENDER_EVENTS_TOPIC_ARN": "arn:aws:sns:" + e2eRegion + ":" + e2eAccount + ":tender-events",
		"AWS_REGION":              e2eRegion, "AWS_ACCESS_KEY_ID": "minioadmin", "AWS_SECRET_ACCESS_KEY": "minioadmin",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL_S3": infra.minio, "AWS_ENDPOINT_URL_SNS": infra.floci,
		"AWS_ENDPOINT_URL_SQS": infra.floci, "AWS_ENDPOINT_URL_GLUE": infra.floci,
		"DOCUMENT_BUCKET": e2eDocuments, "ARTIFACT_BUCKET": e2eArtifacts,
		"OBJECT_STORE_SIGNATURE_HOST": fakes.signatureHost,
		"OPENBAO_ADDR":                infra.openbao, "OPENBAO_TOKEN_FILE": path("openbao_token"), "TRANSIT_MOUNT": "transit",
		"TRANSIT_ERASURE_KEY_TEMPLATE": "tender-erasure-{tenant_id}", "TRANSIT_SEALING_KEY_TEMPLATE": "tender-sealing-{tenant_id}",
		"TRANSIT_DOCUMENT_KEY_TEMPLATE":       "tender-document-{tenant_id}",
		"TRANSIT_SEALING_CHAIN_PATH_TEMPLATE": "secret/data/tender-sealing/{tenant_id}",
		"TSA_URL":                             infra.tsa, "TSA_POLICY_OID": e2eTSAPolicy,
		// The test PKI's root and intermediates anchor the timestamp tokens and the sealing certificates; the augmenter
		// fetches their OCSP answers from the same PKI.
		"TSA_TRUST_BUNDLE_ROOTS_FILE": pki("root.pem"), "TSA_TRUST_BUNDLE_INTERMEDIATES_FILE": pki("tsa-intermediate.pem"),
		"SEALING_TRUST_BUNDLE_ROOTS_FILE": pki("root.pem"), "SEALING_TRUST_BUNDLE_INTERMEDIATES_FILE": pki("sealing-intermediate.pem"),
		"AUGMENTER_URL": infra.augmenter,
		// The signature image host is a TLS fake; the server trusts its certificate through the default transport.
		"SSL_CERT_FILE":  path("signature-ca.pem"),
		"CALLER_GATEWAY": "gateway/envoy-gateway", "CALLER_DELEGATION": "iam/iam-delegation",
		"CALLER_NOTIFICATION_ROUTER": "notification/notification-router", "CALLER_NOTIFICATION_DISPATCHER": "notification/notification-dispatcher", "CALLER_OPERATOR": "tender-ops/tender-operator",
		"CALLER_COMPANY_RECORDS": "tender-app/company-records", "CALLER_TENDER_REPORTING": "tender-app/tender-reporting",
		"CALLER_MAIL_INTAKE": "tender-app/email-ingestion-service",
		// No e2e flow converts a file, so the converter address is the refused port.
		"CONVERTER_BASE_URL": "http://127.0.0.1:1", "RENDERER_BASE_URL": fakes.rendererURL, "TENANT_EXPORT_LINK_BASE_URL": "https://app.example/tenant-export", "TENANT_EXPORT_WINDOW": "720h",
		"LOOP_INTERVAL": "200ms", "LOOP_PASS_BUDGET": "20s", "OUTBOX_POLL_INTERVAL": "200ms",
		"ENGINE_RETRY_BASE": "1s", "EXTRACTION_RETRY_BASE": "1s", "EXTRACTION_COALESCE_WINDOW": "0s",
		"INBOX_VISIBILITY_TIMEOUT": "5s",
		"REQUEST_DEADLINE":         "30s", "SEALING_REQUEST_DEADLINE": "20s",
	}
	for name, q := range e2eQueues {
		env[name] = infra.floci + "/" + e2eAccount + "/" + q
	}
	maps.Copy(env, fakes.baseURLs())
	return env, nil
}

func e2eRoleDSN(infra *e2eInfra, role string) string {
	return fmt.Sprintf("postgres://%s:%s@%s:%s/tender?sslmode=disable", role, e2eRolePassword, infra.pgHost, infra.pgPort)
}

// e2eMigrate applies the migrations with the real cmd/migrate binary, then gives the login roles the passwords and the
// grants that the platform gives them outside the migrations (the relay role and its outbox grants).
func e2eMigrate(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, e2eSuite.bins["migrate"])
	cmd.Env = e2eEnvList(map[string]string{
		"APP_ENV": "local", "MIGRATION_DATABASE_URL_FILE": e2eSuite.env["MIGRATION_DATABASE_URL_FILE"],
	})
	if out, err := e2eRunGuarded(cmd); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	stmts := []string{
		"CREATE ROLE " + postgres.RoleRelay + " LOGIN BYPASSRLS",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON outbox_events, outbox_dead_letters TO " + postgres.RoleRelay,
	}
	for _, role := range []string{postgres.RoleApp, postgres.RoleLoop, postgres.RoleSystem, postgres.RolePurge, postgres.RoleRelay} {
		stmts = append(stmts, fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", role, e2eRolePassword))
	}
	for _, s := range stmts {
		if err := e2eSuite.db.execCtx(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}
	return nil
}

// e2eEnvList is the child process environment: the variables given and the few a process needs from the host.
func e2eEnvList(env map[string]string) []string {
	out := make([]string, 0, len(env)+3)
	for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// e2eDB is the superuser pool the tests read their own rows with and arrange the few states no route reaches.
type e2eDB struct{ pool interface{ Close() } }

type e2eNopLog struct{}

func (e2eNopLog) Debug(string, map[string]any) {}
func (e2eNopLog) Info(string, map[string]any)  {}
func (e2eNopLog) Warn(string, map[string]any)  {}
func (e2eNopLog) Error(string, map[string]any) {}

var e2eAdminPool interface {
	WithConn(ctx context.Context, fn func(ctx context.Context, conn *pgxpool.Conn) error) error
	Close()
}

func e2eOpenDB(ctx context.Context, dir, dsn string) (*e2eDB, error) {
	file := filepath.Join(dir, "admin_dsn")
	if err := os.WriteFile(file, []byte(dsn), 0o600); err != nil {
		return nil, err
	}
	pool, err := postgres.Open(ctx, postgres.PoolSpec{Name: "e2e_admin", URLFile: config.SecretFile(file), MaxConns: 20, Role: "postgres"},
		config.Database{StatementTimeout: time.Minute, LockTimeout: 30 * time.Second}, e2eNopLog{})
	if err != nil {
		return nil, err
	}
	e2eAdminPool = pool
	return &e2eDB{pool: pool}, nil
}

func (d *e2eDB) close() { d.pool.Close() }

func (d *e2eDB) execCtx(ctx context.Context, sql string, args ...any) error {
	return e2eAdminPool.WithConn(ctx, func(ctx context.Context, conn *pgxpool.Conn) error {
		_, err := conn.Exec(ctx, sql, args...)
		return err
	})
}

// exec runs a statement as the superuser.
func (d *e2eDB) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	require.NoError(t, d.execCtx(context.Background(), sql, args...), sql)
}

// scan reads one row as the superuser.
func (d *e2eDB) scan(t *testing.T, sql string, args []any, dest ...any) {
	t.Helper()
	require.NoError(t, e2eAdminPool.WithConn(context.Background(), func(ctx context.Context, conn *pgxpool.Conn) error {
		return conn.QueryRow(ctx, sql, args...).Scan(dest...)
	}), sql)
}

// strings reads one text column of every row, in the order the query sorts them.
func (d *e2eDB) strings(t *testing.T, sql string, args ...any) []string {
	t.Helper()
	var out []string
	require.NoError(t, e2eAdminPool.WithConn(context.Background(), func(ctx context.Context, conn *pgxpool.Conn) error {
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	}), sql)
	return out
}

// text reads one text value.
func (d *e2eDB) text(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s string
	d.scan(t, sql, args, &s)
	return s
}

// count reads one integer.
func (d *e2eDB) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	d.scan(t, sql, args, &n)
	return n
}

// e2eProcess is one running binary.
type e2eProcess struct {
	name    string
	cmd     *exec.Cmd
	done    chan struct{}
	err     error
	log     string
	base    string
	unwatch func()
}

// e2eFreePort is a port nothing listens on at the moment of the call. The child binds it a moment later, so the start
// retries with another port when a concurrent listener took it first.
func e2eFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// e2eStartService starts the server or the worker and waits for its readiness probe. The server is probed on its
// HTTP port and the worker on its metrics port.
func e2eStartService(name string, api bool) (*e2eProcess, error) {
	var last error
	for attempt := range 5 {
		httpPort, err := e2eFreePort()
		if err != nil {
			return nil, err
		}
		metricsPort, err := e2eFreePort()
		if err != nil {
			return nil, err
		}
		env := maps.Clone(e2eSuite.env)
		env["HTTP_PORT"], env["METRICS_PORT"] = strconv.Itoa(httpPort), strconv.Itoa(metricsPort)
		probe := metricsPort
		if api {
			probe = httpPort
		}
		p, err := e2eSpawn(name, fmt.Sprintf("%s-%d.log", name, attempt), env)
		if err != nil {
			return nil, err
		}
		p.base = "http://127.0.0.1:" + strconv.Itoa(probe)
		if last = p.ready(90 * time.Second); last == nil {
			return p, nil
		}
		p.stop()
		if !strings.Contains(e2eTail(p.log, 50, ""), "address already in use") {
			return nil, last
		}
	}
	return nil, last
}

// e2eStartScanStub starts the Document Scan Service stub over the suite's object store and topic, and waits for it.
func e2eStartScanStub() (*e2eProcess, error) {
	var last error
	for attempt := range 5 {
		port, err := e2eFreePort()
		if err != nil {
			return nil, err
		}
		env := maps.Clone(e2eSuite.env)
		env["SCAN_LISTEN"] = "127.0.0.1:" + strconv.Itoa(port)
		env["SCAN_TOPIC_ARN"] = "arn:aws:sns:" + e2eRegion + ":" + e2eAccount + ":" + e2eScanTopic
		p, err := e2eSpawn("scanstub", fmt.Sprintf("scanstub-%d.log", attempt), env)
		if err != nil {
			return nil, err
		}
		p.base = "http://" + env["SCAN_LISTEN"]
		if last = p.ready(90 * time.Second); last == nil {
			return p, nil
		}
		p.stop()
		if !strings.Contains(e2eTail(p.log, 50, ""), "address already in use") {
			return nil, last
		}
	}
	return nil, last
}

func e2eSpawn(name, logName string, env map[string]string, args ...string) (*e2eProcess, error) {
	return e2eStart(name, e2eSuite.bins[name], filepath.Join(e2eSuite.dir, logName), env, args...)
}

func e2eStart(name, path, logPath string, env map[string]string, args ...string) (*e2eProcess, error) {
	f, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, args...)
	cmd.Env = e2eEnvList(env)
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return nil, err
	}
	p := &e2eProcess{name: name, cmd: cmd, done: make(chan struct{}), log: logPath}
	go func() {
		p.err = cmd.Wait()
		_ = f.Close()
		close(p.done)
	}()
	unwatch, err := e2eWatch(cmd.Process.Pid)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
		return nil, err
	}
	p.unwatch = unwatch
	return p, nil
}

// e2eWatch starts the watchdog of a child started in its own process group: a shell that reads a pipe whose write end
// only this test binary holds, and kills the group when the pipe closes. The pipe closes when the test binary exits
// however it exits (a panic, a go test timeout, a kill), which no deferred stop survives; Setpgid alone would leave
// the group running. The returned function retires the watchdog without killing the group. The kill uses -s, as dash
// (Debian's /bin/sh) reads `kill -KILL -- -pgid` as the pid "-".
func e2eWatch(pgid int) (func(), error) {
	w := exec.Command("/bin/sh", "-c", `cat >/dev/null; kill -s KILL -- "-$1" 2>/dev/null`, "e2e-watchdog", strconv.Itoa(pgid))
	w.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := w.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := w.Start(); err != nil {
		return nil, err
	}
	return func() {
		_ = w.Process.Kill()
		_ = w.Wait()
		_ = in.Close()
	}, nil
}

// e2eRunGuarded runs a short-lived binary to its end, in its own process group under a watchdog, and returns its
// combined output. A cancelled context kills the whole group.
func e2eRunGuarded(cmd *exec.Cmd) ([]byte, error) {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	unwatch, err := e2eWatch(cmd.Process.Pid)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return out.Bytes(), err
	}
	defer unwatch()
	err = cmd.Wait()
	return out.Bytes(), err
}

func (p *e2eProcess) ready(bound time.Duration) error {
	deadline := time.NewTimer(bound)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	client := &http.Client{Timeout: 2 * time.Second}
	for {
		select {
		case <-p.done:
			return fmt.Errorf("%s exited before it was ready: %v\n%s", p.name, p.err, e2eTail(p.log, 40, ""))
		case <-deadline.C:
			return fmt.Errorf("%s not ready within %s\n%s", p.name, bound, e2eTail(p.log, 40, ""))
		case <-tick.C:
			resp, err := client.Get(p.base + "/readyz")
			if err != nil {
				continue
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
	}
}

// stop ends the process group with SIGTERM, as Kubernetes does, kills it when the shutdown grace runs out, and then
// retires the watchdog.
func (p *e2eProcess) stop() {
	pgid := p.cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(40 * time.Second):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-p.done
	}
	p.unwatch()
}

// e2eHelperEnv runs the test binary as a helper process of TestE2EChildrenDieWithTheTestBinary instead of the suite.
const e2eHelperEnv = "TENDER_E2E_HELPER"

// e2eHelper is the helper process: "spawn" starts a "hold" child the way the suite starts the server, prints the
// child's pid and holds; "hold" holds until SIGTERM. Neither starts the suite.
func e2eHelper(mode string) int {
	if mode == "spawn" {
		dir, err := os.MkdirTemp("", "tender-e2e-helper-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "e2e helper:", err)
			return 1
		}
		p, err := e2eStart("hold", os.Args[0], filepath.Join(dir, "hold.log"), map[string]string{e2eHelperEnv: "hold"})
		if err != nil {
			fmt.Fprintln(os.Stderr, "e2e helper:", err)
			return 1
		}
		fmt.Println(p.cmd.Process.Pid)
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	<-term
	return 0
}

// TestE2EChildrenDieWithTheTestBinary stands in for a suite that dies without its deferred stops, as a panic or a
// go test timeout ends it: a helper copy of this binary starts a child as the suite starts the server and worker,
// and is then killed outright. The child must exit with it.
func TestE2EChildrenDieWithTheTestBinary(t *testing.T) {
	spawner := exec.Command(os.Args[0], "-test.run=^$")
	spawner.Env = e2eEnvList(map[string]string{e2eHelperEnv: "spawn"})
	out, err := spawner.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, spawner.Start())
	t.Cleanup(func() {
		_ = spawner.Process.Kill()
		_ = spawner.Wait()
	})
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err, "the helper prints its child's pid")
	child, err := strconv.Atoi(strings.TrimSpace(line))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	require.NoError(t, syscall.Kill(child, 0), "the child runs while the helper does")

	require.NoError(t, spawner.Process.Kill())
	_ = spawner.Wait()
	e2eEventually(t, 30*time.Second, "the child of a killed test binary exits", func() bool {
		return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
	})
}

// e2eTail is the last n lines of a log, only those that hold filter when it is set. A filtered tail leaves out the
// access log lines, whose failures the test reports with their bodies.
func e2eTail(path string, n int, filter string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	var lines []string
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<20)
	for s.Scan() {
		if filter == "" || (strings.Contains(s.Text(), filter) && !strings.Contains(s.Text(), "\thttp_request\t")) {
			lines = append(lines, s.Text())
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// e2eRunJob runs one reconciler job of LLD §15.2 to its end and fails the test unless it exits 0. extra adds or
// overrides variables, such as RESTORE_HOLD.
func e2eRunJob(t *testing.T, job string, extra map[string]string) string {
	t.Helper()
	env := maps.Clone(e2eSuite.env)
	maps.Copy(env, extra)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, e2eSuite.bins["reconciler"], "--job", job)
	cmd.Env = e2eEnvList(env)
	out, err := e2eRunGuarded(cmd)
	require.NoError(t, err, "reconciler --job %s:\n%s", job, out)
	return string(out)
}

// e2eEventually polls cond every 100 ms until it holds, and fails the test when it does not within bound.
func e2eEventually(t *testing.T, bound time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.NewTimer(bound)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-deadline.C:
			require.Fail(t, "condition not met within "+bound.String(), what)
			return
		case <-tick.C:
		}
	}
}

// e2eProfile is the Domain Profile every tenant of the suite publishes: one Regime and Structure, a bid-preparation
// Stage whose Technical offer Deliverable is the compiled offer, owned by Engineering, with one Section, and the
// document roles the flows record.
var e2eProfile = `{"version":"e2e-1",
	"taxonomy":{"document_roles":["specification","drawings","proof_of_delivery","unknown"]},
	"fact_keys":{"submission_deadline":"closing_date"},
	"extraction_schemas":{"tender_kti":{"fields":[{"field_key":"closing_date","group":"dates"},{"field_key":"bid_bond","group":"terms"}]}},
	"classification_rules":{"regimes":[{"key":"public"}],"structures":[{"key":"design_build"}]},
	"intake_flow":{"stage_types":{"bid_preparation":{
		"deliverables":[{"key":"offer","title":"Technical offer","owning_department":"` + e2eEngDept.String() + `",
			"eligibility":"generatable","regimes":["public"],"skeletons":{"design_build":"offer_db"}}],
		"deliverable_roles":{"compiled_offer":"offer"},
		"step_outcomes":[{"outcome":"done"}]}}},
	"outline_skeletons":{"offer_db":{"entries":[
		{"entry_key":"scope","title":"Scope","position":1,"section_type":"descriptive","tiers":["prepare","review","approve"],"mandatory":true}]}}}`

// e2eTenant is one test's own tenant: its transit keys and sealing chain in OpenBao, its peers' answers in the fakes,
// and the people who act in it.
type e2eTenant struct {
	t     *testing.T
	id    uuid.UUID
	fake  *e2eTenantFake
	admin e2eUser
}

// e2eNewTenant makes a tenant for the test with the Domain Profile given. Its Tender Admin also holds the
// Tenant Admin role.
func e2eNewTenant(t *testing.T, profileJSON string) *e2eTenant {
	t.Helper()
	tenant := uuid.New()
	e2eTenantKeys(t, tenant)
	fake := e2eSuite.fakes.register(tenant, profileJSON)
	tn := &e2eTenant{t: t, id: tenant, fake: fake}
	tn.admin = tn.user([]string{"tender_admin", "tenant_admin"}, nil)
	// A new tenant has six default approval limits in a base currency it has not set, so a bid would answer 422
	// CURRENCY_RATE_UNAVAILABLE (LLD §7.6.14 step 1). The flows here take their decisions with no limit.
	limits := tn.call(tn.admin, http.MethodGet, "/api/v1/approval-limits", nil).ok(t, http.StatusOK).JSON(t)
	tn.call(tn.admin, http.MethodPut, "/api/v1/approval-limits", map[string]any{"record_version": limits["record_version"], "limits": []any{}}).
		ok(t, http.StatusOK)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("server log for tenant %s:\n%s", tenant, e2eTail(e2eSuite.server.log, 60, tenant.String()))
			t.Logf("worker log for tenant %s:\n%s", tenant, e2eTail(e2eSuite.worker.log, 60, tenant.String()))
			t.Logf("unhandled peer calls: %v", fake.unhandledCalls())
			t.Logf("server errors of any tenant:\n%s", e2eTail(e2eSuite.server.log, 20, "rror"))
		}
	})
	return tn
}

// e2eTenantKeys creates the tenant's erasure and sealing keys and has the test PKI issue the sealing certificate over
// the sealing key's public key, which no local script provisions; the chain, leaf first, goes to KV as Platform's
// provisioning writes it.
func e2eTenantKeys(t *testing.T, tenant uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	base := e2eSuite.infra.openbao
	require.NoError(t, e2eBao(ctx, base, http.MethodPost, "/v1/transit/keys/tender-erasure-"+tenant.String(),
		map[string]any{"type": "aes256-gcm96", "derived": true}, nil))
	require.NoError(t, e2eBao(ctx, base, http.MethodPost, "/v1/transit/keys/tender-document-"+tenant.String(),
		map[string]any{"type": "aes256-gcm96", "derived": true}, nil))
	sealing := "/v1/transit/keys/tender-sealing-" + tenant.String()
	require.NoError(t, e2eBao(ctx, base, http.MethodPost, sealing, map[string]any{"type": "ecdsa-p256"}, nil))
	var key struct {
		Data struct {
			Keys map[string]struct {
				PublicKey string `json:"public_key"`
			} `json:"keys"`
		} `json:"data"`
	}
	require.NoError(t, e2eBao(ctx, base, http.MethodGet, sealing, nil, &key))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e2eSuite.infra.pki+"/issue/sealing", strings.NewReader(key.Data.Keys["1"].PublicKey))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	chain, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "the test PKI issues the sealing certificate: %s", chain)
	require.NoError(t, e2eBao(ctx, base, http.MethodPost, "/v1/secret/data/tender-sealing/"+tenant.String(),
		map[string]any{"data": map[string]string{"1": string(chain)}}, nil))
}

// e2eNewVerifier is the library's offline PDF verifier. It reads the tenants' keys and chains from the suite's OpenBao
// and trusts the test PKI's roots, the same bundles the server and worker read.
func e2eNewVerifier(infra *e2eInfra, tokenFile string) (*pades.Verifier, error) {
	signing, err := trust.LoadBundle(filepath.Join(infra.pkiDir, "root.pem"), filepath.Join(infra.pkiDir, "sealing-intermediate.pem"))
	if err != nil {
		return nil, err
	}
	stamping, err := trust.LoadBundle(filepath.Join(infra.pkiDir, "root.pem"), filepath.Join(infra.pkiDir, "tsa-intermediate.pem"))
	if err != nil {
		return nil, err
	}
	keys, err := transit.New(transit.Config{
		Addr: infra.openbao, Mount: "transit", SealingKeyTemplate: "tender-sealing-{tenant_id}",
		ChainPathTemplate: "secret/data/tender-sealing/{tenant_id}", TokenFile: tokenFile, Timeout: 10 * time.Second,
	}, transit.WithSigningBundle(signing))
	if err != nil {
		return nil, err
	}
	return pades.NewVerifier(keys, pades.VerifyOptions{
		TSA:           map[seal.TSAProfile]seal.TSATrust{seal.TSAPlatform: {Bundle: stamping, PolicyOIDs: []string{e2eTSAPolicy}}},
		SigningBundle: signing,
	})
}

// e2eTeam is the Engineering department's preparator, reviewer and approver, who hold the workflow's three steps.
type e2eTeam struct {
	preparator, reviewer, approver e2eUser
}

func (tn *e2eTenant) team() e2eTeam {
	return e2eTeam{
		preparator: tn.user(nil, map[uuid.UUID]string{e2eEngDept: "preparator"}),
		reviewer:   tn.user(nil, map[uuid.UUID]string{e2eEngDept: "reviewer"}),
		approver:   tn.user([]string{"tender_bd"}, map[uuid.UUID]string{e2eEngDept: "approver"}),
	}
}

// assign registers a published three-step workflow at the fakes, binds it to the bid-preparation Stage type and
// assigns it to the Tender, which must be accepted and classified; it answers the Stage id.
func (tn *e2eTenant) assign(tender string, team e2eTeam) string {
	tn.t.Helper()
	wf := tn.fake.workflow(
		e2eNode{Key: "Eng/Prep", Dept: e2eEngDept, Level: "preparator", Tier: "prepare", Holders: []uuid.UUID{team.preparator.id}},
		e2eNode{Key: "Eng/Review", Dept: e2eEngDept, Level: "reviewer", Tier: "review", Holders: []uuid.UUID{team.reviewer.id}},
		e2eNode{Key: "Eng/Approve", Dept: e2eEngDept, Level: "approver", Tier: "approve", Holders: []uuid.UUID{team.approver.id}},
	)
	tn.call(tn.admin, http.MethodPut, "/api/v1/stage-bindings/"+wf.String(), map[string]any{"stage_type": "bid_preparation"}).ok(tn.t, http.StatusOK)
	got := tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/workflows", map[string]any{"workflow_id": wf}).
		ok(tn.t, http.StatusCreated).JSON(tn.t)
	return got["stage"].(map[string]any)["id"].(string)
}

// e2eFlow is a Tender in bid preparation: its Stage, its compiled-offer Deliverable and that Deliverable's one Section.
type e2eFlow struct {
	tender, stage, deliverable, section string
	team                                e2eTeam
}

func (f e2eFlow) path(parts ...string) string {
	return strings.Join(append([]string{"/api/v1/tenders", f.tender}, parts...), "/")
}

// accepted files and accepts a Tender and answers its id.
func (tn *e2eTenant) accepted(title string) string {
	tn.t.Helper()
	id := tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": title}).ok(tn.t, http.StatusCreated).JSON(tn.t)["id"].(string)
	tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders/"+id+"/acceptance", map[string]any{}).ok(tn.t, http.StatusOK)
	return id
}

// prepared files, classifies and accepts a Tender and assigns the bid-preparation workflow.
func (tn *e2eTenant) prepared(title string) e2eFlow {
	tn.t.Helper()
	f := e2eFlow{team: tn.team()}
	// A bid decision needs an estimate (LLD §2.12.2).
	f.tender = tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders", map[string]any{
		"title": title, "estimated_value": "1000000", "estimated_value_currency": "AED",
	}).ok(tn.t, http.StatusCreated).JSON(tn.t)["id"].(string)
	tn.call(tn.admin, http.MethodPut, f.path("classification"), map[string]any{"regime": "public", "structure": "design_build"}).ok(tn.t, http.StatusOK)
	tn.keyed(tn.admin, http.MethodPost, f.path("acceptance"), map[string]any{}).ok(tn.t, http.StatusOK)
	f.stage = tn.assign(f.tender, f.team)
	deliverables := tn.call(tn.admin, http.MethodGet, f.path("deliverables"), nil).ok(tn.t, http.StatusOK).Items(tn.t)
	require.Len(tn.t, deliverables, 1)
	f.deliverable = deliverables[0]["id"].(string)
	sections := tn.call(tn.admin, http.MethodGet, f.path("deliverables", f.deliverable, "sections"), nil).ok(tn.t, http.StatusOK).Items(tn.t)
	require.Len(tn.t, sections, 1)
	f.section = sections[0]["id"].(string)
	return f
}

// version reads the record version of a resource as its read route answers it.
func (tn *e2eTenant) version(u e2eUser, path string) any {
	tn.t.Helper()
	return tn.call(u, http.MethodGet, path, nil).ok(tn.t, http.StatusOK).JSON(tn.t)["record_version"]
}

// drafted saves the preparator's draft, submits it as the Section's content version and submits the Deliverable for
// review, which completes the preparation step at the engine; it answers the content version id.
func (tn *e2eTenant) drafted(f e2eFlow, text string) string {
	tn.t.Helper()
	prep := f.team.preparator
	draft := tn.call(prep, http.MethodPut, f.path("sections", f.section, "draft"), map[string]any{"text": text, "record_version": 0}).
		ok(tn.t, http.StatusOK).JSON(tn.t)
	submitted := tn.keyed(prep, http.MethodPost, f.path("sections", f.section, "versions"), map[string]any{
		"source": "draft", "section_record_version": tn.version(prep, f.path("sections", f.section)), "draft_record_version": draft["record_version"],
	}).ok(tn.t, http.StatusCreated).JSON(tn.t)
	moved := tn.keyed(prep, http.MethodPost, f.path("deliverables", f.deliverable, "review-submission"),
		map[string]any{"record_version": tn.version(prep, f.path("deliverables", f.deliverable))}).ok(tn.t, http.StatusOK).JSON(tn.t)
	require.Equal(tn.t, "in_review", moved["state"], "the review node makes the Deliverable In review")
	return submitted["content_version"].(map[string]any)["id"].(string)
}

// reviewed records the reviewer's tier 2 approval of the content version and answers the outcome.
func (tn *e2eTenant) reviewed(f e2eFlow, contentVersion string) map[string]any {
	tn.t.Helper()
	rev := f.team.reviewer
	return tn.keyed(rev, http.MethodPost, f.path("sections", f.section, "reviews"), map[string]any{
		"tier": 2, "outcome": "approve", "content_version_id": contentVersion,
		"section_record_version": tn.version(rev, f.path("sections", f.section)),
	}).ok(tn.t, http.StatusOK).JSON(tn.t)
}

// approved renders the reviewed Deliverable and approves the rendered artifact as the holder of the approval step, with
// a fresh authentication, and answers the approval.
func (tn *e2eTenant) approved(f e2eFlow) map[string]any {
	tn.t.Helper()
	rendered := tn.keyed(f.team.approver, http.MethodPost, f.path("deliverables", f.deliverable, "artifacts"), nil).ok(tn.t, http.StatusCreated).JSON(tn.t)
	require.Equal(tn.t, "rendered", rendered["state"])
	checks := tn.call(f.team.approver, http.MethodGet, f.path("deliverables", f.deliverable, "approval-checks"), nil).ok(tn.t, http.StatusOK).JSON(tn.t)
	require.Equal(tn.t, true, checks["is_compiled_offer"])
	require.Equal(tn.t, rendered["id"], checks["artifact_id"], "the approver signs the artifact just rendered")
	return tn.keyed(f.team.approver, http.MethodPost, f.path("deliverables", f.deliverable, "approval"), map[string]any{
		"artifact_id": checks["artifact_id"], "rendered_hash": checks["rendered_hash"], "outcome": "approved",
	}).ok(tn.t, http.StatusOK).JSON(tn.t)
}

// uploaded uploads a file to the presigned staging URL the server hands out, records it on the Tender with the role
// given, and answers the recorded version.
func (tn *e2eTenant) uploaded(tender, name string, content []byte, role string) map[string]any {
	tn.t.Helper()
	sum := sha256.Sum256(content)
	file := map[string]any{"name": name, "size_bytes": len(content), "media_type": "application/pdf", "sha256": hex.EncodeToString(sum[:])}
	slotReq := maps.Clone(file)
	slotReq["client_file_id"] = name
	slots := tn.call(tn.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/documents/upload-urls", map[string]any{"files": []any{slotReq}}).
		ok(tn.t, http.StatusOK).JSON(tn.t)["slots"].([]any)
	require.Len(tn.t, slots, 1)
	slot := slots[0].(map[string]any)
	h := http.Header{}
	if headers, ok := slot["required_headers"].(map[string]any); ok {
		for k, v := range headers {
			h.Set(k, fmt.Sprint(v))
		}
	}
	put := e2eSend(tn.t, h, http.MethodPut, slot["put_url"].(string), content)
	require.Equal(tn.t, http.StatusOK, put.Status, "staging put: %s", put.Body)
	doc := maps.Clone(file)
	doc["upload_id"] = slot["upload_id"]
	if role != "" {
		doc["document_role"] = role
	}
	got := tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/documents", map[string]any{"documents": []any{doc}}).
		ok(tn.t, http.StatusCreated).JSON(tn.t)["versions"].([]any)
	require.Len(tn.t, got, 1)
	return got[0].(map[string]any)
}

// e2eUser is a person as the gateway presents them: tenant roles and department levels.
type e2eUser struct {
	tenant uuid.UUID
	id     uuid.UUID
	roles  []string
	depts  map[uuid.UUID]string
}

func (tn *e2eTenant) user(roles []string, depts map[uuid.UUID]string) e2eUser {
	return e2eUser{tenant: tn.id, id: uuid.New(), roles: roles, depts: depts}
}

func (u e2eUser) headers() http.Header {
	h := http.Header{}
	h.Set("x-tenant-id", u.tenant.String())
	h.Set("x-user-id", u.id.String())
	if len(u.roles) > 0 {
		h.Set("x-tenant-roles", strings.Join(u.roles, ","))
	}
	var deps []string
	for d, l := range u.depts {
		deps = append(deps, d.String()+":"+l)
	}
	if len(deps) > 0 {
		slices.Sort(deps)
		h.Set("x-departments", strings.Join(deps, ","))
	}
	h.Set("x-plan", "enterprise")
	// The server checks a fresh authentication against its own host clock, which is this host's.
	h.Set("x-auth-time", time.Now().UTC().Format(time.RFC3339))
	return h
}

// e2eResponse is what a call answered.
type e2eResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r *e2eResponse) JSON(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(r.Body, &out), "body: %s", r.Body)
	return out
}

func (r *e2eResponse) Items(t *testing.T) []map[string]any {
	t.Helper()
	raw, _ := r.JSON(t)["items"].([]any)
	out := make([]map[string]any, len(raw))
	for i, it := range raw {
		out[i], _ = it.(map[string]any)
	}
	return out
}

func (r *e2eResponse) ok(t *testing.T, status int) *e2eResponse {
	t.Helper()
	require.Equal(t, status, r.Status, "body: %s", r.Body)
	return r
}

// call sends a request to the running server as the person. A nil body sends none; a string or []byte is sent as
// written; anything else as JSON. The pairs after the body are extra headers.
func (tn *e2eTenant) call(u e2eUser, method, path string, body any, pairs ...string) *e2eResponse {
	tn.t.Helper()
	h := u.headers()
	if method != http.MethodGet && method != http.MethodHead {
		h.Set("Content-Type", "application/json")
	}
	return e2eSend(tn.t, h, method, e2eSuite.server.base+path, body, pairs...)
}

// keyed sends a command with a fresh Idempotency-Key.
func (tn *e2eTenant) keyed(u e2eUser, method, path string, body any) *e2eResponse {
	tn.t.Helper()
	return tn.call(u, method, path, body, "Idempotency-Key", uuid.NewString())
}

func e2eSend(t *testing.T, h http.Header, method, target string, body any, pairs ...string) *e2eResponse {
	t.Helper()
	var raw []byte
	isJSON := false
	switch b := body.(type) {
	case nil:
	case string:
		raw, isJSON = []byte(b), true
	case []byte:
		raw = b
	default:
		var err error
		raw, err = json.Marshal(b)
		require.NoError(t, err)
		isJSON = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(raw))
	require.NoError(t, err)
	for k, v := range h {
		req.Header[k] = v
	}
	if isJSON && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		req.Header.Set(pairs[i], pairs[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return &e2eResponse{Status: resp.StatusCode, Header: resp.Header, Body: b}
}

// e2eEvent puts one event on an inbound queue in the envelope the worker accepts: a raw platform-events envelope, as
// a subscription with raw message delivery hands it over (LLD §6.3.2). It is sent with the AWS CLI inside the Floci
// container, so the test holds no SQS client of its own (LLD §17.1 rule 1).
func (tn *e2eTenant) event(queueVar, eventType string, subject uuid.UUID, data any) string {
	tn.t.Helper()
	id := uuid.Must(uuid.NewV7()).String()
	body, err := json.Marshal(map[string]any{
		"id": id, "type": eventType, "source": "e2e", "specversion": "1", "tenant_id": tn.id.String(), "subject": subject.String(),
		"time": time.Now().UTC().Format(time.RFC3339Nano), "data": data,
	})
	require.NoError(tn.t, err)
	queue := "http://localhost:4566/" + e2eAccount + "/" + e2eQueues[queueVar]
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	code, out, err := e2eSuite.infra.flociC.Exec(ctx, []string{"aws", "--region", e2eRegion, "sqs", "send-message",
		"--queue-url", queue, "--message-body", string(body)}, tcexec.Multiplexed())
	require.NoError(tn.t, err)
	b, _ := io.ReadAll(out)
	require.Equal(tn.t, 0, code, "send-message: %s", b)
	return id
}

// onTheWire reads the subscriber queue of the tender-events topic until a message of the tenant has the given type, and
// answers its envelope. The queue holds every tenant's events; each poll hides the ones it receives, so the messages of
// other tenants never stop the wait. It runs the AWS CLI inside the Floci container like event does.
func (tn *e2eTenant) onTheWire(eventType string) map[string]any {
	tn.t.Helper()
	return tn.onQueue("tender-gateway-q", eventType)
}

// onQueue is onTheWire over any queue of the suite.
func (tn *e2eTenant) onQueue(queue, eventType string) map[string]any {
	tn.t.Helper()
	var found map[string]any
	e2eEventually(tn.t, 60*time.Second, "the "+eventType+" event of the tenant reaches the subscriber queue", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		code, out, err := e2eSuite.infra.flociC.Exec(ctx, []string{"aws", "--region", e2eRegion, "sqs", "receive-message",
			"--queue-url", "http://localhost:4566/" + e2eAccount + "/" + queue, "--max-number-of-messages", "10",
			"--wait-time-seconds", "1"}, tcexec.Multiplexed())
		require.NoError(tn.t, err)
		b, _ := io.ReadAll(out)
		require.Equal(tn.t, 0, code, "receive-message: %s", b)
		if len(b) == 0 {
			return false
		}
		var received struct{ Messages []struct{ Body string } }
		require.NoError(tn.t, json.Unmarshal(b, &received), "%s", b)
		for _, m := range received.Messages {
			var env map[string]any
			require.NoError(tn.t, json.Unmarshal([]byte(m.Body), &env))
			if env["tenant_id"] == tn.id.String() && env["type"] == eventType {
				found = env
				return true
			}
		}
		return false
	})
	return found
}

// published waits until the relay has published an outbox event of the tenant of each given type, and answers every
// published type, sorted.
func (tn *e2eTenant) published(types ...string) []string {
	tn.t.Helper()
	var got []string
	e2eEventually(tn.t, 30*time.Second, "the relay publishes "+strings.Join(types, ", "), func() bool {
		got = e2eSuite.db.strings(tn.t, `SELECT event_type FROM outbox_events WHERE tenant_id = $1 AND published_at IS NOT NULL
			ORDER BY event_type`, tn.id.String())
		for _, want := range types {
			if !slices.Contains(got, want) {
				return false
			}
		}
		return true
	})
	return got
}
