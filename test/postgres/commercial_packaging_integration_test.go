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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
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
