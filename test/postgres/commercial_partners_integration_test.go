//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// jvCrypto seals with a reversible encoding that keeps no plain text, and remembers the context of each call.
type jvCrypto struct {
	mu       sync.Mutex
	contexts []string
}

func (c *jvCrypto) Encrypt(_ context.Context, tenant uuid.UUID, table string, row uuid.UUID, plain []byte) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contexts = append(c.contexts, tenant.String()+"/"+table+"/"+row.String())
	return "jv:v1:" + base64.StdEncoding.EncodeToString(plain), nil
}

func (c *jvCrypto) Decrypt(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
	out := make([][]byte, len(items))
	for i, it := range items {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(it.Ciphertext, "jv:v1:"))
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

type jvEnv struct {
	partners *svccomm.Partners
	hook     *lockHook
	docs     *svcdoc.Documents
	objects  *memObjects
	crypto   *jvCrypto
	id       identity.Identity
	ctx      context.Context
	tender   uuid.UUID
	keys     int
}

// newJvEnv creates a Tender as a Tender Admin and builds the partner service over the real stores. The Documents service
// of the same Tender checks a partner through it.
func newJvEnv(t *testing.T) *jvEnv {
	t.Helper()
	docs, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	e := &jvEnv{docs: docs, objects: objects, crypto: &jvCrypto{}, id: id, ctx: ctx, tender: d.ID}
	e.hook = &lockHook{TenderAccess: svclc.NewGate(tenders)}
	e.partners = jvPartners(t, e.hook, e.crypto)
	docs.WithPartners(e.partners)
	return e
}

func jvPartners(t *testing.T, tenders *lockHook, crypto port.Encrypter) *svccomm.Partners {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	return svccomm.NewPartners(svccomm.PartnerDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Tenders: tenders, Crypto: crypto, Evidence: pgevidence.NewLog(), Writes: write.NewRunner(tx, pgidem.NewStore()),
	})
}

func (e *jvEnv) key() *write.Key {
	e.keys++
	k := "jv-" + uuid.NewString()
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *jvEnv) add(t *testing.T, in svccomm.NewPartner) commercial.Partner {
	t.Helper()
	p, replayed, err := e.partners.Add(e.ctx, e.id, e.key(), e.tender, in)
	require.NoError(t, err)
	assert.False(t, replayed)
	return p
}

func (e *jvEnv) list(t *testing.T) svccomm.PartnerList {
	t.Helper()
	got, err := e.partners.List(e.ctx, e.id, e.tender)
	require.NoError(t, err)
	return got
}

func jvNew(name, share string, lead bool) svccomm.NewPartner {
	return svccomm.NewPartner{Organisation: name, SharePct: json.Number(share), Lead: lead}
}

// protectedOf reads the stored ciphertext of the Tender's partner list.
func jvProtected(t *testing.T, tender uuid.UUID) *string {
	t.Helper()
	var s *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM tender WHERE id = $1`, tender).Scan(&s))
	return s
}

// jvEntries reads the payloads of the partner entries of the Tender's chain, in order.
func jvEntries(t *testing.T, tender uuid.UUID) (types []string, payloads []string) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(),
		`SELECT entry_type, payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type LIKE 'Partner%' ORDER BY seq`, tender)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var ty, p string
		require.NoError(t, rows.Scan(&ty, &p))
		types, payloads = append(types, ty), append(payloads, p)
	}
	require.NoError(t, rows.Err())
	return types, payloads
}

// jvOwn gives the Tender a Deliverable and one of its Sections.
func jvOwn(t *testing.T, tenant, tender uuid.UUID) (deliverable, section uuid.UUID) {
	t.Helper()
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	deliverable, section = uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
		eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5)`, deliverable, tenant, tender, stage, uuid.New())
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers)
		VALUES ($1, $2, $3, $4, 1, 'Scope', '{1}')`, section, tenant, deliverable, tender)
	require.NoError(t, err)
	return deliverable, section
}

func TestJvPartnersAreAddedListedChangedAndRemoved(t *testing.T) {
	e := newJvEnv(t)
	deliverable, section := jvOwn(t, e.id.TenantID, e.tender)

	assert.Empty(t, e.list(t).Partners, "a Tender with no partner lists none")
	assert.Equal(t, json.Number("100"), e.list(t).CompanyShare)

	lead := e.add(t, svccomm.NewPartner{Organisation: "Acme Civil LLC", SharePct: "40", Lead: true, ContactName: new("Sam Partner"),
		Contributions: []commercial.Contribution{{DeliverableID: &deliverable}, {SectionID: &section}}})
	member := e.add(t, jvNew("Beta Marine WLL", "30.5", false))
	assert.Equal(t, int64(1), lead.EntryVersion)

	got := e.list(t)
	require.Len(t, got.Partners, 2)
	assert.Equal(t, []uuid.UUID{lead.ID, member.ID}, []uuid.UUID{got.Partners[0].ID, got.Partners[1].ID}, "entries stay in the order they were recorded")
	assert.Equal(t, json.Number("29.5"), got.CompanyShare)
	assert.Equal(t, "Sam Partner", *got.Partners[0].ContactName)
	assert.Len(t, got.Partners[0].Contributions, 2)

	changed, err := e.partners.Update(e.ctx, e.id, e.tender, member.ID, 1, commercial.PartnerPatch{SharePct: new(json.Number("35")), Organisation: new("Beta Marine")})
	require.NoError(t, err)
	assert.Equal(t, int64(2), changed.EntryVersion)
	assert.Equal(t, "Beta Marine", e.list(t).Partners[1].Organisation)

	removed, err := e.partners.Remove(e.ctx, e.id, e.tender, member.ID, 2)
	require.NoError(t, err)
	require.NotNil(t, removed.RemovedAt)
	assert.Equal(t, e.id.UserID, *removed.RemovedBy)
	after := e.list(t)
	require.Len(t, after.Partners, 2, "a removed entry stays in the list and resolves by id")
	assert.NotNil(t, after.Partners[1].RemovedAt)
	assert.Equal(t, json.Number("60"), after.CompanyShare, "a removed entry's share returns to the company")

	_, err = e.partners.Update(e.ctx, e.id, e.tender, member.ID, 3, commercial.PartnerPatch{Lead: new(false)})
	assert.Equal(t, "PARTNER_REMOVED", codeName(t, err))
	_, err = e.partners.Remove(e.ctx, e.id, e.tender, member.ID, 3)
	assert.Equal(t, "PARTNER_REMOVED", codeName(t, err), "a repeated removal answers PARTNER_REMOVED")
	_, err = e.partners.Update(e.ctx, e.id, e.tender, uuid.New(), 1, commercial.PartnerPatch{Lead: new(false)})
	assert.Equal(t, "PARTNER_NOT_FOUND", codeName(t, err))

	types, payloads := jvEntries(t, e.tender)
	assert.Equal(t, []string{"PartnerRecorded", "PartnerRecorded", "PartnerChanged", "PartnerRemoved"}, types)
	for i, want := range []uuid.UUID{lead.ID, member.ID, member.ID, member.ID} {
		assert.Contains(t, payloads[i], want.String())
		assert.NotContains(t, payloads[i], "Acme", "an entry carries the partner's id and no name")
		assert.NotContains(t, payloads[i], "Beta")
		assert.NotContains(t, payloads[i], "Sam Partner")
	}
}

func TestJvClearingTheContactLeavesTheStoredEntryWithoutOne(t *testing.T) {
	e := newJvEnv(t)
	p := e.add(t, svccomm.NewPartner{Organisation: "Acme Civil LLC", SharePct: "40", Lead: true, ContactName: new("Sam Partner")})
	require.NotNil(t, e.list(t).Partners[0].ContactName)

	changed, err := e.partners.Update(e.ctx, e.id, e.tender, p.ID, 1, commercial.PartnerPatch{ClearContactName: true})
	require.NoError(t, err)
	assert.Nil(t, changed.ContactName)
	assert.Equal(t, int64(2), changed.EntryVersion)
	assert.Nil(t, e.list(t).Partners[0].ContactName, "the stored list has no contact after the update")
}

func TestJvPartnerListIsEncryptedAtRest(t *testing.T) {
	e := newJvEnv(t)
	assert.Nil(t, jvProtected(t, e.tender), "a Tender with no partner holds no list")

	p := e.add(t, svccomm.NewPartner{Organisation: "Acme Civil LLC", SharePct: "40", Lead: true, ContactName: new("Sam Partner")})
	stored := jvProtected(t, e.tender)
	require.NotNil(t, stored)
	assert.True(t, strings.HasPrefix(*stored, "jv:v1:"), "the column holds the key service's ciphertext")
	for _, plain := range []string{"Acme", "Sam Partner", p.ID.String()} {
		assert.NotContains(t, *stored, plain)
	}
	assert.Contains(t, e.crypto.contexts, e.id.TenantID.String()+"/tender/"+e.tender.String(), "sealed under the Tender's row and the tenant")
}

func TestJvEntryVersionConflictsLeaveTheListAlone(t *testing.T) {
	e := newJvEnv(t)
	p := e.add(t, jvNew("Acme", "40", true))
	before := *jvProtected(t, e.tender)

	_, err := e.partners.Update(e.ctx, e.id, e.tender, p.ID, 9, commercial.PartnerPatch{Lead: new(false)})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	refusal, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, int64(1), refusal.Extensions["current_entry_version"])
	_, err = e.partners.Remove(e.ctx, e.id, e.tender, p.ID, 0)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	refusal, ok = errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, int64(1), refusal.Extensions["current_entry_version"])
	assert.Equal(t, before, *jvProtected(t, e.tender))
	types, _ := jvEntries(t, e.tender)
	assert.Equal(t, []string{"PartnerRecorded"}, types)
}

func TestJvRepeatedKeyAnswersTheFirstPartner(t *testing.T) {
	e := newJvEnv(t)
	key := &write.Key{Value: "jv-once", Fingerprint: "body-1"}
	first, replayed, err := e.partners.Add(e.ctx, e.id, key, e.tender, jvNew("Acme", "40", true))
	require.NoError(t, err)
	assert.False(t, replayed)

	again, replayed, err := e.partners.Add(e.ctx, e.id, key, e.tender, jvNew("Acme", "40", true))
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first, again)
	assert.Len(t, e.list(t).Partners, 1, "the repeat wrote nothing")

	_, _, err = e.partners.Add(e.ctx, e.id, &write.Key{Value: "jv-once", Fingerprint: "body-2"}, e.tender, jvNew("Other", "10", false))
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err))

	e.hook.before = nil
	closeTender(t, e.tender)
	again, replayed, err = e.partners.Add(e.ctx, e.id, key, e.tender, jvNew("Acme", "40", true))
	require.NoError(t, err)
	assert.True(t, replayed, "a repeat replays before the checks, so a closed Tender does not refuse it")
	assert.Equal(t, first.ID, again.ID)
}

func TestJvRulesRefuseAndRollBack(t *testing.T) {
	e := newJvEnv(t)
	e.add(t, jvNew("Acme", "60", true))
	before := *jvProtected(t, e.tender)

	_, _, err := e.partners.Add(e.ctx, e.id, e.key(), e.tender, jvNew("Second lead", "10", true))
	assert.Equal(t, "PARTNER_RULE_VIOLATED", codeName(t, err))
	_, _, err = e.partners.Add(e.ctx, e.id, e.key(), e.tender, jvNew("Too much", "40.01", false))
	assert.Equal(t, "PARTNER_RULE_VIOLATED", codeName(t, err))
	exact := e.add(t, jvNew("Exactly full", "40", false))
	assert.Equal(t, json.Number("0"), e.list(t).CompanyShare)

	_, err = e.partners.Update(e.ctx, e.id, e.tender, exact.ID, 1, commercial.PartnerPatch{Lead: new(true)})
	assert.Equal(t, "PARTNER_RULE_VIOLATED", codeName(t, err))
	assert.NotEqual(t, before, *jvProtected(t, e.tender))
	types, _ := jvEntries(t, e.tender)
	assert.Equal(t, []string{"PartnerRecorded", "PartnerRecorded"}, types, "a refused write appends no entry")
}

func TestJvContributionsNameTheTendersOwnDeliverablesAndSections(t *testing.T) {
	e := newJvEnv(t)
	deliverable, section := jvOwn(t, e.id.TenantID, e.tender)
	other := newJvEnv(t)
	foreign, _ := jvOwn(t, other.id.TenantID, other.tender)

	_, _, err := e.partners.Add(e.ctx, e.id, e.key(), e.tender, svccomm.NewPartner{Organisation: "A", SharePct: "10",
		Contributions: []commercial.Contribution{{DeliverableID: &deliverable}, {DeliverableID: &foreign}, {SectionID: new(uuid.New())}}})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err))
	assert.Empty(t, e.list(t).Partners)

	p := e.add(t, svccomm.NewPartner{Organisation: "A", SharePct: "10", Contributions: []commercial.Contribution{{DeliverableID: &deliverable, SectionID: &section}}})
	assert.Len(t, p.Contributions, 1)

	_, otherSection := jvOwn(t, other.id.TenantID, other.tender)
	before := *jvProtected(t, e.tender)
	for _, c := range []commercial.Contribution{{DeliverableID: &foreign}, {SectionID: &otherSection}} {
		_, err = e.partners.Update(e.ctx, e.id, e.tender, p.ID, 1, commercial.PartnerPatch{Contributions: &[]commercial.Contribution{c}})
		assert.Equal(t, "VALIDATION_FAILED", codeName(t, err))
	}
	assert.Equal(t, before, *jvProtected(t, e.tender))
}

func TestJvClosedTenderRefusesWritesAndStillLists(t *testing.T) {
	e := newJvEnv(t)
	p := e.add(t, jvNew("Acme", "40", true))
	closeTender(t, e.tender)

	_, _, err := e.partners.Add(e.ctx, e.id, e.key(), e.tender, jvNew("B", "10", false))
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	_, err = e.partners.Update(e.ctx, e.id, e.tender, p.ID, 1, commercial.PartnerPatch{Lead: new(false)})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	_, err = e.partners.Remove(e.ctx, e.id, e.tender, p.ID, 1)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	assert.Len(t, e.list(t).Partners, 1)
}

func TestJvRolesAndTenantScoping(t *testing.T) {
	e := newJvEnv(t)
	p := e.add(t, jvNew("Acme", "40", true))

	nobody := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}
	before := *jvProtected(t, e.tender)
	_, err := e.partners.List(e.ctx, nobody, e.tender)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "a member without standing reads nothing")
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}
	deliverable, _ := jvOwn(t, e.id.TenantID, e.tender)
	for dept := range member.Departments {
		_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET owning_department_id = $2 WHERE id = $1`, deliverable, dept)
		require.NoError(t, err)
	}
	for _, c := range []struct {
		caller identity.Identity
		code   string
	}{{nobody, "TENDER_NOT_FOUND"}, {member, "ROLE_INSUFFICIENT"}} {
		_, _, err = e.partners.Add(e.ctx, c.caller, e.key(), e.tender, jvNew("B", "10", false))
		assert.Equal(t, c.code, codeName(t, err), "a caller outside Tender/BD writes nothing")
		_, err = e.partners.Update(e.ctx, c.caller, e.tender, p.ID, 1, commercial.PartnerPatch{Lead: new(false)})
		assert.Equal(t, c.code, codeName(t, err))
		_, err = e.partners.Remove(e.ctx, c.caller, e.tender, p.ID, 1)
		assert.Equal(t, c.code, codeName(t, err))
	}
	assert.Equal(t, before, *jvProtected(t, e.tender))

	stranger := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	strangerCtx := asTenant(stranger.TenantID)
	_, err = e.partners.List(strangerCtx, stranger, e.tender)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "another tenant cannot see the Tender's partners")
	_, _, err = e.partners.Add(strangerCtx, stranger, e.key(), e.tender, jvNew("Intruder", "5", false))
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	_, err = e.partners.PartnerRoles(strangerCtx, stranger.TenantID, e.tender)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	_, err = e.partners.Update(strangerCtx, stranger, e.tender, p.ID, 1, commercial.PartnerPatch{Lead: new(false)})
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	_, err = e.partners.Remove(strangerCtx, stranger, e.tender, p.ID, 1)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	assert.Equal(t, before, *jvProtected(t, e.tender))
	assert.Len(t, e.list(t).Partners, 1)

	again := newJvEnv(t)
	assert.Empty(t, again.list(t).Partners, "another Tender's list is its own")
}

// TestJvListChangedBetweenReadAndLockIsReadAgain drives the interleaving: a second write commits after the first has read
// the list and before it takes the lock, and the first still lands on top of it.
func TestJvListChangedBetweenReadAndLockIsReadAgain(t *testing.T) {
	e := newJvEnv(t)
	other := jvPartners(t, &lockHook{TenderAccess: e.hook.TenderAccess}, e.crypto)
	var racer commercial.Partner
	e.hook.before = func() {
		var err error
		racer, _, err = other.Add(e.ctx, e.id, e.key(), e.tender, jvNew("Racer", "30", false))
		require.NoError(t, err)
	}

	mine := e.add(t, jvNew("Mine", "30", true))

	assert.Equal(t, 2, e.hook.locks, "the first attempt lost the list to the other write and the second one landed")
	got := e.list(t)
	require.Len(t, got.Partners, 2)
	assert.ElementsMatch(t, []uuid.UUID{racer.ID, mine.ID}, []uuid.UUID{got.Partners[0].ID, got.Partners[1].ID}, "neither write was lost")
	types, _ := jvEntries(t, e.tender)
	assert.Equal(t, []string{"PartnerRecorded", "PartnerRecorded"}, types, "the lost attempt left no entry")
}

func TestJvSecondOfTwoUpdatesAtOneVersionConflicts(t *testing.T) {
	e := newJvEnv(t)
	p := e.add(t, jvNew("Acme", "40", true))
	other := jvPartners(t, &lockHook{TenderAccess: e.hook.TenderAccess}, e.crypto)
	e.hook.locks = 0
	e.hook.before = func() {
		_, err := other.Update(e.ctx, e.id, e.tender, p.ID, 1, commercial.PartnerPatch{Organisation: new("First")})
		require.NoError(t, err)
	}

	_, err := e.partners.Update(e.ctx, e.id, e.tender, p.ID, 1, commercial.PartnerPatch{Organisation: new("Second")})

	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	assert.Equal(t, 1, e.hook.locks, "the lost swap is what made the list be read again")
	assert.Equal(t, "First", e.list(t).Partners[0].Organisation)
}

func TestJvTwoWritersBothLand(t *testing.T) {
	e := newJvEnv(t)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = e.partners.Add(e.ctx, e.id, &write.Key{Value: "jv-race-" + uuid.NewString(), Fingerprint: "f"}, e.tender, jvNew("P", "20", false))
		}()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Len(t, e.list(t).Partners, 2)
}

func TestJvDocumentsNamePartnersOfTheirOwnTender(t *testing.T) {
	e := newJvEnv(t)
	active := e.add(t, jvNew("Acme", "40", true))
	gone := e.add(t, jvNew("Gone", "10", false))
	_, err := e.partners.Remove(e.ctx, e.id, e.tender, gone.ID, 1)
	require.NoError(t, err)
	foreign := newJvEnv(t).add(t, jvNew("Elsewhere", "10", false))

	record := func(key string, partner *uuid.UUID, body string) ([]documents.Version, error) {
		b := []byte(body)
		u := upload(key+".pdf", b)
		slots, err := e.docs.UploadURLs(e.ctx, e.id, e.tender, []documents.Upload{u}, false)
		require.NoError(t, err)
		e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), b)
		got, _, err := e.docs.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender,
			[]documents.Recording{{UploadID: slots[0].UploadID, Upload: u, PartnerID: partner}})
		return got, err
	}

	got, err := record("jv-doc-1", &active.ID, "the partner's method statement")
	require.NoError(t, err)
	require.NotNil(t, got[0].PartnerID)
	assert.Equal(t, active.ID, *got[0].PartnerID)
	var stored *uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT partner_id FROM document_version WHERE id = $1`, got[0].ID).Scan(&stored))
	assert.Equal(t, &active.ID, stored, "the version names the partner entry by its id")

	for name, partner := range map[string]*uuid.UUID{"removed": &gone.ID, "another Tender's": &foreign.ID, "unknown": new(uuid.New())} {
		_, err := record("jv-doc-"+name, partner, "a document of "+name)
		assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), name)
	}
	var versions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM document_version WHERE tender_id = $1`, e.tender).Scan(&versions))
	assert.Equal(t, 1, versions, "a refused partner records no version")

	plain, err := record("jv-doc-plain", nil, "a document of the company")
	require.NoError(t, err)
	assert.Nil(t, plain[0].PartnerID)
}

// removeAfterCheck answers the partner check and then runs after, which is how a removal commits between the check and
// the recording transaction.
type removeAfterCheck struct {
	portdoc.PartnerCheck
	after  func()
	checks int
}

func (c *removeAfterCheck) IsActivePartner(ctx context.Context, tenant, tender, partner uuid.UUID) (bool, error) {
	ok, err := c.PartnerCheck.IsActivePartner(ctx, tenant, tender, partner)
	c.checks++
	c.after()
	return ok, err
}

func TestJvDocumentOfAPartnerRemovedAfterTheCheckIsStillRecorded(t *testing.T) {
	e := newJvEnv(t)
	partner := e.add(t, jvNew("Acme", "40", true))
	check := &removeAfterCheck{PartnerCheck: e.partners}
	check.after = func() {
		_, err := e.partners.Remove(e.ctx, e.id, e.tender, partner.ID, 1)
		require.NoError(t, err)
	}
	e.docs.WithPartners(check)
	b := []byte("the partner's method statement")
	u := upload("late-removal.pdf", b)
	slots, err := e.docs.UploadURLs(e.ctx, e.id, e.tender, []documents.Upload{u}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), b)

	got, _, err := e.docs.Record(e.ctx, e.id, &write.Key{Value: "jv-late-removal", Fingerprint: "late"}, e.tender,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: u, PartnerID: &partner.ID}})

	require.NoError(t, err, "§7.6.11 step 8 the check ran before the transaction, so a removal after it does not refuse the document")
	assert.Equal(t, 1, check.checks, "the check ran once, outside the recording transaction")
	require.NotNil(t, e.list(t).Partners[0].RemovedAt, "the removal committed between the check and the recording")
	require.NotNil(t, got[0].PartnerID)
	assert.Equal(t, partner.ID, *got[0].PartnerID)
}

func TestJvSubmissionRecordNamesThePartnersAsTheyStoodWhenSealed(t *testing.T) {
	e := newSubEnv(t)
	partners := jvPartners(t, &lockHook{TenderAccess: svclc.NewGate(e.tenders)}, &jvCrypto{})
	letter := func() sealing.SubmissionBody {
		return sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()}
	}
	record := func(key string, svc *svcseal.Submissions) (sealing.Submission, map[string]any) {
		got, _, err := svc.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, letter())
		require.NoError(t, err)
		return got, e.open(t, got)
	}
	withPartners := sealingSubmissions(t, e, func(d *svcseal.SubmissionDeps) { d.Partners = partners })
	e.activate(t)

	_, none := record("jv-none", withPartners)
	assert.Equal(t, []any{}, none["partners"], "a Tender with no partner seals an empty list")

	lead, _, err := partners.Add(e.ctx, e.id, &write.Key{Value: "jv-lead", Fingerprint: "l"}, e.tender, svccomm.NewPartner{Organisation: "Acme Civil LLC", SharePct: "40", Lead: true})
	require.NoError(t, err)
	member, _, err := partners.Add(e.ctx, e.id, &write.Key{Value: "jv-member", Fingerprint: "m"}, e.tender, svccomm.NewPartner{Organisation: "Beta Marine", SharePct: "20"})
	require.NoError(t, err)
	gone, _, err := partners.Add(e.ctx, e.id, &write.Key{Value: "jv-gone", Fingerprint: "g"}, e.tender, svccomm.NewPartner{Organisation: "Gone Ltd", SharePct: "10"})
	require.NoError(t, err)
	_, err = partners.Remove(e.ctx, e.id, e.tender, gone.ID, 1)
	require.NoError(t, err)
	record2, sealed := record("jv-sealed", withPartners)
	want := []any{
		map[string]any{"partner_id": lead.ID.String(), "role": "lead"},
		map[string]any{"partner_id": member.ID.String(), "role": "partner"},
	}
	assert.Equal(t, want, sealed["partners"], "the entries that are not removed, by id and role")
	raw, err := json.Marshal(sealed)
	require.NoError(t, err)
	for _, name := range []string{"Acme", "Beta", "Gone"} {
		assert.NotContains(t, string(raw), name, "the record names no partner")
	}

	_, err = partners.Remove(e.ctx, e.id, e.tender, lead.ID, 1)
	require.NoError(t, err)
	assert.Equal(t, want, e.open(t, record2)["partners"], "a later removal does not change a sealed record")

	_, later := record("jv-later", withPartners)
	assert.Equal(t, []any{map[string]any{"partner_id": member.ID.String(), "role": "partner"}}, later["partners"],
		"a record sealed after the removal names the partners as they stand then")

	_, noDep := record("jv-nodep", sealingSubmissions(t, e, func(*svcseal.SubmissionDeps) {}))
	assert.NotContains(t, noDep, "partners", "a build with no partner dependency seals no list")
}

func TestJvOnARestrictedTenderFollowsTheGrantLevel(t *testing.T) {
	e := newSecsEnv(t)
	partners := jvPartners(t, &lockHook{TenderAccess: e.deps.Tenders}, &jvCrypto{})
	tenderAdmin := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	add := func() error {
		_, _, err := partners.Add(e.ctx, tenderAdmin, e.key(), e.tender, svccomm.NewPartner{Organisation: "A", SharePct: "10"})
		return err
	}
	list := func() error { _, err := partners.List(e.ctx, tenderAdmin, e.tender); return err }

	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, list()), "no grant")
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, add()), "no grant")
	e.grant = access.Grant{Level: access.LevelView}
	require.NoError(t, list())
	assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", codeName(t, add()), "a view grant")
	e.grant = access.Grant{Level: access.LevelEdit}
	require.NoError(t, add())
}

func TestJvAddCommitsNothingWhenTheEntryFailsOrTheTenderClosedFirst(t *testing.T) {
	cases := []struct {
		name, code string
		build      func(t *testing.T, e *jvEnv) *svccomm.Partners
	}{
		{name: "the evidence append fails", build: func(t *testing.T, e *jvEnv) *svccomm.Partners {
			pool := tenantPool(t, postgres.RoleApp)
			tx := postgres.NewTransactor(pool)
			return svccomm.NewPartners(svccomm.PartnerDeps{Tx: tx, Store: pgcomm.NewStore(pool), Tenders: e.hook, Crypto: e.crypto,
				Evidence: lifecycleFailingEvidence{}, Writes: write.NewRunner(tx, pgidem.NewStore())})
		}},
		{name: "the Tender closes before its lock", code: "TENDER_CLOSED", build: func(t *testing.T, e *jvEnv) *svccomm.Partners {
			e.hook.before = func() { closeTender(t, e.tender) }
			return e.partners
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newJvEnv(t)
			partners := c.build(t, e)
			before := len(entryTypes(t, e.tender))
			key := e.key()

			_, _, err := partners.Add(e.ctx, e.id, key, e.tender, svccomm.NewPartner{Organisation: "A", SharePct: "10"})

			require.Error(t, err)
			if c.code != "" {
				assert.Equal(t, c.code, codeName(t, err))
				assert.Equal(t, 1, e.hook.locks, "the close came between the first check and the lock")
			}
			list, err := e.partners.List(e.ctx, e.id, e.tender)
			require.NoError(t, err)
			assert.Empty(t, list.Partners)
			assert.Len(t, entryTypes(t, e.tender), before)
			var keys int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1
				AND idempotency_key = $2`, e.id.TenantID, key.Value).Scan(&keys))
			assert.Zero(t, keys)
		})
	}
}
