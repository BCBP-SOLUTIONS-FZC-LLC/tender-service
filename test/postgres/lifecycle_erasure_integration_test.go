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
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// erCrypto seals with a reversible encoding that keeps no plain text, and remembers the table and row of each seal.
type erCrypto struct {
	mu    sync.Mutex
	seals map[string]string
}

func newErCrypto() *erCrypto { return &erCrypto{seals: map[string]string{}} }

func erSeal(plain string) string { return "er:" + base64.StdEncoding.EncodeToString([]byte(plain)) }

func (c *erCrypto) Encrypt(_ context.Context, _ uuid.UUID, table string, row uuid.UUID, plain []byte) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seals[table+"/"+row.String()] = string(plain)
	return erSeal(string(plain)), nil
}

func (c *erCrypto) Decrypt(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
	out := make([][]byte, len(items))
	for i, it := range items {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(it.Ciphertext, "er:"))
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

func (c *erCrypto) sealedAs(table string, row uuid.UUID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.seals[table+"/"+row.String()]
	return ok
}

func erPlain(t *testing.T, protected string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(protected, "er:"))
	require.NoError(t, err)
	return string(b)
}

// erEnv is one tenant with a Tender, the erasure job over the purge role, and the admin connection that sets up and reads
// back the rows.
type erEnv struct {
	db     *pgx.Conn
	tenant uuid.UUID
	tender uuid.UUID
	crypto *erCrypto
	job    *svclc.Erasure
	// partners is the store the job reads the partner list through.
	partners portcomm.PartnerStore
	objects  *memObjects
}

func newErEnv(t *testing.T, wrap func(portcomm.PartnerStore) portcomm.PartnerStore) *erEnv {
	t.Helper()
	e := &erEnv{db: admin(t), tenant: uuid.New(), tender: uuid.New(), crypto: newErCrypto(), objects: &memObjects{objects: map[string][]byte{}, uploads: map[string]map[int32][]byte{}}}
	_, err := e.db.Exec(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, e.tender, e.tenant)
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RolePurge)
	tx, log, outbox := postgres.NewTransactor(pool), pgevidence.NewLog(), postgres.NewOutbox()
	e.partners = pgcomm.NewStore(pool)
	if wrap != nil {
		e.partners = wrap(e.partners)
	}
	e.job = svclc.NewErasure(svclc.ErasureDeps{
		Tx: tx, Store: pglc.NewStore(pool), Partners: e.partners, Crypto: e.crypto, Evidence: log, Outbox: outbox, Log: nopLog{},
		Versions: svcdoc.NewErasure(tx, pgdoc.NewStore(pool), e.objects, log, outbox),
	})
	t.Cleanup(func() {
		_, _ = e.db.Exec(context.Background(), `DELETE FROM privacy_request WHERE tenant_id = $1`, e.tenant)
	})
	return e
}

func (e *erEnv) request(t *testing.T, subjectKind string, cols string, args ...any) uuid.UUID {
	t.Helper()
	id := uuid.New()
	all := append([]any{id, e.tenant, subjectKind, uuid.New()}, args...)
	_, err := e.db.Exec(context.Background(), `INSERT INTO privacy_request (id, tenant_id, kind, subject_kind, basis, reference, requested_by_subject_id, `+cols+`)
		VALUES ($1, $2, 'erasure', $3, 'data_subject_request', 'TICKET', $4, `+placeholders(len(args), 5)+`)`, all...)
	require.NoError(t, err)
	return id
}

func placeholders(n, from int) string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, "$"+string(rune('0'+from+i)))
	}
	return strings.Join(out, ", ")
}

func (e *erEnv) state(t *testing.T, id uuid.UUID) (state string, counts map[string]int64) {
	t.Helper()
	var raw []byte
	require.NoError(t, e.db.QueryRow(context.Background(), `SELECT state::text, row_counts FROM privacy_request WHERE id = $1`, id).Scan(&state, &raw))
	if len(raw) > 0 {
		require.NoError(t, json.Unmarshal(raw, &counts))
	}
	return state, counts
}

func (e *erEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.db.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func (e *erEnv) insertGap(t *testing.T, closedBy uuid.UUID, text string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := e.db.Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected) VALUES ($1, $2, $3, 'required_document', $4, $5)`,
		id, e.tenant, e.tender, uuid.NewString(), erSeal(text))
	require.NoError(t, err)
	_, err = e.db.Exec(context.Background(), `UPDATE gap SET state = 'closed', resolution = 'accepted', closed_by_subject_id = $2, closed_at = now() WHERE id = $1`, id, closedBy)
	require.NoError(t, err)
	return id
}

func (e *erEnv) insertPostBid(t *testing.T, by uuid.UUID, text string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := e.db.Exec(context.Background(), `INSERT INTO post_bid_item (id, tenant_id, tender_id, kind, recorded_by_subject_id, recorded_at, protected)
		VALUES ($1, $2, $3, 'query', $4, now(), $5)`, id, e.tenant, e.tender, by, erSeal(text))
	require.NoError(t, err)
	return id
}

func (e *erEnv) insertClarification(t *testing.T, by *uuid.UUID, text string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := e.db.Exec(context.Background(), `INSERT INTO clarification_item (id, tenant_id, tender_id, raised_by_department_id, round, protected, authored_by_subject_id)
		VALUES ($1, $2, $3, $4, 1, $5, $6)`, id, e.tenant, e.tender, uuid.New(), erSeal(text), by)
	require.NoError(t, err)
	return id
}

func (e *erEnv) protected(t *testing.T, table, key string, id uuid.UUID) string {
	t.Helper()
	var p string
	require.NoError(t, e.db.QueryRow(context.Background(), `SELECT protected FROM `+table+` WHERE `+key+` = $1`, id).Scan(&p))
	return p
}

func TestErasureJobErasesTheTextsOfAUser(t *testing.T) {
	ctx := context.Background()
	e := newErEnv(t, nil)
	user, other := uuid.New(), uuid.New()
	gap, otherGap := e.insertGap(t, user, `{"description":"mine"}`), e.insertGap(t, other, `{"description":"theirs"}`)
	// More than one transaction's rows of 100, so the pages are crossed.
	var items []uuid.UUID
	for range 205 {
		items = append(items, e.insertPostBid(t, user, "my question"))
	}
	keptItem := e.insertPostBid(t, other, "their question")
	register := e.insertClarification(t, &user, `{"question":"my register question"}`)
	otherRegister := e.insertClarification(t, &other, `{"question":"their register question"}`)
	systemRegister := e.insertClarification(t, nil, `{"question":"no author"}`)
	waiver := uuid.New()
	_, err := e.db.Exec(ctx, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected) VALUES ($1, $2, now(), $3, $4)`,
		waiver, e.tenant, user, erSeal(`{"reason":"urgent"}`))
	require.NoError(t, err)
	entry := uuid.New()
	_, err = e.db.Exec(ctx, `INSERT INTO evidence_entry_text (tenant_id, entry_id, chain_key, author_subject_id, text_sha256, protected) VALUES ($1, $2, $3, $4, 'sha', $5)`,
		e.tenant, entry, e.tender, user, erSeal(`"reason I gave"`))
	require.NoError(t, err)
	decision, deliverable := uuid.New(), uuid.New()
	_, err = e.db.Exec(ctx, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility, owning_department_id)
		VALUES ($1, $2, $3, $4, 'bond', 'Bid bond', 'v1', 'not_generatable', $5)`, deliverable, e.tenant, e.tender, insertStage(t, e.tenant, e.tender, "generic", false), uuid.New())
	require.NoError(t, err)
	_, err = e.db.Exec(ctx, `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, deliverable_id, offer_round, accountable_subject_id, taken_at, auth_time, inputs,
		rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected) VALUES ($1, $2, $3, 'price', 'approved', 'sealed', $6, 1, $4, now(), now(), '{}',
		'h', 'c', '\x01', 1, now(), $5)`, decision, e.tenant, e.tender, user, erSeal(`{"rationale":"go"}`), deliverable)
	require.NoError(t, err)
	response, otherResponse := uuid.New(), uuid.New()
	for id, by := range map[uuid.UUID]uuid.UUID{response: user, otherResponse: other} {
		_, err = e.db.Exec(ctx, `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until, protected)
			VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-03-15', 'a note')`, id, e.tenant, e.tender, by)
		require.NoError(t, err)
	}
	for _, who := range []uuid.UUID{user, other} {
		_, err = e.db.Exec(ctx, `INSERT INTO drafting_preference (id, tenant_id, user_id, capability, automation) VALUES ($1, $2, $3, 'summarise', true)`, uuid.New(), e.tenant, who)
		require.NoError(t, err)
	}
	compliance, otherCompliance := uuid.New(), uuid.New()
	for id, by := range map[uuid.UUID]uuid.UUID{compliance: user, otherCompliance: other} {
		_, err = e.db.Exec(ctx, `INSERT INTO compliance_item (id, tenant_id, tender_id, statement, recorded_by_subject_id, protected)
			VALUES ($1, $2, $3, 'complies', $4, $5)`, id, e.tenant, e.tender, by, erSeal(`{"requirement":"my words"}`))
		require.NoError(t, err)
	}
	request := e.request(t, "user", "subject_user_id", user)
	// The person's rows are on a restricted Tender, and the job holds no grant on it (LLD §19.4 step 8).
	_, err = e.db.Exec(ctx, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)

	done, err := e.job.RunOnce(ctx)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, done, 1)
	state, counts := e.state(t, request)
	assert.Equal(t, "completed", state)
	assert.Equal(t, map[string]int64{"comment": 0, "gap": 1, "post_bid_item": 205, "two_person_rule_waiver": 1, "evidence_entry_text": 1, "clarification_item": 1, "decision_record": 1,
		"counterparty_response": 1, "drafting_preference": 1, "section_draft": 0, "compliance_item": 1}, counts)
	assert.True(t, lifecycle.IsTombstone([]byte(erPlain(t, e.protected(t, "compliance_item", "id", compliance)))), "a compliance item of the person is a tombstone")
	assert.True(t, e.crypto.sealedAs("compliance_item", compliance), "sealed under its own table and row")
	assert.Equal(t, erSeal(`{"requirement":"my words"}`), e.protected(t, "compliance_item", "id", otherCompliance), "another person's item stays")
	assert.Equal(t, lifecycle.Redacted, e.protected(t, "counterparty_response", "id", response))
	assert.Equal(t, "a note", e.protected(t, "counterparty_response", "id", otherResponse), "another person's note stays")
	for _, id := range append(items, gap) {
		table := "post_bid_item"
		if id == gap {
			table = "gap"
		}
		assert.True(t, lifecycle.IsTombstone([]byte(erPlain(t, e.protected(t, table, "id", id)))), "%s %s is a tombstone", table, id)
		assert.True(t, e.crypto.sealedAs(table, id), "sealed under its own table and row")
	}
	assert.Equal(t, 206, e.count(t, `SELECT count(*) FROM post_bid_item WHERE tenant_id = $1`, e.tenant), "the rows stay")
	assert.Equal(t, erSeal(`{"description":"theirs"}`), e.protected(t, "gap", "id", otherGap), "another person's gap is untouched")
	assert.Equal(t, erSeal("their question"), e.protected(t, "post_bid_item", "id", keptItem))
	assert.True(t, lifecycle.IsTombstone([]byte(erPlain(t, e.protected(t, "clarification_item", "id", register)))), "a Register item of the person is a tombstone")
	assert.True(t, e.crypto.sealedAs("clarification_item", register), "sealed under its own table and row")
	assert.Equal(t, erSeal(`{"question":"their register question"}`), e.protected(t, "clarification_item", "id", otherRegister))
	assert.Equal(t, erSeal(`{"question":"no author"}`), e.protected(t, "clarification_item", "id", systemRegister), "an item no user created is untouched")
	assert.True(t, lifecycle.IsTombstone([]byte(erPlain(t, e.protected(t, "two_person_rule_waiver", "id", waiver)))))
	assert.True(t, lifecycle.IsTombstone([]byte(erPlain(t, e.protected(t, "evidence_entry_text", "entry_id", entry)))))
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM evidence_entry_text WHERE entry_id = $1 AND erased_at IS NOT NULL`, entry), "the erasure time is recorded")
	assert.Equal(t, lifecycle.Redacted, e.protected(t, "decision_record", "id", decision), "a sealed decision takes the redaction marker")
	assert.Equal(t, 0, e.count(t, `SELECT count(*) FROM drafting_preference WHERE tenant_id = $1 AND user_id = $2`, e.tenant, user))
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM drafting_preference WHERE tenant_id = $1 AND user_id = $2`, e.tenant, other))
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'ErasureApplied'`, e.tenant),
		"the entry is in the tenant chain")
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderErasureApplied'`, e.tenant.String()))

	// A second request for the same person finds every value already erased and changes none.
	again := e.request(t, "user", "subject_user_id", user)
	sealedBefore := len(e.crypto.seals)
	_, err = e.job.RunOnce(ctx)
	require.NoError(t, err)
	state, counts = e.state(t, again)
	assert.Equal(t, "completed", state)
	assert.Equal(t, int64(0), counts["post_bid_item"], "a value that is already a tombstone is skipped")
	assert.Equal(t, int64(0), counts["gap"])
	assert.Len(t, e.crypto.seals, sealedBefore, "nothing is sealed again")
}

// erMovingPartners changes the list once after the job read it, as another partner write does between the read and the swap.
type erMovingPartners struct {
	portcomm.PartnerStore
	once    sync.Once
	move    func()
	replace int
	mu      sync.Mutex
}

func (m *erMovingPartners) Protected(ctx context.Context, tenant, tender uuid.UUID) (*string, error) {
	got, err := m.PartnerStore.Protected(ctx, tenant, tender)
	m.once.Do(m.move)
	return got, err
}

func (m *erMovingPartners) Replace(ctx context.Context, tenant, tender uuid.UUID, prev *string, next string) error {
	m.mu.Lock()
	m.replace++
	m.mu.Unlock()
	return m.PartnerStore.Replace(ctx, tenant, tender, prev, next)
}

func erList(t *testing.T, entry uuid.UUID, otherShare string) string {
	t.Helper()
	b, err := json.Marshal(commercial.Partners{
		{ID: uuid.New(), Organisation: "Other", SharePct: json.Number(otherShare), ContactName: ptrTo("Keep Me"), Contributions: []commercial.Contribution{}, EntryVersion: 1},
		{ID: entry, Organisation: "Acme", SharePct: "30", Lead: true, ContactName: ptrTo("Jane Doe"), Contributions: []commercial.Contribution{}, EntryVersion: 1},
	})
	require.NoError(t, err)
	return erSeal(string(b))
}

func ptrTo[T any](v T) *T { return &v }

func TestErasureJobBlanksAPartnerContactAndSurvivesAConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	entry := uuid.New()
	var env *erEnv
	moving := &erMovingPartners{}
	env = newErEnv(t, func(real portcomm.PartnerStore) portcomm.PartnerStore {
		moving.PartnerStore = real
		moving.move = func() {
			_, err := env.db.Exec(ctx, `UPDATE tender SET protected = $2 WHERE id = $1`, env.tender, erList(t, entry, "15"))
			require.NoError(t, err)
		}
		return moving
	})
	_, err := env.db.Exec(ctx, `UPDATE tender SET protected = $2 WHERE id = $1`, env.tender, erList(t, entry, "10"))
	require.NoError(t, err)
	request := env.request(t, "contact", "contact_owner_kind, contact_owner_id, contact_entry_id", "tender_partner", env.tender, entry)

	_, err = env.job.RunOnce(ctx)

	require.NoError(t, err)
	state, counts := env.state(t, request)
	assert.Equal(t, "completed", state)
	assert.Equal(t, map[string]int64{"tender_partner": 1}, counts)
	assert.Equal(t, 2, moving.replace, "the first swap found the list changed and the job read it again")
	var got commercial.Partners
	require.NoError(t, json.Unmarshal([]byte(erPlain(t, env.protected(t, "tender", "id", env.tender))), &got))
	require.Len(t, got, 2)
	assert.Equal(t, json.Number("15"), got[0].SharePct, "the concurrent write is kept")
	assert.Equal(t, "Keep Me", *got[0].ContactName)
	assert.Equal(t, entry, got[1].ID, "the entry id stays")
	assert.Nil(t, got[1].ContactName)
	assert.Equal(t, "Acme", got[1].Organisation)
	assert.True(t, env.crypto.sealedAs(commercial.TablePartners, env.tender), "the list is sealed under the Tender's context")
}

func TestErasureJobPurgesADocumentVersion(t *testing.T) {
	ctx := context.Background()
	e := newErEnv(t, nil)
	version := insertDocumentVersion(t, e.tenant, e.tender)
	request := e.request(t, "document_version", "tender_id, document_version_id, legal_determination_ref", e.tender, version, "LEGAL-1")

	_, err := e.job.RunOnce(ctx)

	require.NoError(t, err)
	state, counts := e.state(t, request)
	assert.Equal(t, "completed", state)
	assert.Equal(t, map[string]int64{"document_version": 1}, counts)
	var reason *string
	var purged *time.Time
	var name *string
	require.NoError(t, e.db.QueryRow(ctx, `SELECT deleted_reason::text, purged_at, name FROM document_version WHERE id = $1`, version).Scan(&reason, &purged, &name))
	assert.Equal(t, "erasure", *reason)
	assert.NotNil(t, purged)
	assert.Nil(t, name)
	assert.Equal(t, 2, e.count(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type IN ('DocumentVersionDeleted', 'DocumentVersionPurged')`, e.tender))
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentPurged'`, e.tender.String()))
}

func TestErasureJobLeavesACitedVersionPending(t *testing.T) {
	ctx := context.Background()
	e := newErEnv(t, nil)
	version := insertDocumentVersion(t, e.tenant, e.tender)
	_, err := e.db.Exec(ctx, `UPDATE document_version SET cited = true WHERE id = $1`, version)
	require.NoError(t, err)
	request := e.request(t, "document_version", "tender_id, document_version_id, legal_determination_ref", e.tender, version, "LEGAL-1")

	_, err = e.job.RunOnce(ctx)

	code, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ErasureRefusedCited, code.Code)
	state, _ := e.state(t, request)
	assert.Equal(t, "pending", state, "a record that cited the version after the request keeps the request open")
	assert.Equal(t, 0, e.count(t, `SELECT count(*) FROM document_version WHERE id = $1 AND purged_at IS NOT NULL`, version))
}
