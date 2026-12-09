//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// durableBucket is the artifact bucket as the durability reconciler reads it: each object keeps the checksum S3 reports
// for its stored bytes, which a test can set apart from the bytes.
type durableBucket struct {
	mu      sync.Mutex
	objects map[string]*durableObject
	gets    []string
	down    error
}

type durableObject struct {
	body       []byte
	meta       map[string]string
	checksum   string
	retain     time.Time
	compliance bool
	modified   time.Time
}

func (b *durableBucket) PutSealed(context.Context, string, []byte, time.Time, map[string]string) error {
	return port.ErrObjectExists
}

func (b *durableBucket) GetSealed(_ context.Context, key string) ([]byte, map[string]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gets = append(b.gets, key)
	o, ok := b.objects[key]
	if !ok {
		return nil, nil, port.ErrObjectMissing
	}
	return o.body, o.meta, nil
}

func (b *durableBucket) HeadSealed(_ context.Context, key string) (port.SealedInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.down != nil {
		return port.SealedInfo{}, b.down
	}
	o, ok := b.objects[key]
	if !ok {
		return port.SealedInfo{}, port.ErrObjectMissing
	}
	return port.SealedInfo{SHA256: o.checksum, RetainUntil: o.retain, Compliance: o.compliance, Metadata: o.meta}, nil
}

func (b *durableBucket) ListSealed(_ context.Context, prefix string, fn func(port.SealedObject) error) error {
	b.mu.Lock()
	keys := make([]string, 0, len(b.objects))
	for k := range b.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	b.mu.Unlock()
	sort.Strings(keys)
	for _, k := range keys {
		if err := fn(port.SealedObject{Key: k, ModifiedAt: b.objects[k].modified}); err != nil {
			return err
		}
	}
	return nil
}

// put stores a well-formed sealed object: locked in compliance mode for ten years, with the checksum of its stored bytes
// in its metadata and in its S3 checksum.
func (b *durableBucket) put(key string, tender uuid.UUID) *durableObject {
	body := []byte("stored bytes of " + key)
	sum := sha256.Sum256(body)
	o := &durableObject{
		body: body, meta: map[string]string{"stored-hash": hex.EncodeToString(sum[:]), "tender-id": tender.String()},
		checksum: base64.StdEncoding.EncodeToString(sum[:]), retain: time.Now().AddDate(10, 0, 0), compliance: true,
		modified: time.Now().Add(-48 * time.Hour),
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = o
	return o
}

// shardRecorder keeps what a run pushed.
type shardRecorder struct {
	port.NopMetrics
	shard      int
	mismatches map[string]int
	orphans    int
	finished   bool
	runs       int
}

func (r *shardRecorder) DurabilityRun(shard int, mismatches map[string]int, orphans int, finished bool) {
	r.shard, r.mismatches, r.orphans, r.finished, r.runs = shard, mismatches, orphans, finished, r.runs+1
}

type durabilityEnv struct {
	tenant, tender, deliverable uuid.UUID
	bucket                      *durableBucket
	metrics                     *shardRecorder
	svc                         *svcseal.Durability
	today                       time.Time
	heads                       map[uuid.UUID]chainTip
}

// chainTip is the last entry a test appended to a chain: the next entry follows it.
type chainTip struct {
	seq  int64
	hash string
}

func newDurabilityEnv(t *testing.T, pageSize int) *durabilityEnv {
	t.Helper()
	return newDurabilityEnvWith(t, pageSize, nil)
}

// newDurabilityEnvWith builds the service with every port of its dependencies wrapped by f, when f is set.
func newDurabilityEnvWith(t *testing.T, pageSize int, f *faults) *durabilityEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	e := &durabilityEnv{tenant: tenant, tender: tender, deliverable: uuid.New(), bucket: &durableBucket{objects: map[string]*durableObject{}},
		metrics: &shardRecorder{}, heads: map[uuid.UUID]chainTip{}, today: rehashDay}
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5)`,
		e.deliverable, tenant, tender, stage, uuid.New())
	require.NoError(t, err)
	loop := tenantPool(t, postgres.RoleLoop)
	deps := svcseal.DurabilityDeps{
		Store: pgseal.NewStore(loop), Sealed: e.bucket, Listing: e.bucket, Metrics: e.metrics, Log: nopLog{}, PageSize: pageSize,
		Now: func() time.Time { return e.today },
	}
	if f != nil {
		faultDeps(t, f, &deps)
	}
	e.svc = svcseal.NewDurability(deps)
	return e
}

// artifact inserts a sealed or unattached artifact whose object lies under its sealed key, with the ArtifactSealed or
// ApprovalAttemptUnattached entry unless withEntry is false.
func (e *durabilityEnv) artifact(t *testing.T, id uuid.UUID, state string, withEntry bool) string {
	t.Helper()
	key := sealing.SealedKey(e.tenant, id)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, source_versions,
		rendered_object_key, rendered_hash) VALUES ($1, $2, $3, 'builtin:plain', '[]', 'r', 'rh')`, id, e.tenant, e.deliverable)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE artifact SET state = $2::artifact_state, sealed_object_key = $3, sealed_hash = 'h',
		approver_subject_id = $4, auth_time = now(), sealing_key_version = 1, sealed_at = now() - interval '1 hour' WHERE id = $1`,
		id, state, key, uuid.New())
	require.NoError(t, err)
	if withEntry {
		entry := sealing.EntryArtifactSealed
		if state == "unattached" {
			entry = sealing.EntryApprovalAttemptUnattached
		}
		e.entry(t, e.tender, entry, map[string]any{"artifact_id": id})
	}
	return key
}

func (e *durabilityEnv) entry(t *testing.T, chain uuid.UUID, entryType string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	prev, ok := e.heads[chain]
	if !ok {
		prev.hash = strings.Repeat("0", 64)
	}
	next := chainTip{seq: prev.seq + 1, hash: sha256Hex(uuid.NewString())}
	_, err = admin(t).Exec(context.Background(), `INSERT INTO evidence_log (id, tenant_id, occurred_at, chain_key, seq, entry_type, actor_kind,
		actor_subject_id, payload, prev_hash, hash) VALUES ($1, $2, now(), $3, $4, $5, 'system', $6, $7::jsonb, $8, $9)`,
		uuid.New(), e.tenant, chain, next.seq, entryType, uuid.New(), string(raw), prev.hash, next.hash)
	require.NoError(t, err)
	e.heads[chain] = next
}

// submission inserts a Submission record of the env's Tender whose object lies under its sealed key.
func (e *durabilityEnv) submission(t *testing.T, id uuid.UUID) {
	t.Helper()
	e.submissionOf(t, id, e.tender)
}

func (e *durabilityEnv) submissionOf(t *testing.T, id, tender uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, 'client_letter', 'email', now(), $4, $5, 'h', 1, now() - interval '1 hour')`,
		id, e.tenant, tender, uuid.New(), submissionKey(e.tenant, id))
	require.NoError(t, err)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func shardOf(tenant uuid.UUID) int {
	sum := sha256.Sum256([]byte(tenant.String()))
	return int(binary.BigEndian.Uint32(sum[:4]) % 24)
}

func TestDurabilityReconcilerReportsEachMismatchOfATenant(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	whole, unattached := uuid.New(), uuid.New()
	e.bucket.put(e.artifact(t, whole, "sealed", true), e.tender)
	e.bucket.put(e.artifact(t, unattached, "unattached", true), e.tender)

	e.artifact(t, uuid.New(), "sealed", true) // no object

	expired := uuid.New()
	e.bucket.put(e.artifact(t, expired, "sealed", true), e.tender).retain = time.Now().Add(-time.Hour)
	unlocked := uuid.New()
	e.bucket.put(e.artifact(t, unlocked, "sealed", true), e.tender).compliance = false

	changed := uuid.New()
	e.bucket.put(e.artifact(t, changed, "sealed", true), e.tender).checksum = base64.StdEncoding.EncodeToString([]byte("another checksum of 32 bytes...."))
	noMeta := uuid.New()
	delete(e.bucket.put(e.artifact(t, noMeta, "sealed", true), e.tender).meta, "stored-hash")

	e.bucket.put(e.artifact(t, uuid.New(), "sealed", false), e.tender)
	wrongEntry := uuid.New()
	e.bucket.put(e.artifact(t, wrongEntry, "unattached", false), e.tender)
	e.entry(t, e.tender, sealing.EntryArtifactSealed, map[string]any{"artifact_id": wrongEntry})

	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"missing_object": 1, "lock_expired": 2, "checksum": 2, "no_entry": 2}, got.Mismatches,
		"each check counts once per artifact (§7.4.14 steps 10 and 11)")
	assert.Equal(t, 9, got.Artifacts)
	assert.Equal(t, 1, got.Orphans, "the sealed object whose artifact has no entry is an orphan too")
}

func TestDurabilityReconcilerPagesTheTenantByKeyset(t *testing.T) {
	e := newDurabilityEnv(t, 2)
	for range 5 {
		e.artifact(t, uuid.New(), "sealed", true)
	}
	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, 5, got.Artifacts, "every artifact is read once, two at a time")
	assert.Equal(t, 5, got.Mismatches["missing_object"])
}

func TestDurabilityReconcilerStopsOnAnUnreachableBucket(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	e.bucket.put(e.artifact(t, uuid.New(), "sealed", true), e.tender)
	e.bucket.down = &unavailableError{}

	_, err := e.svc.Tenant(context.Background(), e.tenant)
	assert.Error(t, err, "a failed read is no mismatch: the run does not finish the tenant")
}

type unavailableError struct{}

func (*unavailableError) Error() string { return "object store unavailable" }

// bucketOf is the re-hash bucket of an artifact id (§7.4.14 step 10).
func bucketOf(id uuid.UUID) int {
	sum := sha256.Sum256([]byte(id.String()))
	return int(binary.BigEndian.Uint32(sum[:4]) % 364)
}

// rehashDay is the fixed clock of the re-hash tests: day 69 of 2027, so bucket 69.
var rehashDay = time.Date(2027, time.March, 10, 12, 0, 0, 0, time.UTC)

// bucketOfDay is the re-hash bucket a day reads (§7.4.14 step 10).
func bucketOfDay(day time.Time) int { return day.UTC().YearDay() % 364 }

// idInBucket makes an artifact id whose re-hash bucket is (or is not) the bucket.
func idInBucket(bucket int, in bool) uuid.UUID {
	for {
		id := uuid.New()
		if (bucketOf(id) == bucket) == in {
			return id
		}
	}
}

func TestDurabilityReconcilerRehashesTodaysBucket(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	bucket := bucketOfDay(e.today)
	due, other, intact := idInBucket(bucket, true), idInBucket(bucket, false), idInBucket(bucket, true)
	for _, id := range []uuid.UUID{due, other} {
		o := e.bucket.put(e.artifact(t, id, "sealed", true), e.tender)
		o.body = []byte("bytes altered after they were stored")
	}
	e.bucket.put(e.artifact(t, intact, "sealed", true), e.tender)

	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"checksum": 1}, got.Mismatches, "only the artifact of today's bucket is read again (§15.2 rule 2)")
	assert.Equal(t, 2, got.Rehashed)
	assert.ElementsMatch(t, []string{sealing.SealedKey(e.tenant, due), sealing.SealedKey(e.tenant, intact)}, e.bucket.gets)
}

func TestDurabilityReconcilerMovesToTheNextBucketAtMidnightUTC(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	// Day 364 and day 365 of 2026 are buckets 0 and 1. The first clock reads 23:00 on 30 December in UTC and 03:00 on
	// 31 December in its own zone, so the run takes its day from UTC.
	beforeMidnight := time.Date(2026, time.December, 31, 3, 0, 0, 0, time.FixedZone("UTC+4", 4*3600))
	afterMidnight := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	require.Equal(t, 0, bucketOfDay(beforeMidnight))
	require.Equal(t, 1, bucketOfDay(afterMidnight))
	first, second := idInBucket(0, true), idInBucket(1, true)
	for _, id := range []uuid.UUID{first, second} {
		e.bucket.put(e.artifact(t, id, "sealed", true), e.tender).body = []byte("bytes altered after they were stored")
	}

	e.today = beforeMidnight
	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"checksum": 1}, got.Mismatches)
	assert.Equal(t, 1, got.Rehashed)
	assert.Equal(t, []string{sealing.SealedKey(e.tenant, first)}, e.bucket.gets, "before midnight UTC only bucket 0 is read")

	e.today = afterMidnight
	got, err = e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"checksum": 1}, got.Mismatches)
	assert.Equal(t, 1, got.Rehashed)
	assert.Equal(t, []string{sealing.SealedKey(e.tenant, first), sealing.SealedKey(e.tenant, second)}, e.bucket.gets,
		"after midnight UTC bucket 1 is read")
}

func TestDurabilityReconcilerCountsTheOrphanSealedObjects(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	// Fine: an artifact and a Submission record with their entries, and the native file beside a sealed artifact.
	fine := uuid.New()
	e.bucket.put(e.artifact(t, fine, "sealed", true), e.tender)
	e.bucket.put(sealing.EmbeddedKey(e.tenant, fine), e.tender)
	record, corrected := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{record, corrected} {
		e.submission(t, id)
		e.bucket.put(submissionKey(e.tenant, id), e.tender)
	}
	e.entry(t, e.tender, "SubmissionRecorded", map[string]any{"submission_id": record})
	e.entry(t, e.tender, "SubmissionCorrected", map[string]any{"submission_id": corrected})

	// Orphans: an approval stuck before its transaction, a record with no entry, and an object no row names.
	stuck := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, source_versions,
		rendered_object_key, rendered_hash) VALUES ($1, $2, $3, 'builtin:plain', '[]', 'r', 'rh')`, stuck, e.tenant, e.deliverable)
	require.NoError(t, err)
	e.bucket.put(sealing.SealedKey(e.tenant, stuck), e.tender)
	e.bucket.put(sealing.EmbeddedKey(e.tenant, stuck), e.tender)
	noEntry := uuid.New()
	e.submission(t, noEntry)
	e.bucket.put(submissionKey(e.tenant, noEntry), e.tender)
	e.bucket.put(sealing.SealedKey(e.tenant, uuid.New()), e.tender)

	// Left out: an object under 24 hours old, and the object of a purged Tender.
	e.bucket.put(sealing.SealedKey(e.tenant, uuid.New()), e.tender).modified = time.Now().Add(-time.Hour)
	purged := uuid.New()
	e.entry(t, e.tenant, "TenderPurged", map[string]any{"tender_id": purged})
	e.bucket.put(sealing.SealedKey(e.tenant, uuid.New()), purged)
	// An object of another tenant's prefix is never listed.
	e.bucket.put(sealing.SealedKey(uuid.New(), uuid.New()), e.tender)

	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Orphans, "one for the stuck approval whatever its objects, one for the record and one for the unnamed object: objects older than 24 hours whose artifact or record has no entry, the purged Tender's left out (§7.4.14 step 13)")
}

func submissionKey(tenant, id uuid.UUID) string {
	return "tenants/" + tenant.String() + "/submissions/" + id.String() + "/record.json"
}

// recordWithEntry inserts a Submission record with its SubmissionRecorded entry and puts its well-formed object.
func (e *durabilityEnv) recordWithEntry(t *testing.T, id uuid.UUID) *durableObject {
	t.Helper()
	e.submission(t, id)
	e.entry(t, e.tender, "SubmissionRecorded", map[string]any{"submission_id": id})
	return e.bucket.put(submissionKey(e.tenant, id), e.tender)
}

func TestDurabilityReconcilerReportsEachMismatchOfASubmissionRecord(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	e.recordWithEntry(t, uuid.New())
	corrected := uuid.New()
	e.submission(t, corrected)
	e.entry(t, e.tender, "SubmissionCorrected", map[string]any{"submission_id": corrected})
	e.bucket.put(submissionKey(e.tenant, corrected), e.tender)

	missing := uuid.New()
	e.submission(t, missing)
	e.entry(t, e.tender, "SubmissionRecorded", map[string]any{"submission_id": missing})

	e.recordWithEntry(t, uuid.New()).retain = time.Now().Add(-time.Hour)
	e.recordWithEntry(t, uuid.New()).compliance = false
	e.recordWithEntry(t, uuid.New()).checksum = base64.StdEncoding.EncodeToString([]byte("another checksum of 32 bytes...."))
	delete(e.recordWithEntry(t, uuid.New()).meta, "stored-hash")

	noEntry := uuid.New()
	e.submission(t, noEntry)
	e.bucket.put(submissionKey(e.tenant, noEntry), e.tender)

	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"missing_object": 1, "lock_expired": 2, "checksum": 2, "no_entry": 1}, got.Mismatches,
		"a record is checked as an artifact is, with the same check labels (§7.4.14 steps 10 and 11)")
	assert.Equal(t, 8, got.Records)
	assert.Equal(t, 0, got.Artifacts)
	assert.Equal(t, 1, got.Orphans, "the record with no entry is still an orphan")
}

func TestDurabilityReconcilerPagesTheSubmissionRecordsByKeyset(t *testing.T) {
	e := newDurabilityEnv(t, 2)
	for range 5 {
		e.submission(t, uuid.New())
	}
	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, 5, got.Records, "every record is read once, two at a time")
	assert.Equal(t, 5, got.Mismatches["missing_object"])
}

func TestDurabilityReconcilerRehashesTodaysBucketOfSubmissionRecords(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	bucket := bucketOfDay(e.today)
	due, other, intact := idInBucket(bucket, true), idInBucket(bucket, false), idInBucket(bucket, true)
	for _, id := range []uuid.UUID{due, other} {
		e.recordWithEntry(t, id).body = []byte("bytes altered after they were stored")
	}
	e.recordWithEntry(t, intact)

	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"checksum": 1}, got.Mismatches, "only the record of today's bucket is read again")
	assert.Equal(t, 2, got.Rehashed)
	assert.ElementsMatch(t, []string{submissionKey(e.tenant, due), submissionKey(e.tenant, intact)}, e.bucket.gets)
}

func TestDurabilityReconcilerLeavesOutTheSubmissionRecordsOfAPurgedTender(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	purged := uuid.New()
	require.NoError(t, insertTender(asTenant(e.tenant), tenantPool(t, postgres.RoleApp), purged, e.tenant))
	e.submissionOf(t, idInBucket(bucketOfDay(e.today), true), purged)
	e.submissionOf(t, idInBucket(bucketOfDay(e.today), false), purged)
	e.entry(t, e.tenant, "TenderPurged", map[string]any{"tender_id": purged})

	got, err := e.svc.Tenant(context.Background(), e.tenant)
	require.NoError(t, err)
	assert.Empty(t, got.Mismatches, "a purged Tender's records have no object and no entry, and are not checked")
	assert.Equal(t, 0, got.Records)
	assert.Equal(t, 0, got.Rehashed)
	assert.Empty(t, e.bucket.gets)
}

func TestDurabilityReconcilerVisitsATenantWhoseOnlySealedObjectIsASubmissionRecord(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	e.submission(t, uuid.New())
	shard := shardOf(e.tenant)

	tenants, err := pgseal.NewStore(tenantPool(t, postgres.RoleLoop)).ShardTenants(context.Background(), shard)
	require.NoError(t, err)
	assert.Contains(t, tenants, e.tenant, "the shard holds a tenant with a Submission record and no artifact")

	got, err := e.svc.Run(context.Background(), shard)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, got.Mismatches["missing_object"], 1, "its record with no object is reported")
	assert.GreaterOrEqual(t, got.Records, 1)
}

func TestDurabilityReconcilerPushesTheShardsGauges(t *testing.T) {
	e := newDurabilityEnv(t, 500)
	e.artifact(t, uuid.New(), "sealed", true)

	got, err := e.svc.Run(context.Background(), shardOf(e.tenant))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, got.Mismatches["missing_object"], 1, "the run takes the tenants of its shard")
	assert.Equal(t, 1, e.metrics.runs)
	assert.Equal(t, shardOf(e.tenant), e.metrics.shard)
	assert.True(t, e.metrics.finished, "a run that read every tenant sets its last success (§7.4.14 step 12)")
	assert.Equal(t, got.Mismatches, e.metrics.mismatches)

	e.bucket.down = &unavailableError{}
	_, err = e.svc.Run(context.Background(), shardOf(e.tenant))
	assert.Error(t, err)
	assert.Equal(t, 2, e.metrics.runs, "a failed run still pushes what it counted")
	assert.False(t, e.metrics.finished, "and sets no last success")
}

func TestDurabilityReconcilerReturnsEveryStoreAndBucketFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDurabilityEnvWith(t, 2, f)
		// One artifact is in today's re-hash bucket, so every run reads an object for the re-hash and the failure
		// calls are the same in each run.
		bucket := bucketOfDay(e.today)
		other := func() uuid.UUID { return idInBucket(bucket, false) }
		fine, unattached, expired := idInBucket(bucket, true), other(), other()
		e.bucket.put(e.artifact(t, fine, "sealed", true), e.tender)
		e.bucket.put(sealing.EmbeddedKey(e.tenant, fine), e.tender)
		e.bucket.put(e.artifact(t, unattached, "unattached", true), e.tender)
		e.bucket.put(e.artifact(t, expired, "sealed", true), e.tender).retain = time.Now().Add(-time.Hour)
		e.artifact(t, other(), "sealed", true) // no object
		record := uuid.New()
		e.submission(t, record)
		e.bucket.put(submissionKey(e.tenant, record), e.tender)
		e.entry(t, e.tender, "SubmissionRecorded", map[string]any{"submission_id": record})
		e.bucket.put(e.artifact(t, other(), "sealed", false), e.tender)
		e.bucket.put(sealing.SealedKey(e.tenant, uuid.New()), e.tender)
		purged := uuid.New()
		e.entry(t, e.tenant, "TenderPurged", map[string]any{"tender_id": purged})
		e.bucket.put(sealing.SealedKey(e.tenant, uuid.New()), purged)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, err := e.svc.Tenant(context.Background(), e.tenant)
			return err
		}}
	}, nil, nil)
}
