//go:build e2e

// Package e2e_test is the end-to-end suite of LLD §18: the real server, worker and reconciler binaries of cmd/, built
// once and run as child processes against PostgreSQL, Valkey, MinIO, OpenBao, Floci and a timestamp authority in
// containers, with every HTTP peer an httptest fake driven by the tests.
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/pades"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/glue"
	gluetypes "github.com/aws/aws-sdk-go-v2/service/glue/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/eventbus"
)

// e2eSuite is what TestMain starts once for every test of the package.
var e2eSuite struct {
	repo   string
	dir    string
	bins   map[string]string
	infra  *e2eInfra
	fakes  *e2eFakes
	env    map[string]string
	server *e2eProcess
	worker *e2eProcess
	// scanStub is the Document Scan Service (test/e2e/scanstub); PUT its /control/unavailable for an outage.
	scanStub *e2eProcess
	db       *e2eDB
	// verifier is the library's offline PDF verifier, over the suite's OpenBao and the test PKI's trust bundles.
	verifier *pades.Verifier
}

func TestMain(m *testing.M) {
	if mode := os.Getenv(e2eHelperEnv); mode != "" {
		os.Exit(e2eHelper(mode))
	}
	os.Exit(e2eMain(m))
}

func e2eMain(m *testing.M) int {
	ctx := context.Background()
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: repository root:", err)
		return 1
	}
	dir, err := os.MkdirTemp("", "tender-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: temp dir:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	e2eSuite.repo, e2eSuite.dir = repo, dir

	// The binaries build while the containers start; both take most of the suite's set-up time.
	var wg sync.WaitGroup
	var buildErr, infraErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		e2eSuite.bins, buildErr = e2eBuild(ctx, repo, dir)
	}()
	go func() {
		defer wg.Done()
		e2eSuite.infra, infraErr = e2eStartInfra(ctx, repo)
	}()
	wg.Wait()
	if e2eSuite.infra != nil {
		defer e2eSuite.infra.terminate()
	}
	if buildErr != nil || infraErr != nil {
		fmt.Fprintln(os.Stderr, "e2e: build:", buildErr, "infra:", infraErr)
		return 1
	}
	e2eSuite.fakes, err = e2eStartFakes()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: fakes:", err)
		return 1
	}
	defer e2eSuite.fakes.close()
	e2eSuite.env, err = e2eEnvironment(dir, e2eSuite.infra, e2eSuite.fakes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: environment:", err)
		return 1
	}
	if e2eSuite.verifier, err = e2eNewVerifier(e2eSuite.infra, e2eSuite.env["OPENBAO_TOKEN_FILE"]); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: verifier:", err)
		return 1
	}
	e2eSuite.db, err = e2eOpenDB(ctx, dir, e2eSuite.infra.adminDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: admin pool:", err)
		return 1
	}
	defer e2eSuite.db.close()
	if err := e2eMigrate(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: migrate:", err)
		return 1
	}
	e2eSuite.scanStub, err = e2eStartScanStub()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: scan stub:", err)
		return 1
	}
	defer e2eSuite.scanStub.stop()
	e2eSuite.env["DOCUMENT_SCAN_BASE_URL"] = e2eSuite.scanStub.base
	e2eSuite.worker, err = e2eStartService("worker", false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: worker:", err)
		return 1
	}
	defer e2eSuite.worker.stop()
	e2eSuite.server, err = e2eStartService("server", true)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: server:", err)
		return 1
	}
	defer e2eSuite.server.stop()
	return m.Run()
}

const (
	e2eRegion       = "ap-south-1"
	e2eAccount      = "000000000000"
	e2eRolePassword = "e2e-only"
	e2eValkeyPass   = "e2e-valkey"
	e2eBaoToken     = "e2e-root"
	e2eDocuments    = "tender-documents"
	e2eArtifacts    = "tender-artifacts"
	e2eScanTopic    = "documentscan-events"
)

// e2eQueues are the inbound queues of LLD §6.3.1 the worker consumes, by variable, as scripts/init-floci.sh names them.
var e2eQueues = map[string]string{
	"QUEUE_URL_WF_WORKFLOW":    "wf-workflow-tender-q",
	"QUEUE_URL_MEMBERSHIP":     "membership-tender-q",
	"QUEUE_URL_LLM_DOCUMENT":   "llm-document-tender-q",
	"QUEUE_URL_LLM_GENERATION": "llm-generation-tender-q",
	"QUEUE_URL_ENTITLEMENTS":   "entitlements-tender-q",
	"QUEUE_URL_SERVICEACCOUNT": "serviceaccount-tender-q",
	"QUEUE_URL_DOMAINPROFILE":  "domainprofile-tender-q",
	"QUEUE_URL_COMPANYRECORDS": "companyrecords-tender-q",
	"QUEUE_URL_DOCUMENTSCAN":   "documentscan-tender-q",
}

// e2eInfra is the containers and how to reach them from the host.
type e2eInfra struct {
	containers []testcontainers.Container
	adminDSN   string
	pgHost     string
	pgPort     string
	valkey     string
	minio      string
	s3         *s3.Client
	openbao    string
	floci      string
	flociC     testcontainers.Container
	// schemaVersions is the registry version of each produced event type, as the Glue registry holds it.
	schemaVersions map[string]string
	tsa            string
	pki            string
	pkiDir         string
	augmenter      string
	network        *testcontainers.DockerNetwork
}

func (i *e2eInfra) terminate() {
	for _, c := range i.containers {
		_ = testcontainers.TerminateContainer(c)
	}
	if i.network != nil {
		_ = i.network.Remove(context.Background())
	}
	if i.pkiDir != "" {
		_ = os.RemoveAll(i.pkiDir)
	}
}

// e2eStartInfra starts every container at once and provisions each as docker-compose's init services do.
func e2eStartInfra(ctx context.Context, repo string) (*e2eInfra, error) {
	infra := &e2eInfra{}
	var mu sync.Mutex
	keep := func(c testcontainers.Container) {
		mu.Lock()
		defer mu.Unlock()
		if c != nil {
			infra.containers = append(infra.containers, c)
		}
	}
	steps := []func() error{
		func() error { c, err := e2ePostgres(ctx, infra); keep(c); return err },
		func() error { c, err := e2eValkey(ctx, infra); keep(c); return err },
		func() error { c, err := e2eMinIO(ctx, infra); keep(c); return err },
		func() error { c, err := e2eOpenBao(ctx, infra); keep(c); return err },
		func() error { c, err := e2eFloci(ctx, infra); keep(c); return err },
		func() error { return e2eSealingStack(ctx, repo, infra, keep) },
	}
	errs := make([]error, len(steps))
	var wg sync.WaitGroup
	for i, step := range steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = step()
		}()
	}
	wg.Wait()
	return infra, errors.Join(errs...)
}

func e2ePostgres(ctx context.Context, infra *e2eInfra) (testcontainers.Container, error) {
	c, err := tcpostgres.Run(ctx, "postgres:19.0-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f",
		tcpostgres.WithDatabase("tender"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"),
		testcontainers.WithCmd("postgres", "-c", "max_connections=400"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(3*time.Minute)),
	)
	if err != nil {
		return c, fmt.Errorf("postgres: %w", err)
	}
	if infra.adminDSN, err = c.ConnectionString(ctx, "sslmode=disable"); err != nil {
		return c, err
	}
	u, err := url.Parse(infra.adminDSN)
	if err != nil {
		return c, err
	}
	infra.pgHost, infra.pgPort = u.Hostname(), u.Port()
	return c, nil
}

func e2eValkey(ctx context.Context, infra *e2eInfra) (testcontainers.Container, error) {
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "valkey/valkey:8.1.12-alpine@sha256:c3b7a10e8080c9de0c61791a78c791b293fa440e791d7b67bcd2be968f3446a7", Cmd: []string{"valkey-server", "--requirepass", e2eValkeyPass},
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForLog("Ready to accept connections").WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		return c, fmt.Errorf("valkey: %w", err)
	}
	infra.valkey, err = c.PortEndpoint(ctx, "6379/tcp", "")
	return c, err
}

// e2eMinIO creates the buckets of docker-compose's minio-init: a versioned document bucket, an artifact bucket under a
// compliance-mode object lock and the intake staging bucket.
func e2eMinIO(ctx context.Context, infra *e2eInfra) (testcontainers.Container, error) {
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372", Cmd: []string{"server", "/data"}, ExposedPorts: []string{"9000/tcp"},
			Env:        map[string]string{"MINIO_ROOT_USER": "minioadmin", "MINIO_ROOT_PASSWORD": "minioadmin"},
			WaitingFor: wait.ForHTTP("/minio/health/ready").WithPort("9000/tcp").WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		return c, fmt.Errorf("minio: %w", err)
	}
	if infra.minio, err = c.PortEndpoint(ctx, "9000/tcp", "http"); err != nil {
		return c, err
	}
	infra.s3 = s3.New(s3.Options{
		Region: e2eRegion, BaseEndpoint: aws.String(infra.minio), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("minioadmin", "minioadmin", ""),
		// MinIO reports ready before its object layer is initialised and answers 503 until it is.
		Retryer: retry.AddWithErrorCodes(retry.AddWithMaxAttempts(retry.NewStandard(), 10), "XMinioServerNotInitialized"),
	})
	if _, err := infra.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(e2eDocuments)}); err != nil {
		return c, err
	}
	if _, err := infra.s3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String(e2eDocuments), VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled},
	}); err != nil {
		return c, err
	}
	if _, err := infra.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(e2eArtifacts), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		return c, err
	}
	if _, err := infra.s3.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
		Bucket: aws.String(e2eArtifacts), ObjectLockConfiguration: &s3types.ObjectLockConfiguration{
			ObjectLockEnabled: s3types.ObjectLockEnabledEnabled,
			Rule:              &s3types.ObjectLockRule{DefaultRetention: &s3types.DefaultRetention{Mode: s3types.ObjectLockRetentionModeCompliance, Days: aws.Int32(1)}},
		},
	}); err != nil {
		return c, err
	}
	return c, nil
}

// e2eOpenBao starts the dev server and mounts transit, as docker-compose's openbao-init does. The per-tenant keys and
// the sealing chain are written by each test for its own tenant.
func e2eOpenBao(ctx context.Context, infra *e2eInfra) (testcontainers.Container, error) {
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "openbao/openbao:2.4.1@sha256:597f62847dd382382056a1d6704d50465908c2040038c4611832a23269a67112",
			Cmd:   []string{"server", "-dev", "-dev-root-token-id=" + e2eBaoToken, "-dev-listen-address=0.0.0.0:8200"},
			Env:   map[string]string{"SKIP_SETCAP": "true"}, ExposedPorts: []string{"8200/tcp"},
			WaitingFor: wait.ForHTTP("/v1/sys/health").WithPort("8200/tcp").WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		return c, fmt.Errorf("openbao: %w", err)
	}
	if infra.openbao, err = c.PortEndpoint(ctx, "8200/tcp", "http"); err != nil {
		return c, err
	}
	return c, e2eBao(ctx, infra.openbao, http.MethodPost, "/v1/sys/mounts/transit", map[string]any{"type": "transit"}, nil)
}

// e2eFlociSetup provisions what the worker needs of scripts/init-floci.sh: the tender-events topic with one raw
// subscriber queue, and the nine inbound queues, each with its dead-letter queue and a redrive count of five. It
// leaves out the stand-in source topics and the Glue registry, whose hundred CLI calls take minutes.
const e2eFlociSetup = `set -eu
export AWS_DEFAULT_REGION=` + e2eRegion + ` AWS_REGION=` + e2eRegion + `
queue() {
  aws sqs create-queue --queue-name "$1-dlq" >/dev/null
  aws sqs create-queue --queue-name "$1" --attributes '{"RedrivePolicy":"{\"deadLetterTargetArn\":\"arn:aws:sqs:` + e2eRegion + `:` +
	e2eAccount + `:'"$1"'-dlq\",\"maxReceiveCount\":\"5\"}"}' >/dev/null
}
aws sns create-topic --name tender-events >/dev/null
queue tender-gateway-q
aws sns subscribe --topic-arn arn:aws:sns:` + e2eRegion + `:` + e2eAccount + `:tender-events --protocol sqs \
  --notification-endpoint arn:aws:sqs:` + e2eRegion + `:` + e2eAccount + `:tender-gateway-q --attributes RawMessageDelivery=true >/dev/null
for q in "$@"; do queue "$q"; done
aws sns create-topic --name ` + e2eScanTopic + ` >/dev/null
aws sns subscribe --topic-arn arn:aws:sns:` + e2eRegion + `:` + e2eAccount + `:` + e2eScanTopic + ` --protocol sqs \
  --notification-endpoint arn:aws:sqs:` + e2eRegion + `:` + e2eAccount + `:documentscan-tender-q --attributes RawMessageDelivery=true >/dev/null
`

func e2eFloci(ctx context.Context, infra *e2eInfra) (testcontainers.Container, error) {
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "floci/floci:2.1.0-compat@sha256:bb98b11f837bdacdda21ce6635a0773509e50aa471c35be9332a9efef502127c", ExposedPorts: []string{"4566/tcp"},
			Env:        map[string]string{"FLOCI_DEFAULT_REGION": e2eRegion, "FLOCI_DEFAULT_ACCOUNT_ID": e2eAccount},
			WaitingFor: wait.ForExec([]string{"aws", "--region", e2eRegion, "sqs", "list-queues"}).WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		return c, fmt.Errorf("floci: %w", err)
	}
	infra.flociC = c
	if infra.floci, err = c.PortEndpoint(ctx, "4566/tcp", "http"); err != nil {
		return c, err
	}
	cmd := []string{"bash", "-c", e2eFlociSetup, "setup"}
	for _, q := range e2eQueues {
		cmd = append(cmd, q)
	}
	code, out, err := c.Exec(ctx, cmd, tcexec.Multiplexed())
	if err != nil {
		return c, err
	}
	if code != 0 {
		b, _ := io.ReadAll(out)
		return c, fmt.Errorf("floci setup: exit %d: %s", code, b)
	}
	infra.schemaVersions, err = e2eRegistry(ctx, infra.floci)
	return c, err
}

// e2eRegistry registers the produced events' schemas in the tender-events Glue registry, as the schema-registry workflow
// does for a release (LLD §17.1.4), and answers each type's schema version. The worker looks these up when it starts
// and stops without them (§6.1).
func e2eRegistry(ctx context.Context, endpoint string) (map[string]string, error) {
	produced, err := apispec.Produced()
	if err != nil {
		return nil, err
	}
	definitions, err := eventbus.Definitions(produced)
	if err != nil {
		return nil, err
	}
	client := glue.New(glue.Options{
		Region: e2eRegion, BaseEndpoint: aws.String(endpoint), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
	if _, err := client.CreateRegistry(ctx, &glue.CreateRegistryInput{RegistryName: aws.String("tender-events")}); err != nil {
		return nil, fmt.Errorf("create registry: %w", err)
	}
	versions := make(map[string]string, len(produced))
	for _, name := range produced {
		out, err := client.CreateSchema(ctx, &glue.CreateSchemaInput{
			RegistryId: &gluetypes.RegistryId{RegistryName: aws.String("tender-events")}, SchemaName: aws.String(name),
			DataFormat: gluetypes.DataFormatJson, Compatibility: gluetypes.CompatibilityBackward, SchemaDefinition: aws.String(definitions[name]),
		})
		if err != nil {
			return nil, fmt.Errorf("create schema %s: %w", name, err)
		}
		versions[name] = aws.ToString(out.SchemaVersionId)
	}
	return versions, nil
}

// e2eAugmenterImage is the real PAdES augmenter (LLD §16.17). The image is private to the organisation and linux/amd64
// only, so an arm64 host runs it under emulation.
const e2eAugmenterImage = "ghcr.io/bcbp-solutions-fzc-llc/platform-pades-augmenter:v1.0.0@sha256:5fac48ac190bfb74b59eda944a7b1b559703751aaed8af26b78945b09f79ecd4"

// e2eTSAPolicy is the policy OID of the Sigstore timestamp server, which answers every request under it.
const e2eTSAPolicy = "1.3.6.1.4.1.57264.2"

// e2eSealingStack starts what a PAdES-B-LT seal needs besides OpenBao: the test PKI with its OCSP responder and
// CRLs, the timestamp authority signing with a key the PKI issued, and the augmenter that fetches the revocation
// evidence from the PKI over a network of their own. The service reads the PKI's trust files from infra.pkiDir.
func e2eSealingStack(ctx context.Context, repo string, infra *e2eInfra, keep func(testcontainers.Container)) error {
	var err error
	if infra.pkiDir, err = os.MkdirTemp("", "tender-e2e-pki-"); err != nil {
		return err
	}
	if infra.network, err = network.New(ctx); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	bin := filepath.Join(infra.pkiDir, "pkisrv")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./test/e2e/pkisrv")
	build.Dir = repo
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("go build pkisrv: %w: %s", err, out)
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          "gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5",
			Entrypoint:     []string{"/pkisrv"},
			Files:          []testcontainers.ContainerFile{{HostFilePath: bin, ContainerFilePath: "/pkisrv", FileMode: 0o755}},
			Env:            map[string]string{"PKI_DIR": "/tmp/pki", "PKI_PUBLIC_URL": "http://pki:8081", "PKI_LISTEN": "0.0.0.0:8081"},
			ExposedPorts:   []string{"8081/tcp"},
			Networks:       []string{infra.network.Name},
			NetworkAliases: map[string][]string{infra.network.Name: {"pki"}},
			WaitingFor:     wait.ForHTTP("/healthz").WithPort("8081/tcp").WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	keep(c)
	if err != nil {
		return fmt.Errorf("pki: %w", err)
	}
	if infra.pki, err = c.PortEndpoint(ctx, "8081/tcp", "http"); err != nil {
		return err
	}
	files := map[string][]byte{}
	for _, name := range []string{"root.pem", "tsa-intermediate.pem", "sealing-intermediate.pem", "intermediates.pem", "tsa-key.pem", "tsa-chain.pem"} {
		if files[name], err = e2eGet(ctx, infra.pki+"/files/"+name); err != nil {
			return fmt.Errorf("pki file %s: %w", name, err)
		}
	}
	for _, name := range []string{"root.pem", "tsa-intermediate.pem", "sealing-intermediate.pem"} {
		if err := os.WriteFile(filepath.Join(infra.pkiDir, name), files[name], 0o600); err != nil {
			return err
		}
	}
	pki := func(names ...string) []testcontainers.ContainerFile {
		out := make([]testcontainers.ContainerFile, len(names))
		for i, name := range names {
			out[i] = testcontainers.ContainerFile{Reader: bytes.NewReader(files[name]), ContainerFilePath: "/pki/" + name, FileMode: 0o644}
		}
		return out
	}
	steps := []func() error{
		func() error {
			c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Image: "ghcr.io/sigstore/timestamp-server:v1.2.8@sha256:0b9658f9f4f6f6310363c32713fdf1738767ceb870c4385b07726281c281b365",
					Cmd: []string{"serve", "--host=0.0.0.0", "--port=3000", "--timestamp-signer=file", "--file-signer-key-path=/pki/tsa-key.pem",
						"--certificate-chain-path=/pki/tsa-chain.pem", "--include-chain-in-response"},
					Files: pki("tsa-key.pem", "tsa-chain.pem"), ExposedPorts: []string{"3000/tcp"},
					WaitingFor: wait.ForHTTP("/api/v1/timestamp/certchain").WithPort("3000/tcp").WithStartupTimeout(3 * time.Minute),
				},
				Started: true,
			})
			keep(c)
			if err != nil {
				return fmt.Errorf("timestamp server: %w", err)
			}
			base, err := c.PortEndpoint(ctx, "3000/tcp", "http")
			infra.tsa = base + "/api/v1/timestamp"
			return err
		},
		func() error {
			c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Image: e2eAugmenterImage, ImagePlatform: "linux/amd64",
					Env: map[string]string{
						"OBSERVABILITY_DOMAIN": "documents", "APP_ENV": "dev", "OTEL_SERVICE_NAME": "platform-pades-augmenter", "OTEL_TRACES_EXPORTER": "none",
						"AUGMENTER_TRUST_ROOTS_FILE": "/pki/root.pem", "AUGMENTER_TRUST_INTERMEDIATES_FILE": "/pki/intermediates.pem",
						"AUGMENTER_PKI_CA_FILE": "/pki/root.pem", "AUGMENTER_PKI_URL_PREFIXES": "http://pki:8081/",
						// The test PKI is plain http inside the network; the augmenter accepts that for local stacks only.
						"AUGMENTER_PKI_ALLOW_PLAIN_HTTP": "true", "AUGMENTER_PKI_TIMEOUT": "800ms",
						// The default 200ms wait for one of four slots is too short when the amd64 image runs emulated on an
						// arm64 host and the answer is 503 busy by design; it stays below the 2500ms request deadline.
						"AUGMENTER_QUEUE_WAIT": "1500ms",
					},
					Files: pki("root.pem", "intermediates.pem"), ExposedPorts: []string{"8080/tcp", "9090/tcp"},
					Networks:   []string{infra.network.Name},
					WaitingFor: wait.ForHTTP("/readyz").WithPort("9090/tcp").WithStartupTimeout(5 * time.Minute),
				},
				Started: true,
			})
			keep(c)
			if err != nil {
				return fmt.Errorf("augmenter: %w", err)
			}
			base, err := c.PortEndpoint(ctx, "8080/tcp", "http")
			infra.augmenter = base + "/v1/extend"
			return err
		},
	}
	errs := make([]error, len(steps))
	var wg sync.WaitGroup
	for i, step := range steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = step()
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// e2eGet reads a URL of a container the suite started.
func e2eGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s: status %d", url, resp.StatusCode)
	}
	return b, err
}

// e2eBao calls OpenBao with the root token and decodes the answer into out when out is set.
func e2eBao(ctx context.Context, base, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", e2eBaoToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("openbao %s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// TestServerMetricsListener_HealthzPath_Returns404 asks the running server's metrics listener for /healthz: the mux of
// that port serves /metrics only (LLD §17.2 rule 9), and /metrics itself answers there.
func TestServerMetricsListener_HealthzPath_Returns404(t *testing.T) {
	var port string
	for _, kv := range e2eSuite.server.cmd.Env {
		if v, ok := strings.CutPrefix(kv, "METRICS_PORT="); ok {
			port = v
		}
	}
	if port == "" {
		t.Fatal("the server was started without METRICS_PORT")
	}
	cases := []struct {
		name string
		path string
		want int
	}{
		{name: "healthz is not served", path: "/healthz", want: http.StatusNotFound},
		{name: "metrics is served", path: "/metrics", want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != tc.want {
				t.Errorf("GET %s = %d, want %d", tc.path, resp.StatusCode, tc.want)
			}
		})
	}
}

// TestWorkerHealthz_LoopIntervalAndBudgetSetTheStaleThreshold_Returns200Or503 starts a held worker (its loops tick and
// claim nothing) per row and asks its /healthz. The threshold is 4*LOOP_INTERVAL + LOOP_PASS_BUDGET (LLD §17.2), so one
// of 5 ns marks every loop stale, and either term alone, set to an hour, keeps every loop fresh. Loops tick
// every interval plus a jitter of at most 3 s, far under the hour, so the answer does not depend on timing.
func TestWorkerHealthz_LoopIntervalAndBudgetSetTheStaleThreshold_Returns200Or503(t *testing.T) {
	cases := []struct {
		name     string
		interval string
		budget   string
		want     int
		stale    []string
	}{
		{name: "a threshold of 5 ns marks every loop stale", interval: "1ns", budget: "1ns", want: http.StatusServiceUnavailable,
			stale: []string{"stage_retry", "document_encryption", "extraction", "document_scan", "document_byte_sweep"}},
		{name: "interval alone keeps the loops fresh", interval: "1h", budget: "1ns", want: http.StatusOK},
		{name: "pass budget alone keeps the loops fresh", interval: "1ns", budget: "1h", want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, port := infraStartHeldWorker(t, tc.interval, tc.budget)
			defer p.stop()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, tc.want, resp.StatusCode)
			var body struct {
				Status string   `json:"status"`
				Loops  []string `json:"loops"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
			if tc.want == http.StatusOK {
				assert.Equal(t, "ok", body.Status)
				return
			}
			assert.Equal(t, "stale", body.Status)
			assert.ElementsMatch(t, tc.stale, body.Loops)
		})
	}
}

// TestWorkerExitCodeTellsAStopFromAFailure ends one worker with SIGTERM and starts another whose metrics port is taken. The
// stopped one closes its pools and flushes its telemetry without a fault and exits 0; the other exits 1 (LLD §17.2).
func TestWorkerExitCodeTellsAStopFromAFailure(t *testing.T) {
	stopped, _ := infraStartHeldWorker(t, "1h", "1h")
	stopped.stop()
	require.NoError(t, stopped.err, "a stop by SIGTERM exits 0")
	out, err := os.ReadFile(stopped.log)
	require.NoError(t, err)
	assert.Regexp(t, `(?m)\tstopped(\t|$)`, string(out))
	for _, fault := range []string{"close failed", "still running at the shutdown deadline", "did not drain in time"} {
		assert.NotContains(t, string(out), fault)
	}

	taken, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	defer func() { _ = taken.Close() }()
	env := maps.Clone(e2eSuite.env)
	env["METRICS_PORT"], env["RESTORE_HOLD"] = strconv.Itoa(taken.Addr().(*net.TCPAddr).Port), "true"
	failed, err := e2eSpawn("worker", "worker-port-taken.log", env)
	require.NoError(t, err)
	defer failed.stop()
	select {
	case <-failed.done:
	case <-time.After(90 * time.Second):
		t.Fatal("the worker kept running without its metrics port")
	}
	var exit *exec.ExitError
	require.ErrorAs(t, failed.err, &exit)
	assert.Equal(t, 1, exit.ExitCode())
	out, err = os.ReadFile(failed.log)
	require.NoError(t, err)
	assert.Contains(t, string(out), "a workload component failed; stopping")
}

// TestWorkerThatCannotBeBuiltLogsTheFailureAndExitsOne starts a worker that fails after its pools are open, at the cache
// password, the loops and event delivery in turn. Each exits 1 with a "start failed" log line naming the cause (LLD §17.2).
func TestWorkerThatCannotBeBuiltLogsTheFailureAndExitsOne(t *testing.T) {
	missing := filepath.Join(e2eSuite.dir, "no-such-valkey-password")
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"the cache password", map[string]string{"VALKEY_PASSWORD_FILE": missing}, "no-such-valkey-password"},
		{"the loops", map[string]string{"AWS_MAX_ATTEMPTS": "many"}, "aws config"},
		{"event delivery", map[string]string{"AWS_ENDPOINT_URL_GLUE": "http://127.0.0.1:1"}, "tender-events"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := maps.Clone(e2eSuite.env)
			maps.Copy(env, tc.env)
			env["RESTORE_HOLD"] = "true"
			p, err := e2eSpawn("worker", "worker-build-fails-"+strconv.Itoa(i)+".log", env)
			require.NoError(t, err)
			defer p.stop()
			select {
			case <-p.done:
			case <-time.After(90 * time.Second):
				t.Fatal("the worker kept running although it could not be built")
			}
			var exit *exec.ExitError
			require.ErrorAs(t, p.err, &exit)
			assert.Equal(t, 1, exit.ExitCode())
			out, err := os.ReadFile(p.log)
			require.NoError(t, err)
			assert.Contains(t, string(out), "start failed")
			assert.Contains(t, string(out), tc.want)
		})
	}
}

// TestHeldWorkerReadsTheHoldOnItsMetricsAndSaysSoInItsLog starts a worker under RESTORE_HOLD: the hold gauge reads 1 and
// the log says the consumers do not start (LLD §20.3).
func TestHeldWorkerReadsTheHoldOnItsMetricsAndSaysSoInItsLog(t *testing.T) {
	p, _ := infraStartHeldWorker(t, "1h", "1h")
	defer p.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+"/metrics", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^tender_management_tender_service_restore_hold(\{[^}]*\})? 1$`, string(body))

	out, err := os.ReadFile(p.log)
	require.NoError(t, err)
	assert.Contains(t, string(out), "inbound consumers stopped under the restore hold")
}

// infraStartHeldWorker starts one more worker under RESTORE_HOLD with the given loop timings on its own metrics port
// and returns it with that port. Under the hold it consumes and claims nothing, so it leaves the suite's data alone.
func infraStartHeldWorker(t *testing.T, interval, budget string) (*e2eProcess, string) {
	t.Helper()
	port, err := e2eFreePort()
	require.NoError(t, err)
	env := maps.Clone(e2eSuite.env)
	env["METRICS_PORT"], env["RESTORE_HOLD"] = strconv.Itoa(port), "true"
	env["LOOP_INTERVAL"], env["LOOP_PASS_BUDGET"] = interval, budget
	p, err := e2eSpawn("worker", "worker-infra-"+strconv.Itoa(port)+".log", env)
	require.NoError(t, err)
	p.base = "http://127.0.0.1:" + strconv.Itoa(port)
	if err := p.ready(90 * time.Second); err != nil {
		p.stop()
		require.NoError(t, err)
	}
	return p, strconv.Itoa(port)
}

// e2eBuild builds the four binaries and the scan stub once.
func e2eBuild(ctx context.Context, repo, dir string) (map[string]string, error) {
	bins := map[string]string{}
	for name, pkg := range map[string]string{
		"server": "./cmd/server", "worker": "./cmd/worker", "reconciler": "./cmd/reconciler", "migrate": "./cmd/migrate",
		"scanstub": "./test/e2e/scanstub",
	} {
		out := filepath.Join(dir, "bin", name)
		cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
		cmd.Dir = repo
		if b, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("go build %s: %w: %s", name, err, b)
		}
		bins[name] = out
	}
	return bins, nil
}
