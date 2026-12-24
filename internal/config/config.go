// Package config loads the Tender Service's configuration (LLD §17.7) and
// locates its secrets, which arrive as mounted files (§17.8). Every workload
// reads the same variables; Load checks only the ones its workload needs.
package config

import (
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Workload string

const (
	API        Workload = "api"
	Worker     Workload = "worker"
	Reconciler Workload = "reconciler"
	Migrate    Workload = "migrate"
)

const (
	// EnvLocal is a stack on a developer's machine or in a test run: dev's allowances, and the key store over plain HTTP
	// with a token file, which platform-encryption takes only in a local environment (LLD §16.16).
	EnvLocal   = "local"
	EnvDev     = "dev"
	EnvStaging = "staging"
	EnvProd    = "prod"
)

const DeployedPhase = 2

type Config struct {
	Workload Workload
	Process  Process
	Database Database
	Cache    Cache
	Events   Events
	Peers    map[string]Peer
	Storage  Storage
	Rules    Rules
	Limits   RateLimits
	Callers  Callers
	Warnings []string
}

type Process struct {
	ServiceName            string
	ObservabilityDomain    string
	AppEnv                 string
	HTTPPort               int
	MetricsPort            int
	LogLevel               string
	OTLPEndpoint           string
	PushgatewayURL         string
	JobInterval            time.Duration
	JobStaleAfter          time.Duration
	TraceSampleRatio       float64
	RequestDeadline        time.Duration
	SealingRequestDeadline time.Duration
	ShutdownGrace          time.Duration
	RestoreHold            bool
}

func (p Process) IsDev() bool { return p.AppEnv == EnvDev || p.AppEnv == EnvLocal }

type Database struct {
	URLFile           SecretFile
	LoopURLFile       SecretFile
	SystemURLFile     SecretFile
	PurgeURLFile      SecretFile
	RelayURLFile      SecretFile
	MigrationURLFile  SecretFile
	PGBouncerMode     bool
	MaxConns          int32
	LoopMaxConns      int32
	SystemMaxConns    int32
	InboxMaxConns     int32
	StatementTimeout  time.Duration
	ReconcilerTimeout time.Duration
	ReconcilerBatch   int64
	ReconcilerShards  int64
	LockTimeout       time.Duration
}

type Cache struct {
	Addr         string
	PasswordFile SecretFile
	Timeout      time.Duration
}

type Events struct {
	TopicARN           string
	SchemaRegistryName string
	Queues             map[string]string
	MaxReceiveCount    int64
	VisibilityTimeout  time.Duration
	InboxRetention     time.Duration
	OutboxPollInterval time.Duration
	OutboxPruneAfter   time.Duration
	OutboxMaxAttempts  int64
}

type Peer struct {
	BaseURL  string
	Timeouts map[string]time.Duration
}

func (p Peer) Timeout(class string) time.Duration {
	if d, ok := p.Timeouts[class]; ok {
		return d
	}
	return p.Timeouts[""]
}

type Storage struct {
	AWSRegion      string
	DocumentBucket string
	ArtifactBucket string
	// ReplicaRegion, ReplicaDocumentBucket and ReplicaArtifactBucket name the replica buckets the retention purge
	// deletes from as well. All three are set or none.
	ReplicaRegion         string
	ReplicaDocumentBucket string
	ReplicaArtifactBucket string
	SignatureHost         string
	PresignPutTTL         time.Duration
	PresignGetTTL         time.Duration
	ExportPresignGetTTL   time.Duration
	OpenBaoAddr           string
	OpenBaoAuthRole       string
	// OpenBaoDepartureAuthRole is the role of the key destroyer, the only client that may delete a tenant key (LLD §17.6).
	OpenBaoDepartureAuthRole string
	OpenBaoTokenFile         SecretFile
	// OpenBaoRootCAs holds the roots read from OPENBAO_CA_FILE for the erasure key client; nil leaves the system roots.
	OpenBaoRootCAs     *x509.CertPool
	TransitMount       string
	ErasureKeyTemplate string
	// OpenBaoCAFile is the path of OPENBAO_CA_FILE, which platform-encryption reads itself; empty on a local stack.
	OpenBaoCAFile string
	// DocumentKeyTemplate names the tenant's document key, under which document data keys are wrapped (LLD §16.16).
	DocumentKeyTemplate string
	// EncryptionTimeout bounds one transit call and EncryptionRetries counts its retries (LLD §17.7).
	EncryptionTimeout time.Duration
	EncryptionRetries int
	// ProbeTenant is Platform's probe tenant, whose keys always exist (LLD §12.14 rule 9, §16.16 rule 6). The nil id skips
	// both checks that read them.
	ProbeTenant uuid.UUID
}

type Rules struct {
	FreshAuthMaxAge          time.Duration
	DocumentMaxBytes         int64
	ArchiveMaxBytes          int64
	ArchiveMaxEntries        int64
	ArchiveMaxExpandedBytes  int64
	ArchiveMaxRatio          int64
	ArtifactLockYears        int64
	SubjectAccessExportDays  int64
	EngineRetryBase          time.Duration
	EngineRetryCap           time.Duration
	EngineRetryJitter        float64
	EngineRetryMaxAttempts   int64
	AutomationStartWindow    time.Duration
	AutomationQuietBound     time.Duration
	VendorIssueFlagHours     int64
	ExtractionCoalesceWindow time.Duration
	// ExportLinkBaseURL is the front-end page the emailed export link opens; the token follows in its fragment (§5.2.1.12.4).
	ExportLinkBaseURL string
	// ExportWindow is how long after the window opens the emailed link lasts (§19.6 export step 8).
	ExportWindow time.Duration
	// The scan job's bounds (LLD §7.2.22 step 5).
	ScanStatusAfter           time.Duration
	ScanAttemptTimeout        time.Duration
	ScanMaxAttempts           int64
	ExtractionRetryBase       time.Duration
	LoopInterval              time.Duration
	LoopPassBudget            time.Duration
	EncryptionLease           time.Duration
	ExtractionLease           time.Duration
	ObjectPartTimeout         time.Duration
	StageRetryLease           time.Duration
	WorkListHorizon           time.Duration
	StageRetryBatch           int64
	EncryptionBatch           int64
	ExtractionBatch           int64
	PackageMaxFiles           int64
	PackageMaxBytes           int64
	PackageConversionMaxBytes int64
	PackageConversionTimeout  time.Duration
	// ConverterBaseURL is the converter pod of Client Packaging (phase 2); only the packaging job reads it, so the reconciler
	// requires it once phase 2 is deployed.
	ConverterBaseURL string
	// RendererBaseURL is the converter pod of the branded artifacts (§7.4.10), apart from the one that opens uploaded files.
	RendererBaseURL         string
	RenderConversionTimeout time.Duration
}

type Limit struct {
	PerUser   int64
	PerTenant int64
}

type RateLimits struct {
	Generation              Limit
	Extraction              Limit
	UploadURL               Limit
	Render                  Limit
	ExportDownloadPerExport int64
}

type Callers struct {
	Gateway                string
	Delegation             string
	NotificationRouter     string
	NotificationDispatcher string
	MailIntake             string
	Operator               string
	CompanyRecords         string
	TenderReporting        string
}

func Load(workload Workload, src Source) (*Config, error) {
	switch workload {
	case API, Worker, Reconciler, Migrate:
	default:
		return nil, fmt.Errorf("%w: unknown workload %q", ErrInvalid, workload)
	}
	r := &reader{src: src}
	cfg := &Config{Workload: workload}
	cfg.Process = loadProcess(r, workload)
	cfg.Database = loadDatabase(r, workload)
	cfg.Cache = loadCache(r, workload)
	cfg.Events = loadEvents(r, workload)
	cfg.Peers = loadPeers(r, workload)
	cfg.Storage = loadStorage(r, workload)
	cfg.Rules = loadRules(r, workload)
	cfg.Limits = loadLimits(r)
	cfg.Callers = loadCallers(r, workload)
	if err := r.err(); err != nil {
		return nil, err
	}
	cfg.Warnings = r.warnings
	return cfg, nil
}

func loadProcess(r *reader, w Workload) Process {
	p := Process{
		ServiceName:            r.str("SERVICE_NAME", "tender-service"),
		ObservabilityDomain:    r.str("OBSERVABILITY_DOMAIN", "tender_management"),
		AppEnv:                 r.required("APP_ENV", true),
		HTTPPort:               r.port("HTTP_PORT", 8080),
		MetricsPort:            r.port("METRICS_PORT", 9090),
		LogLevel:               r.str("LOG_LEVEL", "info"),
		OTLPEndpoint:           r.required("OTEL_EXPORTER_OTLP_ENDPOINT", w != Migrate),
		PushgatewayURL:         r.str("PROMETHEUS_PUSHGATEWAY_URL", ""),
		JobInterval:            time.Duration(r.integer("JOB_INTERVAL_SECONDS", 0)) * time.Second,
		JobStaleAfter:          time.Duration(r.integer("JOB_STALE_AFTER_SECONDS", 0)) * time.Second,
		RequestDeadline:        r.limit("REQUEST_DEADLINE", 30*time.Second),
		SealingRequestDeadline: r.limit("SEALING_REQUEST_DEADLINE", 10*time.Second),
		ShutdownGrace:          r.duration("SHUTDOWN_GRACE", 25*time.Second),
		RestoreHold:            r.boolean("RESTORE_HOLD", false),
	}
	switch p.AppEnv {
	case "", EnvLocal, EnvDev, EnvStaging, EnvProd:
	default:
		r.invalid = append(r.invalid, "APP_ENV (local, dev, staging or prod)")
	}
	switch p.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		r.invalid = append(r.invalid, "LOG_LEVEL (debug, info, warn or error)")
	}
	if p.LogLevel == "debug" && (p.AppEnv == EnvStaging || p.AppEnv == EnvProd) {
		r.invalid = append(r.invalid, "LOG_LEVEL (debug is refused in staging and production)")
	}
	sampleDefault := 0.1
	if p.IsDev() {
		sampleDefault = 1.0
	}
	p.TraceSampleRatio = r.float("OTEL_TRACES_SAMPLER_ARG", sampleDefault)
	if p.TraceSampleRatio > 1 {
		r.invalid = append(r.invalid, "OTEL_TRACES_SAMPLER_ARG (a ratio from 0 to 1)")
	}
	if p.SealingRequestDeadline > p.ShutdownGrace {
		r.invalid = append(r.invalid, "SHUTDOWN_GRACE (must cover SEALING_REQUEST_DEADLINE)")
	}
	if w == Reconciler && p.PushgatewayURL == "" && !p.IsDev() && p.AppEnv != "" {
		r.warnings = append(r.warnings, "PROMETHEUS_PUSHGATEWAY_URL is unset: CronJob run metrics are not pushed")
	}
	return p
}

func loadDatabase(r *reader, w Workload) Database {
	maxDefault := int64(20)
	if w == Reconciler {
		maxDefault = 10
	}
	return Database{
		URLFile:           SecretFile(r.required("DATABASE_URL_FILE", w == API)),
		LoopURLFile:       SecretFile(r.required("LOOP_DATABASE_URL_FILE", w == Worker)),
		SystemURLFile:     SecretFile(r.required("SYSTEM_DATABASE_URL_FILE", w == Worker)),
		PurgeURLFile:      SecretFile(r.str("PURGE_DATABASE_URL_FILE", "")),
		RelayURLFile:      SecretFile(r.required("OUTBOX_RELAY_DATABASE_URL_FILE", w == Worker)),
		MigrationURLFile:  SecretFile(r.required("MIGRATION_DATABASE_URL_FILE", w == Migrate)),
		PGBouncerMode:     r.boolean("PG_BOUNCER_MODE", true),
		MaxConns:          r.conns("DB_MAX_CONNS", maxDefault),
		LoopMaxConns:      r.conns("LOOP_DB_MAX_CONNS", 6),
		SystemMaxConns:    r.conns("SYSTEM_DB_MAX_CONNS", 4),
		InboxMaxConns:     r.conns("INBOX_DB_MAX_CONNS", 8),
		StatementTimeout:  r.limit("PG_STATEMENT_TIMEOUT", 5*time.Second),
		ReconcilerTimeout: r.limit("RECONCILER_STATEMENT_TIMEOUT", 300*time.Second),
		ReconcilerBatch:   r.integer("RECONCILER_BATCH_LIMIT", 0),
		ReconcilerShards:  r.integer("RECONCILER_SHARD_COUNT", 24),
		LockTimeout:       r.limit("PG_LOCK_TIMEOUT", 2*time.Second),
	}
}

func loadCache(r *reader, w Workload) Cache {
	need := w == API || w == Worker || w == Reconciler
	return Cache{
		Addr:         r.required("VALKEY_ADDR", need),
		PasswordFile: SecretFile(r.required("VALKEY_PASSWORD_FILE", need)),
		Timeout:      r.limit("CACHE_TIMEOUT", 50*time.Millisecond),
	}
}

var inboundQueues = map[string]int{
	"QUEUE_URL_WF_WORKFLOW":    1,
	"QUEUE_URL_MEMBERSHIP":     1,
	"QUEUE_URL_LLM_DOCUMENT":   1,
	"QUEUE_URL_LLM_GENERATION": 1,
	"QUEUE_URL_ENTITLEMENTS":   1,
	"QUEUE_URL_SERVICEACCOUNT": 1,
	"QUEUE_URL_DOMAINPROFILE":  1,
	"QUEUE_URL_COMPANYRECORDS": 2,
	"QUEUE_URL_DOCUMENTSCAN":   1,
}

func loadEvents(r *reader, w Workload) Events {
	e := Events{
		TopicARN:           r.required("TENDER_EVENTS_TOPIC_ARN", w == Worker),
		SchemaRegistryName: r.str("SCHEMA_REGISTRY_NAME", "tender-events"),
		Queues:             map[string]string{},
		MaxReceiveCount:    r.count("INBOX_MAX_RECEIVE_COUNT", 3),
		VisibilityTimeout:  r.limit("INBOX_VISIBILITY_TIMEOUT", 60*time.Second),
		InboxRetention:     r.limit("INBOX_RETENTION", 192*time.Hour),
		OutboxPollInterval: r.limit("OUTBOX_POLL_INTERVAL", 500*time.Millisecond),
		OutboxPruneAfter:   r.limit("OUTBOX_PRUNE_AFTER", 168*time.Hour),
		OutboxMaxAttempts:  r.count("OUTBOX_MAX_ATTEMPTS", 5),
	}
	for name, phase := range inboundQueues {
		if v := r.required(name, w == Worker && phase <= DeployedPhase); v != "" {
			e.Queues[name] = v
		}
	}
	return e
}

var peerTimeouts = map[string]map[string]time.Duration{
	"WORKFLOW_EXECUTION":  {"READ": 2 * time.Second, "WRITE": 2 * time.Second, "DASHBOARD_READ": 300 * time.Millisecond},
	"WORKFLOW_DEFINITION": {"": 2 * time.Second},
	"TENDER_ACL":          {"CHECK": 250 * time.Millisecond, "LIST": time.Second, "WRITE": time.Second},
	"CATALOG":             {"": time.Second},
	"ORG_MEMBERSHIP":      {"": time.Second},
	"USER_PROFILE":        {"": time.Second},
	"TOKEN_SERVICE":       {"": time.Second},
	"ENTITLEMENTS":        {"": 3 * time.Second},
	"LLM_GENERATION":      {"START": 5 * time.Second, "READ": 2 * time.Second, "STREAM_FIRST_FRAME": 5 * time.Second, "STREAM_FRAME_GAP": 60 * time.Second},
	"INGESTION":           {"": 5 * time.Second},
	"DOMAIN_PROFILE":      {"READ": 500 * time.Millisecond, "TEMPLATE": 2 * time.Second, "DELETE": 10 * time.Second},
	"COMPANY_RECORDS":     {"WRITE": time.Second, "READ": 5 * time.Second, "DELETE": 10 * time.Second},
	"TENDER_REPORTING":    {"": 10 * time.Second},
	"AUDIT_LOG":           {"": 5 * time.Second},
	"DOCUMENT_SCAN":       {"": 2 * time.Second},
}

// workerPeers are called by the worker alone: the scan job (LLD §16.14).
var workerPeers = map[string]bool{"DOCUMENT_SCAN": true}

var peerPhase = map[string]int{"COMPANY_RECORDS": 2, "TENDER_REPORTING": 2}

// optionalPeers are read when set and never required by the API or the worker. Only the restore_reconciliation job reads
// the Audit Log (§20.6), and it stops at start when the address is empty.
var optionalPeers = map[string]bool{"AUDIT_LOG": true}

func loadPeers(r *reader, w Workload) map[string]Peer {
	need := w == API || w == Worker
	out := make(map[string]Peer, len(peerTimeouts))
	for name, classes := range peerTimeouts {
		phase := peerPhase[name]
		if phase == 0 {
			phase = 1
		}
		called := need
		if workerPeers[name] {
			called = w == Worker
		}
		p := Peer{
			BaseURL:  r.required(name+"_BASE_URL", called && phase <= DeployedPhase && !optionalPeers[name]),
			Timeouts: map[string]time.Duration{},
		}
		for class, def := range classes {
			v := name + "_TIMEOUT"
			if class != "" {
				v = name + "_" + class + "_TIMEOUT"
			}
			p.Timeouts[class] = r.limit(v, def)
		}
		out[name] = p
	}
	return out
}

func loadStorage(r *reader, w Workload) Storage {
	need := w == API || w == Worker || w == Reconciler
	st := Storage{
		AWSRegion:           r.required("AWS_REGION", need),
		DocumentBucket:      r.required("DOCUMENT_BUCKET", need),
		ArtifactBucket:      r.required("ARTIFACT_BUCKET", need),
		SignatureHost:       r.required("OBJECT_STORE_SIGNATURE_HOST", need),
		PresignPutTTL:       r.limit("PRESIGN_PUT_TTL", 15*time.Minute),
		PresignGetTTL:       r.limit("PRESIGN_GET_TTL", 5*time.Minute),
		ExportPresignGetTTL: r.limit("EXPORT_PRESIGN_GET_TTL", 15*time.Minute),
		OpenBaoAddr:         r.required("OPENBAO_ADDR", need),
		OpenBaoAuthRole:     r.str("OPENBAO_AUTH_ROLE", "tender-service"),
		OpenBaoTokenFile:    SecretFile(r.str("OPENBAO_TOKEN_FILE", "")),

		OpenBaoDepartureAuthRole: r.str("OPENBAO_DEPARTURE_AUTH_ROLE", "tender-departure"),
		TransitMount:             r.required("TRANSIT_MOUNT", need),
		ErasureKeyTemplate:       r.required("TRANSIT_ERASURE_KEY_TEMPLATE", need),
		DocumentKeyTemplate:      r.required("TRANSIT_DOCUMENT_KEY_TEMPLATE", need),
		EncryptionTimeout:        r.limit("ENCRYPTION_TRANSIT_TIMEOUT", time.Second),
		EncryptionRetries:        int(r.integer("ENCRYPTION_TRANSIT_RETRIES", 1)),
		ReplicaRegion:            r.str("REPLICA_REGION", ""),
		ReplicaDocumentBucket:    r.str("REPLICA_DOCUMENT_BUCKET", ""),
		ReplicaArtifactBucket:    r.str("REPLICA_ARTIFACT_BUCKET", ""),
	}
	st.OpenBaoRootCAs = loadRootCAs(r, "OPENBAO_CA_FILE")
	st.OpenBaoCAFile, _ = r.raw("OPENBAO_CA_FILE")
	checkKeyTemplates(r, st.ErasureKeyTemplate, st.DocumentKeyTemplate)
	if raw, ok := r.raw("ENCRYPTION_PROBE_TENANT_ID"); ok {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			r.invalid = append(r.invalid, "ENCRYPTION_PROBE_TENANT_ID (a tenant id)")
		}
		st.ProbeTenant = id
	}
	set := 0
	for _, v := range []string{st.ReplicaRegion, st.ReplicaDocumentBucket, st.ReplicaArtifactBucket} {
		if v != "" {
			set++
		}
	}
	if set != 0 && set != 3 {
		r.invalid = append(r.invalid, "REPLICA_REGION, REPLICA_DOCUMENT_BUCKET and REPLICA_ARTIFACT_BUCKET (all three or none)")
	}
	return st
}

// loadRootCAs reads the PEM roots a variable names. An unreadable file or one with no certificate fails start-up.
// checkKeyTemplates refuses a key template that does not hold {tenant_id} exactly once, and one key named for both
// purposes, so the service stops at start-up rather than at its first transit call (LLD §16.16 rule 1).
func checkKeyTemplates(r *reader, erasure, document string) {
	for name, tpl := range map[string]string{"TRANSIT_ERASURE_KEY_TEMPLATE": erasure, "TRANSIT_DOCUMENT_KEY_TEMPLATE": document} {
		if tpl != "" && strings.Count(tpl, "{tenant_id}") != 1 {
			r.invalid = append(r.invalid, name+" (must hold {tenant_id} exactly once)")
		}
	}
	if erasure != "" && erasure == document {
		r.invalid = append(r.invalid, "TRANSIT_ERASURE_KEY_TEMPLATE and TRANSIT_DOCUMENT_KEY_TEMPLATE (one key for both purposes)")
	}
}

func loadRootCAs(r *reader, name string) *x509.CertPool {
	path, ok := r.raw(name)
	if !ok {
		return nil
	}
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		r.invalid = append(r.invalid, name+" (unreadable file)")
		return nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		r.invalid = append(r.invalid, name+" (no PEM certificate)")
		return nil
	}
	return pool
}

func loadRules(r *reader, w Workload) Rules {
	rules := Rules{
		FreshAuthMaxAge:           time.Duration(r.integer("FRESH_AUTH_MAX_AGE_SECONDS", 900)) * time.Second,
		DocumentMaxBytes:          r.integer("DOCUMENT_MAX_BYTES", 1073741824),
		ArchiveMaxBytes:           r.integer("ARCHIVE_MAX_BYTES", 2147483648),
		ArchiveMaxEntries:         r.integer("ARCHIVE_MAX_ENTRIES", 1000),
		ArchiveMaxExpandedBytes:   r.integer("ARCHIVE_MAX_EXPANDED_BYTES", 4294967296),
		ArchiveMaxRatio:           r.integer("ARCHIVE_MAX_RATIO", 100),
		ArtifactLockYears:         r.integer("ARTIFACT_LOCK_YEARS", 10),
		SubjectAccessExportDays:   r.integer("SUBJECT_ACCESS_EXPORT_DAYS", 30),
		EngineRetryBase:           r.duration("ENGINE_RETRY_BASE", 15*time.Second),
		EngineRetryCap:            r.duration("ENGINE_RETRY_CAP", 15*time.Minute),
		EngineRetryJitter:         r.float("ENGINE_RETRY_JITTER", 0.2),
		EngineRetryMaxAttempts:    r.integer("ENGINE_RETRY_MAX_ATTEMPTS", 24),
		AutomationStartWindow:     r.duration("AUTOMATION_START_WINDOW", 10*time.Minute),
		AutomationQuietBound:      r.duration("AUTOMATION_QUIET_BOUND", 30*time.Minute),
		VendorIssueFlagHours:      r.integer("VENDOR_ISSUE_FLAG_HOURS", 72),
		ExtractionCoalesceWindow:  r.duration("EXTRACTION_COALESCE_WINDOW", 5*time.Minute),
		ExtractionRetryBase:       r.duration("EXTRACTION_RETRY_BASE", 30*time.Second),
		LoopInterval:              r.limit("LOOP_INTERVAL", 15*time.Second),
		LoopPassBudget:            r.limit("LOOP_PASS_BUDGET", 30*time.Second),
		EncryptionLease:           r.limit("ENCRYPTION_LEASE", 5*time.Minute),
		ScanStatusAfter:           r.limit("SCAN_STATUS_AFTER", 5*time.Minute),
		ScanAttemptTimeout:        r.limit("SCAN_ATTEMPT_TIMEOUT", 60*time.Minute),
		ScanMaxAttempts:           r.count("SCAN_MAX_ATTEMPTS", 5),
		ExtractionLease:           r.limit("EXTRACTION_LEASE", 2*time.Minute),
		ObjectPartTimeout:         r.limit("OBJECT_PART_TIMEOUT", 30*time.Second),
		StageRetryLease:           r.limit("STAGE_RETRY_LEASE", 2*time.Minute),
		WorkListHorizon:           r.duration("WORK_LIST_HORIZON", 36*time.Hour),
		StageRetryBatch:           r.count("STAGE_RETRY_BATCH", 50),
		EncryptionBatch:           r.count("ENCRYPTION_BATCH", 20),
		ExtractionBatch:           r.count("EXTRACTION_BATCH", 20),
		PackageMaxFiles:           r.integer("PACKAGE_MAX_FILES", 2000),
		PackageMaxBytes:           r.integer("PACKAGE_MAX_BYTES", 4294967296),
		PackageConversionMaxBytes: r.integer("PACKAGE_CONVERSION_MAX_BYTES", 524288000),
		PackageConversionTimeout:  r.limit("PACKAGE_CONVERSION_TIMEOUT", 120*time.Second),
		ConverterBaseURL:          r.required("CONVERTER_BASE_URL", w == Reconciler && DeployedPhase >= 2),
		RendererBaseURL:           r.required("RENDERER_BASE_URL", w == API || w == Reconciler),
		RenderConversionTimeout:   r.limit("RENDER_CONVERSION_TIMEOUT", 6*time.Second),
	}
	rules.ExportLinkBaseURL, rules.ExportWindow = exportRules(r, w, DeployedPhase)
	return rules
}

// exportRules reads the tenant export's link page and window. From release phase 2 the workloads that read them refuse a
// link page that is not an absolute https URL and a window of zero (§19.6 export step 8, §17.7): the API serves the link and
// ends it by the window, and the departure job offers the export for that window.
func exportRules(r *reader, w Workload, phase int) (baseURL string, window time.Duration) {
	baseURL = r.str("TENANT_EXPORT_LINK_BASE_URL", "")
	window = r.duration("TENANT_EXPORT_WINDOW", 30*24*time.Hour)
	if phase < 2 {
		return baseURL, window
	}
	if w == API {
		if u, err := url.Parse(baseURL); err != nil || u.Scheme != "https" || u.Host == "" {
			r.invalid = append(r.invalid, "TENANT_EXPORT_LINK_BASE_URL (an absolute https URL)")
		}
	}
	if (w == API || w == Reconciler) && window == 0 {
		r.invalid = append(r.invalid, "TENANT_EXPORT_WINDOW (a duration above zero)")
	}
	return baseURL, window
}

func loadLimits(r *reader) RateLimits {
	limit := func(name string, user, tenant int64) Limit {
		return Limit{
			PerUser:   r.integer("RATE_LIMIT_"+name+"_PER_USER", user),
			PerTenant: r.integer("RATE_LIMIT_"+name+"_PER_TENANT", tenant),
		}
	}
	return RateLimits{
		Generation:              limit("GENERATION", 10, 120),
		Extraction:              limit("EXTRACTION", 6, 60),
		UploadURL:               limit("UPLOAD_URL", 60, 600),
		Render:                  limit("RENDER", 10, 60),
		ExportDownloadPerExport: r.integer("RATE_LIMIT_EXPORT_DOWNLOAD_PER_EXPORT", 10),
	}
}

func loadCallers(r *reader, w Workload) Callers {
	need := w == API
	phase2 := need && DeployedPhase >= 2
	phase3 := need && DeployedPhase >= 3
	return Callers{
		Gateway:                r.required("CALLER_GATEWAY", need),
		Delegation:             r.required("CALLER_DELEGATION", need),
		NotificationRouter:     r.required("CALLER_NOTIFICATION_ROUTER", need),
		NotificationDispatcher: r.required("CALLER_NOTIFICATION_DISPATCHER", need),
		MailIntake:             r.required("CALLER_MAIL_INTAKE", phase3),
		Operator:               r.required("CALLER_OPERATOR", need),
		CompanyRecords:         r.required("CALLER_COMPANY_RECORDS", phase2),
		TenderReporting:        r.required("CALLER_TENDER_REPORTING", phase2),
	}
}
