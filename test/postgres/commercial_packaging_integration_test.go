//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type pkgEnv struct {
	store  *pgcomm.PackageStore
	tx     *postgres.Transactor
	ctx    context.Context
	tenant uuid.UUID
	tender uuid.UUID
}

func newPkgEnv(t *testing.T) *pkgEnv {
	t.Helper()
	_, tenders, _ := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "pkg-create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Packaged works"})
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	return &pkgEnv{store: pgcomm.NewPackageStore(pgcomm.NewStore(pool)), tx: postgres.NewTransactor(pool), ctx: ctx, tenant: id.TenantID, tender: d.ID}
}

func (e *pkgEnv) in(t *testing.T, fn func(ctx context.Context)) {
	t.Helper()
	require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error { fn(ctx); return nil }))
}

func (e *pkgEnv) insert(t *testing.T, kind string, envelope *string) commercial.SubmissionPackage {
	t.Helper()
	var got commercial.SubmissionPackage
	e.in(t, func(ctx context.Context) {
		require.NoError(t, e.store.Supersede(ctx, e.tenant, e.tender, kind, envelope))
		var err error
		got, err = e.store.Insert(ctx, commercial.SubmissionPackage{
			ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, Kind: kind, Envelope: envelope, RequestedBy: uuid.New(),
			ArtifactIDs: []uuid.UUID{uuid.New()}, Rules: []byte(`{"entries":[]}`), RulesSource: commercial.RulesFromTender, RulesHash: "ab",
		})
		require.NoError(t, err)
	})
	return got
}

func TestPackageStoreRulesAndLifecycle(t *testing.T) {
	e := newPkgEnv(t)
	e.in(t, func(ctx context.Context) {
		got, err := e.store.Rules(ctx, e.tenant, e.tender)
		require.NoError(t, err)
		assert.False(t, len(got.Tender) > 0 && string(got.Tender) != "null", "a new Tender has no rule set of its own")
		ref, err := e.store.ClientReference(ctx, e.tenant, e.tender)
		require.NoError(t, err)
		assert.Empty(t, ref)
		_, _, err = e.store.Sources(ctx, e.tenant, e.tender, []uuid.UUID{uuid.New()}, []uuid.UUID{uuid.New()})
		require.NoError(t, err)
		ok, err := e.store.NativeVersionsOK(ctx, e.tenant, e.tender, []uuid.UUID{uuid.New()})
		require.NoError(t, err)
		assert.Empty(t, ok)
	})

	first := e.insert(t, "main_offer", nil)
	assert.Equal(t, commercial.PackageAssembling, first.State)
	second := e.insert(t, "main_offer", nil)
	e.insert(t, "revised_offer", nil)

	e.in(t, func(ctx context.Context) {
		old, err := e.store.Get(ctx, e.tenant, e.tender, first.ID)
		require.NoError(t, err)
		assert.Equal(t, commercial.PackageSuperseded, old.State, "a new request supersedes the live package of its kind")
		_, err = e.store.Get(ctx, e.tenant, e.tender, uuid.New())
		assert.ErrorIs(t, err, commercial.ErrPackageNotFound)
		_, err = e.store.Package(ctx, e.tenant, uuid.New())
		assert.ErrorIs(t, err, commercial.ErrPackageNotFound)

		page, err := e.store.List(ctx, e.tenant, e.tender, nil, 2)
		require.NoError(t, err)
		require.Len(t, page, 2)
		rest, err := e.store.List(ctx, e.tenant, e.tender, &portcomm.PackageCursor{At: page[1].CreatedAt, ID: page[1].ID}, 5)
		require.NoError(t, err)
		require.Len(t, rest, 1, "three packages in two pages")
		assert.Equal(t, first.ID, rest[0].ID)
		assert.NotEqual(t, rest[0].ID, page[0].ID)
	})

	e.in(t, func(ctx context.Context) {
		offer, err := e.store.OfferPackage(ctx, e.tenant, second.ID)
		require.NoError(t, err)
		assert.False(t, offer.Assembled)
		moved, err := e.store.RecordAssembled(ctx, e.tenant, first.ID, portcomm.Assembled{ObjectKey: "k", PackageHash: "h", SizeBytes: 3})
		require.NoError(t, err)
		assert.False(t, moved, "only an assembling row moves")
		moved, err = e.store.RecordAssembled(ctx, e.tenant, second.ID, portcomm.Assembled{
			Manifest: []commercial.ManifestEntry{{Path: "a.pdf", ConvertedKey: "c1"}}, Checks: []commercial.Check{{RuleKind: "format", Passed: false}},
			Failed: 1, ObjectKey: "k2", PackageHash: "h2", SizeBytes: 9,
		})
		require.NoError(t, err)
		assert.True(t, moved)
		offer, err = e.store.OfferPackage(ctx, e.tenant, second.ID)
		require.NoError(t, err)
		assert.True(t, offer.Assembled)
		assert.Equal(t, 1, offer.Failed)
		assert.Equal(t, "h2", offer.Hash)
		assert.Equal(t, []string{"k2", "c1"}, offer.ObjectKeys)
		got, err := e.store.Get(ctx, e.tenant, e.tender, second.ID)
		require.NoError(t, err)
		assert.Len(t, got.Manifest, 1)
		assert.Len(t, got.Checks, 1)
	})
}

func TestPackageStoreReadsAndWritesOnlyItsTenantsRows(t *testing.T) {
	e, other := newPkgEnv(t), newPkgEnv(t)
	mine := e.insert(t, "main_offer", nil)
	other.insert(t, "main_offer", nil)

	e.in(t, func(ctx context.Context) {
		page, err := e.store.List(ctx, e.tenant, e.tender, nil, 10)
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.Equal(t, mine.ID, page[0].ID)
		page, err = e.store.List(ctx, e.tenant, other.tender, nil, 10)
		require.NoError(t, err)
		assert.Empty(t, page)
	})
	other.in(t, func(ctx context.Context) {
		_, err := other.store.Get(ctx, e.tenant, e.tender, mine.ID)
		assert.ErrorIs(t, err, commercial.ErrPackageNotFound)
		_, err = other.store.Package(ctx, e.tenant, mine.ID)
		assert.ErrorIs(t, err, commercial.ErrPackageNotFound)
		page, err := other.store.List(ctx, e.tenant, e.tender, nil, 10)
		require.NoError(t, err)
		assert.Empty(t, page)
	})
}

func TestPackageStoreRuleSetsAndSupersede(t *testing.T) {
	e := newPkgEnv(t)
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, packaging_rules, source_version, restore_epoch)
		VALUES ($1, $2, 'Client', 'owner', '{"max_file_bytes": 1048576}', 1, 0)`, client, e.tenant)
	require.NoError(t, err)
	var version int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `UPDATE tender SET client_id = $2 WHERE id = $1 RETURNING record_version`,
		e.tender, client).Scan(&version))

	e.in(t, func(ctx context.Context) {
		next, err := e.store.SetRules(ctx, e.tenant, e.tender, version, []byte(`{"max_file_bytes": 2097152}`))
		require.NoError(t, err)
		assert.Equal(t, version+1, next)
		in, err := e.store.Rules(ctx, e.tenant, e.tender)
		require.NoError(t, err)
		assert.JSONEq(t, `{"max_file_bytes": 2097152}`, string(in.Tender))
		assert.JSONEq(t, `{"max_file_bytes": 1048576}`, string(in.Client))
	})
	err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		_, err := e.store.SetRules(ctx, e.tenant, e.tender, version, nil)
		return err
	})
	assert.ErrorIs(t, err, commercial.ErrNotFound, "a stale record version updates no row")

	sealed, commercialEnvelope := "technical", "commercial"
	technical := e.insert(t, "main_offer", &sealed)
	priced := e.insert(t, "main_offer", &commercialEnvelope)
	e.insert(t, "main_offer", &sealed)
	e.in(t, func(ctx context.Context) {
		got, err := e.store.Get(ctx, e.tenant, e.tender, technical.ID)
		require.NoError(t, err)
		assert.Equal(t, commercial.PackageSuperseded, got.State)
		got, err = e.store.Get(ctx, e.tenant, e.tender, priced.ID)
		require.NoError(t, err)
		assert.Equal(t, commercial.PackageAssembling, got.State, "another envelope's package stays")
	})
}

func TestPackageSourcesAreTheTendersSealedArtifacts(t *testing.T) {
	e := newPkgRequestEnv(t)
	store := pgcomm.NewPackageStore(pgcomm.NewStore(tenantPool(t, postgres.RoleApp)))

	arts, natives, err := store.Sources(e.ctx, e.id.TenantID, e.tender, []uuid.UUID{e.artifact, uuid.New()}, []uuid.UUID{uuid.New()})

	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, e.artifact, arts[0].ID)
	assert.NotEmpty(t, arts[0].SealedHash)
	assert.NotEmpty(t, arts[0].SealedObjectKey)
	assert.Empty(t, natives)
	arts, _, err = store.Sources(e.ctx, e.id.TenantID, uuid.New(), []uuid.UUID{e.artifact}, nil)
	require.NoError(t, err)
	assert.Empty(t, arts, "another Tender's artifact is no source")
}

func TestPackagingWritesRollBackWithAFailedEntry(t *testing.T) {
	e := newPkgRequestEnv(t)
	first := e.request(t, "first")
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	broken := svccomm.NewPackaging(svccomm.PackagingDeps{
		Tx: tx, Store: packagingFailingInsert{pgcomm.NewPackageStore(pgcomm.NewStore(pool))}, Tenders: e.lock, Checks: e.submissions, Keys: e.keys,
		Evidence: lifecycleFailingEvidence{}, Writes: write.NewRunner(tx, pgidem.NewStore()), MaxFiles: 10, MaxBytes: 1 << 30,
	})

	_, _, err := broken.Request(e.ctx, e.id, &write.Key{Value: "second", Fingerprint: "second"}, e.tender,
		svccomm.NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{e.artifact}})
	require.ErrorIs(t, err, errInjected)

	state, _, _ := e.stored(t, first.ID)
	assert.Equal(t, commercial.PackageAssembling, state, "the supersede rolled back")
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM submission_package WHERE tender_id = $1`, e.tender).Scan(&rows))
	assert.Equal(t, 1, rows)

	var version int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `UPDATE tender SET packaging_rules = '{"max_file_bytes": 2097152}' WHERE id = $1
		RETURNING record_version`, e.tender).Scan(&version))
	_, err = broken.SetRules(e.ctx, e.id, e.tender, version, nil)
	require.ErrorContains(t, err, "evidence log unavailable")
	var rules string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT packaging_rules::text FROM tender WHERE id = $1`, e.tender).Scan(&rules))
	assert.JSONEq(t, `{"max_file_bytes": 2097152}`, rules, "the cleared rule set rolled back")
}

type packagingFailingInsert struct{ portcomm.PackageStore }

func (packagingFailingInsert) Insert(context.Context, commercial.SubmissionPackage) (commercial.SubmissionPackage, error) {
	return commercial.SubmissionPackage{}, errInjected
}

func TestPackageStoreAttemptsAndClaim(t *testing.T) {
	e := newPkgEnv(t)
	p := e.insert(t, "main_offer", nil)
	env := "technical"
	other := e.insert(t, "main_offer", &env)

	e.in(t, func(ctx context.Context) {
		past := time.Now().Add(-time.Minute)
		state, err := e.store.RecordAttemptFailed(ctx, e.tenant, p.ID, past, false, "")
		require.NoError(t, err)
		assert.Equal(t, commercial.PackageAssembling, state, "a failed attempt leaves it assembling")
		state, err = e.store.RecordAttemptFailed(ctx, e.tenant, other.ID, past, true, commercial.FailConverter)
		require.NoError(t, err)
		assert.Equal(t, commercial.PackageFailed, state)
		state, err = e.store.RecordAttemptFailed(ctx, e.tenant, other.ID, past, true, commercial.FailConverter)
		require.NoError(t, err)
		assert.Empty(t, state, "a package that is no longer assembling is not touched")
		got, err := e.store.Get(ctx, e.tenant, e.tender, other.ID)
		require.NoError(t, err)
		require.NotNil(t, got.FailureReason)
		assert.Equal(t, commercial.FailConverter, *got.FailureReason)
	})

	loop := pgcomm.NewPackageStore(pgcomm.NewStore(tenantPool(t, postgres.RoleLoop)))
	refs, err := loop.Claim(context.Background(), time.Minute, 50)
	require.NoError(t, err)
	var mine []uuid.UUID
	for _, r := range refs {
		if r.TenantID == e.tenant {
			mine = append(mine, r.ID)
		}
	}
	assert.Equal(t, []uuid.UUID{p.ID}, mine, "only the due assembling package of this tenant is claimed")
}

// pkgRequestEnv is the package request service over the real stores, beside the service that records the offer.
type pkgRequestEnv struct {
	*offpkgEnv
	packaging *svccomm.Packaging
}

func newPkgRequestEnv(t *testing.T) *pkgRequestEnv {
	t.Helper()
	e := newOffpkgEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	return &pkgRequestEnv{offpkgEnv: e, packaging: svccomm.NewPackaging(svccomm.PackagingDeps{
		Tx: tx, Store: pgcomm.NewPackageStore(pgcomm.NewStore(pool)), Tenders: e.lock, Checks: e.submissions, Keys: e.keys,
		Evidence: pgevidence.NewLog(), Writes: write.NewRunner(tx, pgidem.NewStore()), MaxFiles: 10, MaxBytes: 1 << 30,
	})}
}

func (e *pkgRequestEnv) request(t *testing.T, key string) commercial.SubmissionPackage {
	t.Helper()
	got, _, err := e.packaging.Request(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender,
		svccomm.NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{e.artifact}})
	require.NoError(t, err)
	return got
}

// stored is the state, package hash and failure reason of a package of the Tender.
func (e *pkgRequestEnv) stored(t *testing.T, id uuid.UUID) (state, hash, reason string) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, coalesce(package_hash, ''), coalesce(failure_reason, '')
		FROM submission_package WHERE tenant_id = $1 AND tender_id = $2 AND id = $3`, e.id.TenantID, e.tender, id).Scan(&state, &hash, &reason))
	return state, hash, reason
}

func (e *pkgRequestEnv) live(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM submission_package WHERE tenant_id = $1 AND tender_id = $2
		AND state = 'assembling'`, e.id.TenantID, e.tender).Scan(&n))
	return n
}

func TestPackageIsRequestedAgainAfterTheFirstIsAssembledOrFailed(t *testing.T) {
	e := newPkgRequestEnv(t)
	first := e.request(t, "first")
	e.assemble(t, first.ID, "archive-1")

	second := e.request(t, "second")
	state, hash, _ := e.stored(t, first.ID)
	assert.Equal(t, commercial.PackageSuperseded, state)
	assert.Equal(t, "package-hash-1", hash, "the purge finds the archive by its row")

	_, err := admin(t).Exec(context.Background(), `UPDATE submission_package SET state = 'failed', failure_reason = 'converter_unavailable'
		WHERE id = $1 AND tenant_id = $2`, second.ID, e.id.TenantID)
	require.NoError(t, err)
	third := e.request(t, "third")
	state, _, reason := e.stored(t, second.ID)
	assert.Equal(t, commercial.PackageSuperseded, state)
	assert.Equal(t, commercial.FailConverter, reason)
	assert.Equal(t, commercial.PackageAssembling, third.State)
	assert.Equal(t, 1, e.live(t))
}

func TestPackageIsRequestedAgainAfterARecordNamesTheFirst(t *testing.T) {
	e := newPkgRequestEnv(t)
	named := e.request(t, "first")
	e.assemble(t, named.ID, "archive-1")
	_, _, err := e.record("offer", named.ID)
	require.NoError(t, err)
	e.activate(t)

	next := e.request(t, "second")
	e.assemble(t, next.ID, "archive-2")
	e.request(t, "third")

	state, hash, _ := e.stored(t, named.ID)
	assert.Equal(t, commercial.PackageAssembled, state, "a package a record names stays assembled beside a later one")
	assert.Equal(t, "package-hash-1", hash)
	state, _, _ = e.stored(t, next.ID)
	assert.Equal(t, commercial.PackageSuperseded, state)
	assert.Equal(t, 1, e.live(t))
}

func TestTwoPackageRequestsAtOnceLeaveOneLivePackage(t *testing.T) {
	e := newPkgRequestEnv(t)
	var inner commercial.SubmissionPackage
	// The second request commits after the first one's checks and before it locks the Tender.
	e.lock.before = func() { inner = e.request(t, "second") }
	outer := e.request(t, "first")

	require.NotEqual(t, uuid.Nil, inner.ID, "the second request ran between the first one's checks and its lock")
	state, _, _ := e.stored(t, inner.ID)
	assert.Equal(t, commercial.PackageSuperseded, state)
	assert.Equal(t, commercial.PackageAssembling, outer.State)
	assert.Equal(t, 1, e.live(t))
}

func TestPackageRequestCopiesTheRuleSetInForceUnderTheTenderLock(t *testing.T) {
	e := newPkgRequestEnv(t)
	changed := false
	e.lock.before = func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET packaging_rules = '{"max_file_bytes": 2097152}' WHERE id = $1 AND tenant_id = $2`,
			e.tender, e.id.TenantID)
		require.NoError(t, err)
		changed = true
	}
	got := e.request(t, "first")

	require.True(t, changed)
	assert.Equal(t, commercial.RulesFromTender, got.RulesSource)
	assert.JSONEq(t, `{"max_file_bytes": 2097152}`, string(got.Rules))
}

func TestAnAssembledPackageAcceptsOnlyTheMoveToSuperseded(t *testing.T) {
	e := newPkgRequestEnv(t)
	named := e.request(t, "first")
	e.assemble(t, named.ID, "archive-1")
	_, _, err := e.record("offer", named.ID)
	require.NoError(t, err)
	e.activate(t)
	free := e.request(t, "second")
	e.assemble(t, free.ID, "archive-2")
	exec := func(set string, id uuid.UUID) error {
		_, err := admin(t).Exec(context.Background(), "UPDATE submission_package SET "+set+" WHERE id = $1 AND tenant_id = $2", id, e.id.TenantID)
		return err
	}

	for _, set := range []string{"package_hash = 'other'", "object_key = 'other'", "failed_check_count = 2", "next_attempt_at = now()",
		"state = 'superseded', package_hash = 'other'"} {
		assert.ErrorContains(t, exec(set, free.ID), "assembled package never changes", set)
	}
	assert.ErrorContains(t, exec("state = 'superseded'", named.ID), "a Submission record names the package")
	require.NoError(t, exec("state = 'superseded'", free.ID))
}

func TestPackagingWritesOnARestrictedTenderNeedAnEditGrant(t *testing.T) {
	e := newSecsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	svc := svccomm.NewPackaging(svccomm.PackagingDeps{
		Tx: tx, Store: pgcomm.NewPackageStore(pgcomm.NewStore(pool)), Tenders: e.deps.Tenders,
		Evidence: pgevidence.NewLog(), Writes: write.NewRunner(tx, pgidem.NewStore()), MaxFiles: 10, MaxBytes: 1 << 30,
	})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.grant = access.Grant{Level: access.LevelView}
	caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	_, err = svc.SetRules(e.ctx, caller, e.tender, 1, nil)
	assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", codeName(t, err), "set the rules")
	_, _, err = svc.Request(e.ctx, e.bd, &write.Key{Value: "restricted", Fingerprint: "r"}, e.tender,
		svccomm.NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{uuid.New()}})
	assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", codeName(t, err), "request a package")
	var written int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (SELECT count(*) FROM submission_package WHERE tender_id = $1)
		+ (SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = $2)`, e.tender, commercial.EntryPackagingRulesChanged).Scan(&written))
	assert.Zero(t, written)
}
