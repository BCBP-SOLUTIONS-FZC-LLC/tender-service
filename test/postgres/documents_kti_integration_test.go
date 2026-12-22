//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// openCrypto seals by encoding, so a test can write a protected object and read it back.
type openCrypto struct{}

func (openCrypto) Encrypt(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
	return "vault:v1:" + base64.StdEncoding.EncodeToString(plain), nil
}

func (openCrypto) Decrypt(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
	out := make([][]byte, len(items))
	for i, it := range items {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(it.Ciphertext, "vault:v1:"))
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

// clashingKeys moves the record version before each of the first clashes writes.
type clashingKeys struct {
	*pgdoc.Store
	t       *testing.T
	clashes int
}

func (c *clashingKeys) WriteKey(ctx context.Context, tenantID, versionID uuid.UUID, rv int64, protected string) (documents.KeyVersion, error) {
	if c.clashes > 0 {
		c.clashes--
		_, err := admin(c.t).Exec(context.Background(), `UPDATE kti_version SET record_version = record_version + 1 WHERE id = $1`, versionID)
		require.NoError(c.t, err)
	}
	return c.Store.WriteKey(ctx, tenantID, versionID, rv, protected)
}

var _ portdoc.KeyStore = (*clashingKeys)(nil)

func insertKey(t *testing.T, tenant, tender uuid.UUID, versionNo int, info documents.KeyInformation) uuid.UUID {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(info)
	require.NoError(t, err)
	sealed, _ := openCrypto{}.Encrypt(context.Background(), tenant, documents.KeyTable, id, b)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, extraction_ref, profile_version, protected)
		VALUES ($1, $2, $3, $4, $5, '7', $6)`, id, tenant, tender, versionNo, id.String(), sealed)
	require.NoError(t, err)
	return id
}

func keyInfo(deadline string) documents.KeyInformation {
	return documents.KeyInformation{EvidenceGrade: "B", Fields: []documents.KeyField{
		{Key: "closing_date", Group: "dates", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "c1", Text: deadline}},
			Interpretation: map[string]any{"value": "2027-01-15T12:00:00Z"}},
		{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "b1", Text: "bid bond of 2%"}},
			Interpretation: map[string]any{"value": "2%"}},
		{Key: "site_visit", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeNotApplicable, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}},
		{Key: "insurance", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeNoSupport, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}},
	}}
}

func TestKeyInformationReadsAndChanges(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	store := &clashingKeys{Store: pgdoc.NewStore(pool), t: t}
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		store, fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	tid := e.tender(t)

	_, err = keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{})
	assert.Equal(t, "KEY_INFORMATION_NOT_FOUND", codeName(t, err))
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	insertKey(t, e.id.TenantID, tid, 2, keyInfo("15 Jan 2027, noon"))
	stage := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)

	view, err := keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{Compare: true, Group: documents.ReturnablesGroup})
	require.NoError(t, err)
	assert.Equal(t, 2, view.Version.VersionNo)
	assert.True(t, view.Latest)
	assert.Len(t, view.Info.Fields, 3, "the group filter applies after decryption")
	assert.Equal(t, []string{"closing_date"}, view.Changed, "only the extract that changed")
	one := 1
	view, err = keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{VersionNo: &one, FieldKeys: []string{"bid_bond"}})
	require.NoError(t, err)
	assert.False(t, view.Latest)
	assert.Len(t, view.Info.Fields, 1)
	vs, err := keys.Versions(e.ctx, e.id, tid, nil, 10)
	require.NoError(t, err)
	require.Len(t, vs, 2)
	assert.Equal(t, 2, vs[0].VersionNo, "newest first")
	vs, err = keys.Versions(e.ctx, e.id, tid, &vs[0].VersionNo, 10)
	require.NoError(t, err)
	assert.Len(t, vs, 1)

	confirm := svcdoc.KeyChange{VersionNo: 2, Revision: 0, Change: documents.FieldChange{Kind: documents.ChangeConfirm}}
	_, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 1, Change: confirm.Change})
	assert.Equal(t, "KEY_VERSION_SUPERSEDED", codeName(t, err))
	_, err = keys.Change(e.ctx, e.id, tid, "missing", confirm)
	assert.Equal(t, "KEY_FIELD_NOT_FOUND", codeName(t, err))
	note := "checked against the invitation letter"
	confirm.Note = &note
	store.clashes = 1
	f, err := keys.Change(e.ctx, e.id, tid, "bid_bond", confirm)
	require.NoError(t, err, "one record-version clash is read again and applied")
	assert.Equal(t, documents.Verified, f.Verification)
	assert.Equal(t, 1, f.Revision)
	_, err = keys.Change(e.ctx, e.id, tid, "bid_bond", confirm)
	assert.Equal(t, "KEY_FIELD_REVISION_CONFLICT", codeName(t, err))
	store.clashes = 2
	_, err = keys.Change(e.ctx, e.id, tid, "bid_bond", svcdoc.KeyChange{VersionNo: 2, Revision: 1, Change: documents.FieldChange{Kind: documents.ChangeDispute}})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))

	moved := time.Date(2027, 1, 22, 12, 0, 0, 0, time.UTC)
	_, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 2, Change: documents.FieldChange{
		Kind: documents.ChangeCorrect, Interpretation: map[string]any{"value": "next week"}}})
	assert.Equal(t, "KEY_VALUE_INVALID", codeName(t, err), "a date field needs a date")
	_, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 2, Change: documents.FieldChange{
		Kind: documents.ChangeCorrect, Interpretation: map[string]any{"duration_days": float64(7)}}})
	assert.Equal(t, "KEY_VALUE_INVALID", codeName(t, err), "the submission deadline is not given as a duration from itself")
	f, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 2, Change: documents.FieldChange{
		Kind: documents.ChangeCorrect, Interpretation: map[string]any{"value": moved.Format(time.RFC3339)}}})
	require.NoError(t, err)
	assert.Equal(t, 1, f.Revision)
	var deadline, base time.Time
	ctx := context.Background()
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT submission_deadline FROM tender WHERE id = $1`, tid).Scan(&deadline))
	assert.True(t, moved.Equal(deadline), "the corrected deadline is copied onto the Tender")
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT base_date FROM stage WHERE id = $1`, stage).Scan(&base))
	assert.True(t, moved.Equal(base), "and becomes the base date of the live Stages")
	assert.Equal(t, []string{"TenderDeadlineMoved", "TenderDetailsChanged"}, outboxTypes(t, tid.String())[1:])
	assert.Equal(t, []string{documents.EntryKeyVerified, documents.EntryKeyVerified}, entryTypes(t, tid)[1:])
	var texts int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_entry_text WHERE chain_key = $1`, tid).Scan(&texts))
	assert.Equal(t, 1, texts, "the note is kept in the entry text")

	_, items, err := keys.Returnables(e.ctx, e.id, tid)
	require.NoError(t, err)
	require.Len(t, items, 2, "a returnable with no supporting evidence is not required")
	assert.Equal(t, documents.ReturnableOutstanding, items[0].ReturnableStatus())
	assert.Equal(t, documents.ReturnableNotApplicable, items[1].ReturnableStatus())
	f, err = keys.Mark(e.ctx, e.id, tid, "bid_bond", 2, 1, documents.ReturnableSupplied)
	require.NoError(t, err)
	assert.Equal(t, documents.ReturnableSupplied, f.ReturnableStatus())
	_, err = keys.Mark(e.ctx, e.id, tid, "site_visit", 2, 0, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err))
	_, err = keys.Mark(e.ctx, e.id, tid, "closing_date", 2, 1, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err))
	assert.Equal(t, documents.EntryReturnableMark, last(entryTypes(t, tid)))

	closeTender(t, tid)
	_, err = keys.Mark(e.ctx, e.id, tid, "bid_bond", 2, 2, documents.ReturnableOutstanding)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestKeyChange_ConfirmOrDisputeWithAnInterpretation_LeavesTheInterpretationAndTheTenderDate(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	var before *time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT submission_deadline FROM tender WHERE id = $1`, tid).Scan(&before))
	moved := map[string]any{"value": "2027-03-01T12:00:00Z"}

	f, err := keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 1, Revision: 0,
		Change: documents.FieldChange{Kind: documents.ChangeConfirm, Interpretation: moved}})
	require.NoError(t, err)
	assert.Equal(t, documents.Verified, f.Verification)
	assert.Equal(t, "2027-01-15T12:00:00Z", f.Interpretation["value"], "a confirmation keeps the interpretation the version holds")
	f, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 1, Revision: 1,
		Change: documents.FieldChange{Kind: documents.ChangeDispute, Interpretation: moved}})
	require.NoError(t, err)
	assert.Equal(t, "2027-01-15T12:00:00Z", f.Interpretation["value"], "a dispute keeps it too")

	var after *time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT submission_deadline FROM tender WHERE id = $1`, tid).Scan(&after))
	assert.Equal(t, before, after, "neither change copies a date onto the Tender")
}

// insertClientDocument inserts a live client document of the Tender with the role.
func insertClientDocument(t *testing.T, tenant, tender uuid.UUID, role string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), $7, 'claim', 0)`, id, tenant, tender, uuid.New(), "k-"+id.String(), id.String(), role)
	require.NoError(t, err)
	return id
}

func newKeysOver(t *testing.T, e *versionsEnv) *svcdoc.Keys {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	return svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
}

func TestAddendumAcknowledgedReturnableIsListedAndMarked(t *testing.T) {
	e := newVersionsEnv(t)
	keys := newKeysOver(t, e)
	tid := e.tender(t)

	_, _, err := keys.Returnables(e.ctx, e.id, tid)
	assert.Equal(t, "KEY_INFORMATION_NOT_FOUND", codeName(t, err), "no version and no addendum")

	first := insertClientDocument(t, e.id.TenantID, tid, documents.RoleAddendum)
	_, items, err := keys.Returnables(e.ctx, e.id, tid)
	require.NoError(t, err, "an addendum is listed before the first extraction")
	require.Len(t, items, 1)
	assert.Equal(t, documents.AddendumKey(first), items[0].Key)
	assert.Equal(t, documents.ReturnableOutstanding, items[0].ReturnableStatus())

	second := insertClientDocument(t, e.id.TenantID, tid, documents.RoleAddendum)
	insertClientDocument(t, e.id.TenantID, tid, "unknown")
	other := e.tender(t)
	elsewhere := insertClientDocument(t, e.id.TenantID, other, documents.RoleAddendum)
	gone := insertClientDocument(t, e.id.TenantID, tid, documents.RoleAddendum)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day' WHERE id = $1`, gone)
	require.NoError(t, err)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))

	_, items, err = keys.Returnables(e.ctx, e.id, tid)
	require.NoError(t, err)
	var got []string
	revision := map[string]int{}
	for _, f := range items {
		got = append(got, f.Key)
		revision[f.Key] = f.Revision
	}
	assert.ElementsMatch(t, []string{"bid_bond", "site_visit", documents.AddendumKey(first), documents.AddendumKey(second)}, got,
		"one returnable per live addendum of the Tender, after the returnables of the version (§2.8.1)")
	assert.Equal(t, "bid_bond", got[0])

	f, err := keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(first), 0, revision[documents.AddendumKey(first)], documents.ReturnableSupplied)
	require.NoError(t, err)
	assert.Equal(t, documents.ReturnableSupplied, f.ReturnableStatus())
	require.NotNil(t, f.ReturnableMarkedBy)
	assert.Equal(t, e.id.UserID, *f.ReturnableMarkedBy)
	_, items, err = keys.Returnables(e.ctx, e.id, tid)
	require.NoError(t, err)
	status := map[string]string{}
	for _, f := range items {
		status[f.Key], revision[f.Key] = f.ReturnableStatus(), f.Revision
	}
	assert.Equal(t, documents.ReturnableSupplied, status[documents.AddendumKey(first)])
	assert.Equal(t, documents.ReturnableOutstanding, status[documents.AddendumKey(second)])
	assert.Equal(t, f.Revision, revision[documents.AddendumKey(first)], "the answer carries the revision the list shows")

	_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(first), 0, revision[documents.AddendumKey(first)], documents.ReturnableSupplied)
	assert.Equal(t, "KEY_FIELD_MOVE_INVALID", codeName(t, err), "supplied to supplied is no move")
	_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(first), 0, 0, documents.ReturnableNotApplicable)
	assert.Equal(t, "KEY_FIELD_REVISION_CONFLICT", codeName(t, err), "a stale revision")
	f, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(first), 0, f.Revision, documents.ReturnableNotApplicable)
	require.NoError(t, err)
	assert.Equal(t, documents.ReturnableNotApplicable, f.ReturnableStatus())
	f, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(first), 0, f.Revision, documents.ReturnableOutstanding)
	require.NoError(t, err, "a mark is withdrawn")
	assert.Equal(t, documents.ReturnableOutstanding, f.ReturnableStatus())
	assert.Nil(t, f.ReturnableMark)

	// A purged version, a duplicate and a partner's, vendor's or Package's file is no addendum to acknowledge.
	for _, change := range []string{
		`deleted_at = now(), deleted_reason = 'person', purge_due_at = now(), purged_at = now(), name = NULL, folder_path = NULL`,
		`duplicate_of_id = '` + first.String() + `'`, `partner_id = gen_random_uuid()`, `package_id = gen_random_uuid(), vendor_id = gen_random_uuid()`,
	} {
		version := insertClientDocument(t, e.id.TenantID, tid, documents.RoleAddendum)
		tx, err := admin(t).Begin(context.Background())
		require.NoError(t, err)
		_, err = tx.Exec(context.Background(), `SET LOCAL session_replication_role = replica`)
		require.NoError(t, err)
		_, err = tx.Exec(context.Background(), `UPDATE document_version SET `+change+` WHERE id = $1`, version)
		require.NoError(t, err, change)
		require.NoError(t, tx.Commit(context.Background()))
		_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(version), 0, 0, documents.ReturnableSupplied)
		assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err), change)
	}
	for _, key := range []string{documents.AddendumKey(uuid.New()), documents.AddendumKey(gone), "addendum_acknowledged:not-a-version",
		documents.AddendumKey(insertClientDocument(t, e.id.TenantID, tid, "unknown")), documents.AddendumAcknowledged + ":"} {
		_, err = keys.Mark(e.ctx, e.id, tid, key, 0, 0, documents.ReturnableSupplied)
		assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err), key)
	}
	_, err = keys.Mark(e.ctx, e.id, other, documents.AddendumKey(second), 0, 0, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err), "an addendum of another Tender")
	_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(elsewhere), 0, 0, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err), "an addendum of another Tender")

	marks := 0
	for _, entry := range entryTypes(t, tid) {
		if entry == documents.EntryReturnableMark {
			marks++
		}
	}
	assert.Equal(t, 3, marks, "each change of the mark appends ReturnableMarked")
	var field, state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'field_key', payload ->> 'status' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'ReturnableMarked' ORDER BY seq LIMIT 1`, tid).Scan(&field, &state))
	assert.Equal(t, documents.AddendumKey(first), field)
	assert.Equal(t, "supplied", state)

	closeTender(t, tid)
	_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(uuid.New()), 0, 0, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err), "a closed Tender answers the closed state after the returnable lookup")
	_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(second), 0, revision[documents.AddendumKey(second)]+7, documents.ReturnableSupplied)
	assert.Equal(t, "KEY_FIELD_REVISION_CONFLICT", codeName(t, err), "and after the revision check, as an ordinary key does")
	_, err = keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(second), 0, revision[documents.AddendumKey(second)], documents.ReturnableSupplied)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestKeyChangeOfARiskBearingFieldAsksForARecompute(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"},
		"compliance":{"risk_rules":{"rule_version":"r1","factors":[{"key":"securities","field_keys":["bid_bond"],"weight":1}]}}}`))
	require.NoError(t, err)
	risk := &commRisk{}
	newKeys := func() *svcdoc.Keys {
		return svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
			pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog()).WithRisk(risk, nopLog{})
	}
	keys := newKeys()
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	change := func(field string, revision int, kind string) error {
		_, err := keys.Change(e.ctx, e.id, tid, field, svcdoc.KeyChange{VersionNo: 1, Revision: revision, Change: documents.FieldChange{Kind: kind}})
		return err
	}

	require.NoError(t, change("bid_bond", 0, documents.ChangeConfirm))
	assert.Empty(t, risk.calls, "a Tender that is not Assessing computes nothing")
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, tid)
	require.NoError(t, err)
	require.NoError(t, change("closing_date", 0, documents.ChangeConfirm))
	assert.Empty(t, risk.calls, "a field no risk factor names carries no risk")
	require.NoError(t, change("bid_bond", 1, documents.ChangeDispute))
	assert.Equal(t, []uuid.UUID{tid}, risk.calls, "a risk-bearing field of an Assessing Tender asks for a new Risk Profile version (§7.4.20 step 12)")

	risk.err = context.DeadlineExceeded
	require.NoError(t, change("bid_bond", 2, documents.ChangeConfirm), "a failed computation leaves the change in place for the reconciler")
	assert.Len(t, risk.calls, 2)
}

// documentsKTIDownProfile is a profile source whose pinned read fails.
type documentsKTIDownProfile struct{ fixedProfile }

func (documentsKTIDownProfile) Pinned(context.Context, uuid.UUID, string) (profile.Profile, error) {
	return profile.Profile{}, errcode.New(errcode.ProfileUnresolvable, "")
}

func TestKeyChangeOfARiskBearingFieldWhenTheProfileReadFails_Answers200AndComputesNothing(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	risk := &commRisk{}
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), documentsKTIDownProfile{}, openCrypto{}, pgevidence.NewLog()).WithRisk(risk, nopLog{})
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, tid)
	require.NoError(t, err)

	field, err := keys.Change(e.ctx, e.id, tid, "bid_bond", svcdoc.KeyChange{VersionNo: 1, Revision: 0, Change: documents.FieldChange{Kind: documents.ChangeConfirm}})

	require.NoError(t, err, "a confirmation reads no profile before the risk check, so the change is saved")
	assert.Equal(t, documents.Verified, field.Verification)
	assert.Empty(t, risk.calls, "the Tender is left to the risk reconciler (§7.4.20 step 12)")
}

func TestKeyInformationFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	c := f.ctrl
	tx := postgres.NewTransactor(pool)
	keys := svcdoc.NewKeys(
		faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(tx)),
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		faulty[portlc.KeyDates](f, "Dates", lifecyclemocks.NewMockKeyDates(c), portlc.KeyDates(svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()))),
		faulty[portdoc.KeyStore](f, "Keys", documentsmocks.NewMockKeyStore(c), portdoc.KeyStore(pgdoc.NewStore(pool))),
		faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), port.ProfileSource(fixedProfile{prof})),
		faulty[port.Encrypter](f, "Crypto", mocks.NewMockEncrypter(c), port.Encrypter(openCrypto{})),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()))
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	insertKey(t, e.id.TenantID, tid, 2, keyInfo("15 Jan 2027, noon"))
	insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
	one, two := 1, 2

	failed := failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{Compare: true})
		return err
	})
	for _, call := range []string{"Tenders.Load", "Keys.LatestKey", "Crypto.Decrypt", "Keys.KeyByNumber"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{VersionNo: &one})
		return err
	})
	assert.Contains(t, failed, "Keys.KeyByNumber")
	failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := keys.Versions(e.ctx, e.id, tid, nil, 10)
		return err
	})
	failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, _, err := keys.Returnables(e.ctx, e.id, tid)
		return err
	})

	note := "checked against the invitation letter"
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 2, Note: &note, Change: documents.FieldChange{
			Kind: documents.ChangeCorrect, Interpretation: map[string]any{"value": "2027-01-22T12:00:00Z"}}})
		return err
	})
	for _, call := range []string{"Tenders.Load", "Keys.LatestKey", "Crypto.Decrypt", "Profiles.Pinned", "Crypto.Encrypt", "Tx.RunInTx", "Tenders.Lock",
		"Keys.WriteKey", "Evidence.Append", "Dates.Correct"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := keys.Mark(e.ctx, e.id, tid, "bid_bond", two, 0, documents.ReturnableSupplied)
		return err
	})
	for _, call := range []string{"Tenders.RequireTenderBDOrAdmin", "Keys.WriteKey", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	addendum := insertClientDocument(t, e.id.TenantID, tid, documents.RoleAddendum)
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, _, err := keys.Returnables(e.ctx, e.id, tid)
		return err
	})
	assert.Contains(t, failed, "Keys.AddendumAcks")
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		_, err := keys.Mark(e.ctx, e.id, tid, documents.AddendumKey(addendum), 0, 1, documents.ReturnableSupplied)
		return err
	})
	for _, call := range []string{"Tenders.RequireTenderBDOrAdmin", "Tx.RunInTx", "Tenders.Lock", "Keys.AddendumAckForUpdate", "Keys.SetAddendumMark", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		apply, err := keys.Supply(e.ctx, e.id, tid, "insurance", "policy 12345")
		if err != nil {
			return err
		}
		return tx.RunInTx(e.ctx, apply)
	})
	assert.Contains(t, failed, "Keys.WriteKey")

	present := "bid_bond"
	gapPresent := authoring.Gap{ID: uuid.New(), Source: authoring.GapKeyInformationField, SubjectKey: &present}
	var got []uuid.UUID
	failed = failEveryDependency(t, f, e.id.TenantID, func(int) error {
		var err error
		got, err = keys.Present(e.ctx, e.id.TenantID, tid, []authoring.Gap{gapPresent})
		return err
	})
	assert.Contains(t, failed, "Keys.LatestKey")
	assert.Equal(t, []uuid.UUID{gapPresent.ID}, got, "a field the latest version supports is present")
	var info documents.KeyInformation
	v, err := pgdoc.NewStore(pool).LatestKey(asTenant(e.id.TenantID), e.id.TenantID, tid)
	require.NoError(t, err)
	plain, _ := openCrypto{}.Decrypt(e.ctx, e.id.TenantID, []port.Protected{{Ciphertext: v.Protected}})
	info, err = documents.ParseKeyInformation(plain[0])
	require.NoError(t, err)
	supplied, _ := info.Field("insurance")
	assert.Equal(t, documents.ProvenancePerson, supplied.Provenance, "the supplied value is provenanced to the person")
}

func TestKeySupplyRefusalsAndClashes(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	store := &clashingKeys{Store: pgdoc.NewStore(pool), t: t}
	tx := postgres.NewTransactor(pool)
	keys := svcdoc.NewKeys(tx, svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		store, fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	before := tenantRows(t, e.id.TenantID)

	_, err = keys.Supply(e.ctx, e.id, tid, "bid_bond", "3%")
	assert.Equal(t, "KEY_FIELD_MOVE_INVALID", codeName(t, err), "only a field with no supporting evidence takes a supplied value")
	_, err = keys.Supply(e.ctx, e.id, tid, "unknown", "3%")
	assert.Equal(t, "KEY_FIELD_NOT_FOUND", codeName(t, err))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a refused supply writes nothing")

	apply, err := keys.Supply(e.ctx, e.id, tid, "insurance", "policy 12345")
	require.NoError(t, err)
	store.clashes = 1
	err = tx.RunInTx(e.ctx, apply)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a version that changed since the read is not overwritten (§7.3.20 step 6)")
	assert.Equal(t, before["evidence_log"], tenantRows(t, e.id.TenantID)["evidence_log"], "and no entry is appended")

	ids, err := keys.Present(e.ctx, e.id.TenantID, tid, []authoring.Gap{{ID: uuid.New(), Source: authoring.GapSource("other")}})
	require.NoError(t, err)
	assert.Empty(t, ids, "a gap that is not about a key information field is left to its own routes")
}

// supersedingCrypto runs before once, just before the next field is sealed, which is between a change's read and its
// transaction.
type supersedingCrypto struct {
	openCrypto
	before func()
}

func (c *supersedingCrypto) Encrypt(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, plain []byte) (string, error) {
	if f := c.before; f != nil {
		c.before = nil
		f()
	}
	return c.openCrypto.Encrypt(ctx, tenant, table, row, plain)
}

func TestKeyChangeOnAVersionAnExtractionSupersededIsRefused(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	tx := postgres.NewTransactor(pool)
	crypto := &supersedingCrypto{}
	keys := svcdoc.NewKeys(tx, svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, crypto, pgevidence.NewLog())
	tid := e.tender(t)
	first := insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	finished := func(versionNo int) func() {
		return func() { insertKey(t, e.id.TenantID, tid, versionNo, keyInfo("16 January")) }
	}
	current := func(err error) {
		t.Helper()
		assert.Equal(t, "KEY_VERSION_SUPERSEDED", codeName(t, err), "the change does not land on an old version (§7.2.16)")
		ae, ok := errcode.As(err)
		require.True(t, ok)
		assert.NotNil(t, ae.Extensions["current_version_no"])
	}

	crypto.before = finished(2)
	_, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 1,
		Change: documents.FieldChange{Kind: documents.ChangeConfirm}})
	current(err)

	apply, err := keys.Supply(e.ctx, e.id, tid, "insurance", "policy 12345")
	require.NoError(t, err)
	finished(3)()
	current(tx.RunInTx(e.ctx, apply))

	var rv int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM kti_version WHERE id = $1`, first).Scan(&rv))
	assert.Equal(t, int64(1), rv, "nothing was written to the superseded version")
}

func TestKeyTermsReportSupportedFields(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{}, openCrypto{}, pgevidence.NewLog())
	tid := e.tender(t)
	bond, insurance := "bid_bond", "insurance"
	gaps := []authoring.Gap{
		{ID: uuid.New(), Source: authoring.GapKeyInformationField, SubjectKey: &bond},
		{ID: uuid.New(), Source: authoring.GapKeyInformationField, SubjectKey: &insurance},
		{ID: uuid.New(), Source: authoring.GapRequiredDocument, SubjectKey: &bond},
	}
	none, err := keys.Present(e.ctx, e.id.TenantID, tid, gaps)
	require.NoError(t, err)
	assert.Empty(t, none, "a Tender with no Key Tender Information supports no field")
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	present, err := keys.Present(e.ctx, e.id.TenantID, tid, gaps)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{gaps[0].ID}, present, "only a key-information gap whose field has an outcome (§7.3.20 step 11)")
}

// documentsKeyTender creates a Tender in the environment's tenant and gives it the first n Key Tender Information versions.
func documentsKeyTender(t *testing.T, e *docsHTTP, n int) uuid.UUID {
	t.Helper()
	tid := e.versionsEnv.tender(t)
	for v := 1; v <= n; v++ {
		insertKey(t, e.id.TenantID, tid, v, keyInfo("15 January"))
	}
	return tid
}

func documentsKeyVersionsPath(tid uuid.UUID, query string) string {
	return "/api/v1/tenders/" + tid.String() + "/key-information/versions" + query
}

func documentsVersionNumbers(t *testing.T, r *apiResponse) []int {
	t.Helper()
	items := r.Items(t)
	out := make([]int, len(items))
	for i, it := range items {
		out[i] = int(it["version_no"].(float64))
	}
	return out
}

func documentsDescending(from, to int) []int {
	var out []int
	for n := from; n >= to; n-- {
		out = append(out, n)
	}
	return out
}

func TestKeyVersionsRoute_PagesAndCursors(t *testing.T) {
	e := newDocsHTTP(t)
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	cases := []struct {
		name     string
		versions int
		query    string
		status   int
		code     string
		items    []int
		next     string
	}{
		{name: "a limit equal to the version count ends the list", versions: 3, query: "?limit=3", status: 200, items: []int{3, 2, 1}},
		{name: "a zero cursor reads the first page", versions: 3, query: "?cursor=" + enc("0"), status: 200, items: []int{3, 2, 1}},
		{name: "a Tender with no version lists none", versions: 0, status: 200, items: []int{}},
		{name: "a bad cursor wins over a bad limit", versions: 1, query: "?cursor=@@&limit=0", status: 400, code: "INVALID_CURSOR"},
		{name: "a cursor at the oldest version ends the list", versions: 3, query: "?cursor=" + enc("1"), status: 200, items: []int{}},
		{name: "an empty limit takes the default page size", versions: 51, query: "?limit=", status: 200, items: documentsDescending(51, 2), next: enc("2")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := documentsKeyTender(t, e, tc.versions)
			got := e.api.do(e.id, http.MethodGet, documentsKeyVersionsPath(tid, tc.query), nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				body := string(got.Body)
				assert.NotContains(t, body, "limit", "only the cursor is reported")
				assert.NotContains(t, body, "VALIDATION_FAILED")
				return
			}
			got.ok(t, tc.status)
			assert.Equal(t, tc.items, documentsVersionNumbers(t, got))
			assert.Equal(t, tc.next, got.Next(t))
			if tc.next == "" {
				got.lastPage(t)
			}
		})
	}
}

func TestKeyVersionsRoute_UnknownAndForeignTender(t *testing.T) {
	e := newDocsHTTP(t)
	foreign := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	created, _, err := e.tenders.Create(asTenant(foreign.TenantID), foreign, e.key(), lifecycle.NewTender{Title: "Foreign works"})
	require.NoError(t, err)
	insertKey(t, foreign.TenantID, created.ID, 1, keyInfo("15 January"))
	cases := []struct {
		name   string
		caller identity.Identity
		tender uuid.UUID
		status int
		code   string
	}{
		{name: "a Tender id that does not exist", caller: e.id, tender: uuid.New(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a Tender of another tenant", caller: e.id, tender: created.ID, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "the owning tenant reads its own versions", caller: foreign, tender: created.ID, status: 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(tc.caller, http.MethodGet, documentsKeyVersionsPath(tc.tender, ""), nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.NotContains(t, string(got.Body), "version_no", "no version is leaked")
				return
			}
			got.ok(t, tc.status)
			assert.Equal(t, []int{1}, documentsVersionNumbers(t, got))
		})
	}
}

// documentsKeyAccess serves the key-information routes over a Tender gate whose department catalogue and ACL answer as the test sets them.
type documentsKeyAccess struct {
	*docsHTTP
	keys   *httpAPI
	down   bool
	grants map[uuid.UUID]access.Level
}

// documentsFailingKeyVersions runs the version query on a context that is already cancelled, so the real query fails.
type documentsFailingKeyVersions struct{ portdoc.KeyStore }

func (f documentsFailingKeyVersions) KeyVersions(ctx context.Context, tenantID, tenderID uuid.UUID, before *int, limit int) ([]documents.KeyVersion, error) {
	gone, cancel := context.WithCancel(ctx)
	cancel()
	return f.KeyStore.KeyVersions(gone, tenantID, tenderID, before, limit)
}

func newDocumentsKeyAccess(t *testing.T, wrap func(portdoc.KeyStore) portdoc.KeyStore) *documentsKeyAccess {
	t.Helper()
	e := &documentsKeyAccess{docsHTTP: newDocsHTTP(t), grants: map[uuid.UUID]access.Level{}}
	ctrl := gomock.NewController(t)
	tenant := e.id.TenantID
	pool := tenantPool(t, postgres.RoleApp)
	tx, lc, store := postgres.NewTransactor(pool), pglc.NewStore(pool), pgdoc.NewStore(pool)
	sys := mocks.NewMockSystemDepartments(ctrl)
	sys.EXPECT().Resolve(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (access.SystemDepartments, error) {
		if e.down {
			return access.SystemDepartments{}, errcode.New(errcode.DepartmentsUnavailable, "")
		}
		return access.SystemDepartments{TenderBD: uuid.New()}, nil
	}).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, user uuid.UUID, _ bool) (access.Grant, error) {
			return access.Grant{Level: e.grants[user]}, nil
		}).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(sys, grants, lc), lc, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(tx, pgidem.NewStore()), openCrypto{})
	var keyStore portdoc.KeyStore = store
	if wrap != nil {
		keyStore = wrap(store)
	}
	keys := svcdoc.NewKeys(tx, svclc.NewGate(tenders), svclc.NewDates(lc, postgres.NewOutbox()), keyStore, fixedProfile{}, openCrypto{}, pgevidence.NewLog())
	e.keys = newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Keys: keys}))
	return e
}

func TestKeyVersionsRoute_StandingOfTheCaller(t *testing.T) {
	e := newDocumentsKeyAccess(t, nil)
	shared := uuid.New()
	member := func(depts ...uuid.UUID) identity.Identity {
		m := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{}}
		for _, d := range depts {
			m.Departments[d] = identity.LevelReviewer
		}
		return m
	}
	granted := member()
	e.grants[granted.UserID] = access.LevelView
	cases := []struct {
		name       string
		restricted bool
		shareWith  *uuid.UUID
		caller     identity.Identity
		down       bool
		status     int
		code       string
	}{
		{name: "a member with no department overlap and no open step", caller: member(uuid.New()), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a member of a department the Tender is shared with", shareWith: &shared, caller: member(shared), status: 200},
		{name: "a restricted Tender and a caller with no live grant", restricted: true, caller: member(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a restricted Tender and a caller holding a view grant", restricted: true, caller: granted, status: 200},
		{name: "a department catalogue that is down", caller: member(uuid.New()), down: true, status: 503, code: "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := documentsKeyTender(t, e.docsHTTP, 2)
			if tc.restricted {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
				require.NoError(t, err)
			}
			if tc.shareWith != nil {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, tid, *tc.shareWith)
				require.NoError(t, err)
			}
			e.down = tc.down
			t.Cleanup(func() { e.down = false })
			got := e.keys.do(tc.caller, http.MethodGet, documentsKeyVersionsPath(tid, ""), nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				return
			}
			got.ok(t, tc.status)
			assert.Equal(t, []int{2, 1}, documentsVersionNumbers(t, got))
		})
	}
}

func TestKeyVersionsRoute_VersionQueryFails(t *testing.T) {
	e := newDocumentsKeyAccess(t, func(s portdoc.KeyStore) portdoc.KeyStore { return documentsFailingKeyVersions{s} })
	tid := documentsKeyTender(t, e.docsHTTP, 1)
	e.keys.do(e.id, http.MethodGet, documentsKeyVersionsPath(tid, ""), nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
}

// documentsCountingKeys counts the numbered-version lookups the read makes. The reads run one at a time, so a plain counter is safe.
type documentsCountingKeys struct {
	portdoc.KeyStore
	byNumber *int
}

func (c documentsCountingKeys) KeyByNumber(ctx context.Context, tenantID, tenderID uuid.UUID, versionNo int) (documents.KeyVersion, error) {
	*c.byNumber++
	return c.KeyStore.KeyByNumber(ctx, tenantID, tenderID, versionNo)
}

// documentsFailingLatestKey runs the latest-version query on a context that is already cancelled, so the real query fails.
type documentsFailingLatestKey struct{ portdoc.KeyStore }

func (f documentsFailingLatestKey) LatestKey(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, error) {
	gone, cancel := context.WithCancel(ctx)
	cancel()
	return f.KeyStore.LatestKey(gone, tenantID, tenderID)
}

func documentsKeyRowsOf(t *testing.T, body map[string]any) (keys []string, closing string) {
	t.Helper()
	raw, ok := body["fields"].([]any)
	require.True(t, ok, "fields is a JSON array, never null")
	keys = []string{}
	for _, it := range raw {
		f := it.(map[string]any)
		keys = append(keys, f["field_key"].(string))
		if f["field_key"] == "closing_date" {
			closing = f["extracts"].([]any)[0].(map[string]any)["text"].(string)
		}
	}
	return keys, closing
}

func TestKeyInformationRoute_ReadsAndRefusesAVersion(t *testing.T) {
	var lookups int
	e := newDocumentsKeyAccess(t, func(s portdoc.KeyStore) portdoc.KeyStore {
		return documentsCountingKeys{KeyStore: s, byNumber: &lookups}
	})
	all := []string{"closing_date", "bid_bond", "site_visit", "insurance"}
	returnables := []string{"bid_bond", "site_visit", "insurance"}
	const older, newer = "15 January", "15 Jan 2027, noon"
	cases := []struct {
		name    string
		numbers []int
		query   string
		status  int
		code    string
		version float64
		latest  bool
		fields  []string
		closing string
		changed any
		lookups int
	}{
		{name: "no query reads the latest version", numbers: []int{1, 2}, status: 200, version: 2, latest: true, fields: all, closing: newer},
		{name: "a version number below the latest reads that version", numbers: []int{1, 2}, query: "?version_no=1", status: 200, version: 1,
			fields: all, closing: older, lookups: 1},
		{name: "the latest version number reads the latest without a second lookup", numbers: []int{1, 2}, query: "?version_no=2", status: 200, version: 2,
			latest: true, fields: all, closing: newer},
		{name: "the group filter leaves the comparison naming a changed key outside the group", numbers: []int{1, 2}, query: "?compare=true&group=returnables",
			status: 200, version: 2, latest: true, fields: returnables, changed: []any{"closing_date"}, lookups: 1},
		{name: "a group keeps only the fields of that group", numbers: []int{1, 2}, query: "?group=dates", status: 200, version: 2, latest: true,
			fields: []string{"closing_date"}, closing: newer},
		{name: "a repeated field_key keeps only the listed fields", numbers: []int{1, 2}, query: "?field_key=bid_bond&field_key=insurance", status: 200,
			version: 2, latest: true, fields: []string{"bid_bond", "insurance"}},
		{name: "an unknown group lists no field", numbers: []int{1, 2}, query: "?group=nowhere", status: 200, version: 2, latest: true, fields: []string{}},
		{name: "an unknown field_key lists no field", numbers: []int{1, 2}, query: "?field_key=nowhere", status: 200, version: 2, latest: true, fields: []string{}},
		{name: "a version number that does not exist", numbers: []int{1, 2}, query: "?version_no=9", status: 404, code: "KEY_INFORMATION_NOT_FOUND", lookups: 1},
		{name: "the int32 maximum names no version", numbers: []int{1, 2}, query: "?version_no=2147483647", status: 404,
			code: "KEY_INFORMATION_NOT_FOUND", lookups: 1},
		{name: "a version number one above the int32 maximum", numbers: []int{1, 2}, query: "?version_no=2147483648", status: 400, code: "VALIDATION_FAILED"},
		{name: "a version number that narrows to version one", numbers: []int{1, 2}, query: "?version_no=4294967297", status: 400, code: "VALIDATION_FAILED"},
		{name: "a Tender with no key version", status: 404, code: "KEY_INFORMATION_NOT_FOUND"},
		{name: "a comparison whose previous version row is missing", numbers: []int{2}, query: "?compare=true", status: 500, code: "INTERNAL_ERROR", lookups: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := e.versionsEnv.tender(t)
			for _, n := range tc.numbers {
				text := newer
				if n == 1 {
					text = older
				}
				insertKey(t, e.id.TenantID, tid, n, keyInfo(text))
			}
			lookups = 0
			got := e.keys.do(e.id, http.MethodGet, "/api/v1/tenders/"+tid.String()+"/key-information"+tc.query, nil)
			assert.Equal(t, tc.lookups, lookups, "numbered-version lookups")
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				return
			}
			body := got.ok(t, tc.status).JSON(t)
			assert.Equal(t, tc.version, body["version_no"])
			assert.Equal(t, tc.latest, body["is_latest"])
			keys, closing := documentsKeyRowsOf(t, body)
			assert.Equal(t, tc.fields, keys)
			assert.Equal(t, tc.closing, closing)
			if tc.changed == nil {
				assert.NotContains(t, body, "changed_field_keys")
			} else {
				assert.Equal(t, tc.changed, body["changed_field_keys"])
			}
		})
	}
}

func TestKeyInformationRoute_UnknownAndForeignTender(t *testing.T) {
	e := newDocsHTTP(t)
	foreign := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	created, _, err := e.tenders.Create(asTenant(foreign.TenantID), foreign, e.key(), lifecycle.NewTender{Title: "Foreign works"})
	require.NoError(t, err)
	insertKey(t, foreign.TenantID, created.ID, 1, keyInfo("15 January"))
	cases := []struct {
		name   string
		caller identity.Identity
		tender uuid.UUID
		status int
		code   string
	}{
		{name: "a Tender id that does not exist", caller: e.id, tender: uuid.New(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a Tender of another tenant", caller: e.id, tender: created.ID, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "the owning tenant reads its own version", caller: foreign, tender: created.ID, status: 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(tc.caller, http.MethodGet, "/api/v1/tenders/"+tc.tender.String()+"/key-information", nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.NotContains(t, string(got.Body), "version_no", "no version is leaked")
				return
			}
			assert.EqualValues(t, 1, got.ok(t, tc.status).JSON(t)["version_no"])
		})
	}
}

func TestKeyInformationRoute_StandingOfTheCaller(t *testing.T) {
	e := newDocumentsKeyAccess(t, nil)
	shared := uuid.New()
	member := func(depts ...uuid.UUID) identity.Identity {
		m := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{}}
		for _, d := range depts {
			m.Departments[d] = identity.LevelReviewer
		}
		return m
	}
	granted := member()
	e.grants[granted.UserID] = access.LevelView
	cases := []struct {
		name       string
		restricted bool
		shareWith  *uuid.UUID
		caller     identity.Identity
		status     int
		code       string
	}{
		{name: "a member with no department overlap and no open step", caller: member(uuid.New()), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a member of a department the Tender is shared with", shareWith: &shared, caller: member(shared), status: 200},
		{name: "a restricted Tender and a caller with no live grant", restricted: true, caller: member(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a restricted Tender and a caller holding a view grant", restricted: true, caller: granted, status: 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := documentsKeyTender(t, e.docsHTTP, 1)
			if tc.restricted {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
				require.NoError(t, err)
			}
			if tc.shareWith != nil {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, tid, *tc.shareWith)
				require.NoError(t, err)
			}
			got := e.keys.do(tc.caller, http.MethodGet, "/api/v1/tenders/"+tid.String()+"/key-information", nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.NotContains(t, string(got.Body), "evidence_grade", "no key information is leaked")
				return
			}
			assert.EqualValues(t, 1, got.ok(t, tc.status).JSON(t)["version_no"])
		})
	}
}

func TestKeyInformationRoute_PayloadOrQueryFails(t *testing.T) {
	cases := []struct {
		name string
		wrap func(portdoc.KeyStore) portdoc.KeyStore
		seed func(t *testing.T, tenant, tender uuid.UUID)
	}{
		{name: "a decrypted payload that is not key information JSON", seed: func(t *testing.T, tenant, tender uuid.UUID) {
			id := uuid.New()
			sealed, _ := openCrypto{}.Encrypt(context.Background(), tenant, documents.KeyTable, id, []byte("not key information"))
			_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, extraction_ref, profile_version, protected)
				VALUES ($1, $2, $3, 1, $4, '7', $5)`, id, tenant, tender, id.String(), sealed)
			require.NoError(t, err)
		}},
		{name: "a key-version query that fails", wrap: func(s portdoc.KeyStore) portdoc.KeyStore { return documentsFailingLatestKey{s} },
			seed: func(t *testing.T, tenant, tender uuid.UUID) { insertKey(t, tenant, tender, 1, keyInfo("15 January")) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocumentsKeyAccess(t, tc.wrap)
			tid := e.versionsEnv.tender(t)
			tc.seed(t, e.id.TenantID, tid)
			e.keys.do(e.id, http.MethodGet, "/api/v1/tenders/"+tid.String()+"/key-information", nil).
				refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
		})
	}
}

func documentsFieldPath(tid uuid.UUID, field string) string {
	return "/api/v1/tenders/" + tid.String() + "/key-information/fields/" + field
}

func documentsChange(version, revision int, change string, extra map[string]any) map[string]any {
	body := map[string]any{"kti_version_no": version, "field_revision": revision, "change": change}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// documentsKeyBlob is the stored protected blob and record version of the Tender's first key version.
func documentsKeyBlob(t *testing.T, tid uuid.UUID) (protected string, recordVersion int64) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT protected, record_version FROM kti_version WHERE tender_id = $1 AND version_no = 1`, tid).Scan(&protected, &recordVersion))
	return protected, recordVersion
}

func TestKeyChangeRoute_RefusesTenderTheCallerCannotEdit(t *testing.T) {
	e := newDocumentsKeyAccess(t, nil)
	member := func(depts ...uuid.UUID) identity.Identity {
		m := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{}}
		for _, d := range depts {
			m.Departments[d] = identity.LevelReviewer
		}
		return m
	}
	viewer, editor := member(), member()
	e.grants[viewer.UserID] = access.LevelView
	e.grants[editor.UserID] = access.LevelEdit
	foreign := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	other, _, err := e.tenders.Create(asTenant(foreign.TenantID), foreign, e.key(), lifecycle.NewTender{Title: "Foreign works"})
	require.NoError(t, err)
	insertKey(t, foreign.TenantID, other.ID, 1, keyInfo("15 January"))
	cases := []struct {
		name       string
		restricted bool
		caller     identity.Identity
		target     func(own uuid.UUID) uuid.UUID
		status     int
		code       string
	}{
		{name: "a Tender that does not exist", caller: e.id, target: func(uuid.UUID) uuid.UUID { return uuid.New() }, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a Tender of another tenant", caller: e.id, target: func(uuid.UUID) uuid.UUID { return other.ID }, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a member with no department overlap and no open step", caller: member(uuid.New()), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a restricted Tender and a caller with no live grant", restricted: true, caller: member(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a restricted Tender and a view grant", restricted: true, caller: viewer, status: 403, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "a restricted Tender and an edit grant", restricted: true, caller: editor, status: 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := documentsKeyTender(t, e.docsHTTP, 1)
			if tc.restricted {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
				require.NoError(t, err)
			}
			target := tid
			if tc.target != nil {
				target = tc.target(tid)
			}
			blob, version := documentsKeyBlob(t, tid)
			ownerBlob, ownerVersion := documentsKeyBlob(t, other.ID)
			path := documentsFieldPath(target, "bid_bond")
			got := e.keys.do(tc.caller, http.MethodPatch, path, documentsChange(1, 0, documents.ChangeConfirm, nil))
			if tc.code == "" {
				assert.Equal(t, documents.Verified, got.ok(t, tc.status).JSON(t)["verification"])
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.NotContains(t, string(got.Body), "verification", "no field is leaked")
			afterBlob, afterVersion := documentsKeyBlob(t, tid)
			assert.Equal(t, blob, afterBlob, "a refused change writes nothing")
			assert.Equal(t, version, afterVersion)
			afterOwner, afterOwnerVersion := documentsKeyBlob(t, other.ID)
			assert.Equal(t, ownerBlob, afterOwner)
			assert.Equal(t, ownerVersion, afterOwnerVersion)
		})
	}
}

func TestKeyFieldRoute_MovesNotesDatesAndRefusals(t *testing.T) {
	e := newDocsHTTP(t)
	tid := documentsKeyTender(t, e, 1)
	change := func(tender uuid.UUID, field string, body map[string]any) *apiResponse {
		return e.api.do(e.id, http.MethodPatch, documentsFieldPath(tender, field), body)
	}
	mark := func(field string, version, revision int) *apiResponse {
		return e.api.do(e.id, http.MethodPut, documentsMarkPath(tid, field),
			map[string]any{"kti_version_no": version, "field_revision": revision, "status": documents.ReturnableSupplied})
	}
	with := func(v map[string]any) map[string]any { return map[string]any{"interpretation": v} }

	without := e.versionsEnv.tender(t)
	change(without, "bid_bond", documentsChange(1, 0, documents.ChangeConfirm, nil)).refused(t, http.StatusNotFound, "KEY_INFORMATION_NOT_FOUND")

	for _, kind := range []string{documents.ChangeCorrect, documents.ChangeSupply} {
		for _, extra := range []map[string]any{nil, with(nil), with(map[string]any{})} {
			field := "bid_bond"
			if kind == documents.ChangeSupply {
				field = "insurance"
			}
			change(tid, field, documentsChange(1, 0, kind, extra)).refused(t, http.StatusUnprocessableEntity, "KEY_VALUE_INVALID")
		}
	}
	change(tid, "insurance", documentsChange(1, 0, documents.ChangeCorrect, with(map[string]any{"value": "x"}))).
		refused(t, http.StatusConflict, "KEY_FIELD_MOVE_INVALID")
	change(tid, "closing_date", documentsChange(1, 0, documents.ChangeChooseExtract, map[string]any{"extract_id": "c1", "interpretation": map[string]any{}})).
		refused(t, http.StatusUnprocessableEntity, "KEY_VALUE_INVALID")
	assert.Empty(t, entryTypes(t, tid)[1:], "no refusal writes an entry")

	got := change(tid, "bid_bond", documentsChange(1, 0, documents.ChangeDispute, nil)).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, documents.Disputed, got["verification"], "an unverified field is disputed")
	assert.NotContains(t, lifecycleEntries(t, tid.String(), documents.EntryKeyVerified)[0], "text_sha256", "no note, no text")
	got = change(tid, "bid_bond", documentsChange(1, 1, documents.ChangeCorrect,
		map[string]any{"interpretation": map[string]any{"value": "3%"}, "note": "read again"})).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, documents.Disputed, got["verification"], "a corrected disputed field stays disputed")
	assert.Equal(t, map[string]any{"value": "3%"}, got["interpretation"])
	assert.NotContains(t, got, "note")
	assert.NotEmpty(t, lifecycleEntries(t, tid.String(), documents.EntryKeyVerified)[1]["text_sha256"])
	var sealed string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM evidence_entry_text WHERE chain_key = $1`, tid).Scan(&sealed))
	assert.NotContains(t, sealed, "read again")
	got = change(tid, "bid_bond", documentsChange(1, 2, documents.ChangeChooseExtract, map[string]any{"extract_id": "b1", "interpretation": map[string]any{}})).
		ok(t, http.StatusOK).JSON(t)
	assert.Empty(t, got["interpretation"], "a field with no date takes an empty interpretation")
	change(tid, "bid_bond", documentsChange(1, 3, documents.ChangeCorrect, with(map[string]any{"value": "4%"}))).ok(t, http.StatusOK)
	got = change(tid, "bid_bond", documentsChange(1, 4, documents.ChangeConfirm, nil)).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, documents.Verified, got["verification"])
	change(tid, "bid_bond", documentsChange(1, 5, documents.ChangeCorrect, with(map[string]any{"value": "5%"}))).
		refused(t, http.StatusConflict, "KEY_FIELD_MOVE_INVALID")

	stale := mark("bid_bond", 1, 0)
	stale.refused(t, http.StatusConflict, "KEY_FIELD_REVISION_CONFLICT")
	assert.EqualValues(t, 5, stale.JSON(t)["current_field_revision"])
	for _, version := range []int{2, 7} {
		r := mark("bid_bond", version, 5)
		r.refused(t, http.StatusConflict, "KEY_VERSION_SUPERSEDED")
		assert.EqualValues(t, 1, r.JSON(t)["current_version_no"])
	}

	// The first correction of a date has no previous date to name; the next one names it.
	for i, day := range []string{"2031-03-01T12:00:00Z", "2031-04-01T12:00:00Z"} {
		change(tid, "closing_date", documentsChange(1, i, documents.ChangeCorrect, with(map[string]any{"value": day}))).ok(t, http.StatusOK)
	}
	moves := lifecycleEvents(t, tid.String(), "TenderDeadlineMoved")
	require.Len(t, moves, 2)
	assert.NotContains(t, moves[0], "previous_at")
	assert.Equal(t, moves[0]["new_at"], moves[1]["previous_at"])

	// The submission envelopes field is not one of the Tender's dates.
	envelopes := documentsKeyTender(t, e, 1)
	api := documentsKeysRoute(t, e.versionsEnv, `{"version":"7","fact_keys":{"submission_envelopes":"closing_date"}}`, openCrypto{})
	api.do(e.id, http.MethodPatch, documentsFieldPath(envelopes, "closing_date"),
		documentsChange(1, 0, documents.ChangeCorrect, with(map[string]any{"value": "2031-03-01T12:00:00Z"}))).ok(t, http.StatusOK)
	assert.Empty(t, lifecycleEvents(t, envelopes.String(), "TenderDeadlineMoved"))

	closeTender(t, tid)
	change(tid, "bid_bond", documentsChange(1, 5, documents.ChangeDispute, nil)).refused(t, http.StatusConflict, "TENDER_CLOSED")
}

func TestKeyMarkRoute_RestrictedTender_NeedsAnEditGrant(t *testing.T) {
	e := newDocumentsKeyAccess(t, nil)
	tid := documentsKeyTender(t, e.docsHTTP, 1)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)
	viewer := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	stranger := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	e.grants[viewer.UserID] = access.LevelView
	blob, version := documentsKeyBlob(t, tid)
	body := map[string]any{"kti_version_no": 1, "field_revision": 0, "status": documents.ReturnableSupplied}

	e.keys.do(viewer, http.MethodPut, documentsMarkPath(tid, "bid_bond"), body).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
	e.keys.do(stranger, http.MethodPut, documentsMarkPath(tid, "bid_bond"), body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	after, afterVersion := documentsKeyBlob(t, tid)
	assert.Equal(t, blob, after)
	assert.Equal(t, version, afterVersion)
}

// documentsKeysRoute serves the key-information routes over the environment's real stores with the profile and crypto given.
func documentsKeysRoute(t *testing.T, e *versionsEnv, profileJSON string, crypto port.Encrypter) *httpAPI {
	t.Helper()
	prof, err := profile.Parse([]byte(profileJSON))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, crypto, pgevidence.NewLog())
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Keys: keys}))
}

func TestKeyChangeRoute_DeadlineMovedNamesItsRecipients(t *testing.T) {
	correct := func(t *testing.T, acl func(actor uuid.UUID) *fakeACL, restrict bool) (uuid.UUID, uuid.UUID) {
		t.Helper()
		e := newVersionsEnv(t)
		e.tenders.WithGrantList(acl(e.id.UserID))
		api := documentsKeysRoute(t, e, `{"version":"7","fact_keys":{"submission_deadline":"closing_date","clarification_deadline":"clarification"}}`, openCrypto{})
		tid := e.tender(t)
		department := workingDepartment(t, e.id.TenantID, tid)
		info := keyInfo("15 January")
		info.Fields = append(info.Fields, documents.KeyField{Key: "clarification", Group: "dates", Outcome: documents.OutcomeFound,
			Provenance: documents.ProvenanceDocument, Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "d1", Text: "next March"}},
			Interpretation: map[string]any{"value": "2027-02-01T09:00:00Z"}})
		insertKey(t, e.id.TenantID, tid, 1, info)
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2 WHERE id = $1`, tid, restrict)
		require.NoError(t, err)
		api.do(e.id, http.MethodPatch, documentsFieldPath(tid, "clarification"), documentsChange(1, 0, documents.ChangeCorrect,
			map[string]any{"interpretation": map[string]any{"value": "2027-03-01T09:00:00Z"}})).ok(t, http.StatusOK)
		return tid, department
	}
	t.Run("an ordinary Tender names its working departments", func(t *testing.T) {
		tid, department := correct(t, func(uuid.UUID) *fakeACL { return &fakeACL{} }, false)
		assert.Equal(t, []string{"department:" + department.String()}, recipientsOf(t, tid, "TenderDeadlineMoved"))
	})
	t.Run("a restricted Tender names its grant holders but not the person who corrected", func(t *testing.T) {
		holder := uuid.New()
		tid, _ := correct(t, func(actor uuid.UUID) *fakeACL {
			return &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
				holder: {UserID: holder, Level: access.LevelView},
				actor:  {UserID: actor, Level: access.LevelEdit},
			}}
		}, true)
		assert.Equal(t, []string{"user:" + holder.String()}, recipientsOf(t, tid, "TenderDeadlineMoved"))
	})
	t.Run("a grant list that cannot be read names no one, and the correction commits", func(t *testing.T) {
		tid, _ := correct(t, func(uuid.UUID) *fakeACL { return &fakeACL{listErr: errors.New("tender ACL service down")} }, true)
		assert.Equal(t, []string{}, recipientsOf(t, tid, "TenderDeadlineMoved"))
	})
}

func TestKeyChangeRoute_CorrectingASecondaryDeadlineEnqueuesOnlyDeadlineMoved(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		field  string
		column string
	}{
		{name: "the clarification deadline", kind: "clarification_deadline", field: "clarification", column: "clarification_deadline"},
		{name: "the offer validity", kind: "offer_validity", field: "validity", column: "offer_valid_until"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			api := documentsKeysRoute(t, e, `{"version":"7","fact_keys":{"submission_deadline":"closing_date","`+tc.kind+`":"`+tc.field+`"}}`, openCrypto{})
			tid := e.tender(t)
			stage := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
			info := keyInfo("15 January")
			info.Fields = append(info.Fields, documents.KeyField{Key: tc.field, Group: "dates", Outcome: documents.OutcomeFound,
				Provenance: documents.ProvenanceDocument, Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "d1", Text: "next March"}},
				Interpretation: map[string]any{"value": "2027-02-01T09:00:00Z"}})
			insertKey(t, e.id.TenantID, tid, 1, info)
			var stageBefore *time.Time
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT base_date FROM stage WHERE id = $1`, stage).Scan(&stageBefore))
			eventsBefore := outboxTypes(t, tid.String())

			moved := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
			api.do(e.id, http.MethodPatch, documentsFieldPath(tid, tc.field), documentsChange(1, 0, documents.ChangeCorrect,
				map[string]any{"interpretation": map[string]any{"value": moved.Format(time.RFC3339)}})).ok(t, http.StatusOK)

			assert.Equal(t, []string{"TenderDeadlineMoved"}, outboxTypes(t, tid.String())[len(eventsBefore):], "no TenderDetailsChanged for this kind")
			var stored, submission, stageAfter *time.Time
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT `+tc.column+`, submission_deadline FROM tender WHERE id = $1`, tid).Scan(&stored, &submission))
			require.NotNil(t, stored)
			assert.True(t, moved.Equal(*stored), "the Tender column holds the corrected date")
			assert.Nil(t, submission, "the submission deadline is not touched")
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT base_date FROM stage WHERE id = $1`, stage).Scan(&stageAfter))
			assert.Equal(t, stageBefore, stageAfter, "a live Stage keeps its base date")
		})
	}
}

// documentsCountingCrypto counts the key-service calls of the request it serves. A request runs on one goroutine, so plain counters are safe.
type documentsCountingCrypto struct {
	openCrypto
	encrypts, decrypts *int
}

func (c documentsCountingCrypto) Encrypt(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, plain []byte) (string, error) {
	*c.encrypts++
	return c.openCrypto.Encrypt(ctx, tenant, table, row, plain)
}

func (c documentsCountingCrypto) Decrypt(ctx context.Context, tenant uuid.UUID, items []port.Protected) ([][]byte, error) {
	*c.decrypts++
	return c.openCrypto.Decrypt(ctx, tenant, items)
}

func TestKeyChangeRoute_RefusedMoveStopsBeforeEncryption(t *testing.T) {
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{name: "a confirm of a verified field", body: documentsChange(1, 0, documents.ChangeConfirm, nil), status: 409, code: "KEY_FIELD_MOVE_INVALID"},
		{name: "a choice of an extract the field does not hold", body: documentsChange(1, 0, documents.ChangeChooseExtract, map[string]any{"extract_id": "nope"}),
			status: 422, code: "KEY_EXTRACT_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			var encrypts, decrypts int
			api := documentsKeysRoute(t, e, `{"version":"7"}`, documentsCountingCrypto{encrypts: &encrypts, decrypts: &decrypts})
			tid := e.tender(t)
			info := keyInfo("15 January")
			info.Fields[1].Verification = documents.Verified
			insertKey(t, e.id.TenantID, tid, 1, info)
			blob, version := documentsKeyBlob(t, tid)
			entries := entryTypes(t, tid)

			api.do(e.id, http.MethodPatch, documentsFieldPath(tid, "bid_bond"), tc.body).refused(t, tc.status, tc.code)

			assert.Equal(t, 1, decrypts, "the stored version is read")
			assert.Zero(t, encrypts, "nothing is encrypted for a refused move")
			afterBlob, afterVersion := documentsKeyBlob(t, tid)
			assert.Equal(t, blob, afterBlob)
			assert.Equal(t, version, afterVersion)
			assert.Equal(t, entries, entryTypes(t, tid), "no evidence entry is appended")
		})
	}
}

func TestKeyChangeRoute_StoredKeyInformationThatIsNotJSONAnswers500(t *testing.T) {
	e := newVersionsEnv(t)
	api := documentsKeysRoute(t, e, `{"version":"7"}`, openCrypto{})
	tid := e.tender(t)
	id := uuid.New()
	sealed, _ := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, documents.KeyTable, id, []byte("not key information"))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, extraction_ref, profile_version, protected)
		VALUES ($1, $2, $3, 1, $4, '7', $5)`, id, e.id.TenantID, tid, id.String(), sealed)
	require.NoError(t, err)

	api.do(e.id, http.MethodPatch, documentsFieldPath(tid, "bid_bond"), documentsChange(1, 0, documents.ChangeConfirm, nil)).
		refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	blob, _ := documentsKeyBlob(t, tid)
	assert.Equal(t, sealed, blob, "the stored blob is left as it was")
}

func documentsReturnablesRoute(t *testing.T, e *versionsEnv, tenders portlc.TenderAccess) *httpAPI {
	t.Helper()
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), tenders, svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Keys: keys}))
}

func documentsReturnableStatuses(t *testing.T, body map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, it := range body["items"].([]any) {
		item := it.(map[string]any)
		out[item["field_key"].(string)] = item["status"].(string)
	}
	return out
}

func documentsKeysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestReturnablesRoute_MixOfStatusesAndAddenda_CountsOnlyOutstanding(t *testing.T) {
	e := newDocsHTTP(t)
	supplied := documents.ReturnableSupplied
	returnable := func(key, outcome string, mark *string) documents.KeyField {
		return documents.KeyField{Key: key, Group: documents.ReturnablesGroup, Outcome: outcome, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}, ReturnableMark: mark}
	}
	insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{EvidenceGrade: "B", Fields: []documents.KeyField{
		returnable("bid_bond", documents.OutcomeFound, nil),
		returnable("performance_bond", documents.OutcomeFound, &supplied),
		returnable("site_visit", documents.OutcomeNotApplicable, nil),
		returnable("insurance", documents.OutcomeNoSupport, nil),
	}})
	open := insertClientDocument(t, e.id.TenantID, e.tender, documents.RoleAddendum)
	answered := insertClientDocument(t, e.id.TenantID, e.tender, documents.RoleAddendum)

	listed := e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).ok(t, http.StatusOK).JSON(t)
	var revision float64
	for _, it := range listed["items"].([]any) {
		if item := it.(map[string]any); item["field_key"] == documents.AddendumKey(answered) {
			revision = item["field_revision"].(float64)
		}
	}
	e.api.do(e.id, http.MethodPut, e.path("returnables", documents.AddendumKey(answered), "mark"),
		map[string]any{"field_revision": revision, "status": "supplied"}).ok(t, http.StatusOK)

	got := e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 1, got["kti_version_no"])
	assert.Equal(t, map[string]string{
		"bid_bond": "outstanding", "performance_bond": "supplied", "site_visit": "not_applicable",
		documents.AddendumKey(open): "outstanding", documents.AddendumKey(answered): "supplied",
	}, documentsReturnableStatuses(t, got), "a field with no support is no returnable, and each addendum is one")
	assert.EqualValues(t, 2, got["outstanding_count"], "only the bid bond and the open addendum are outstanding")
}

func TestReturnablesRoute_VersionWithoutReturnablesAndNoAddendum_AnswersEmptyList(t *testing.T) {
	e := newDocsHTTP(t)
	insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{EvidenceGrade: "B", Fields: []documents.KeyField{
		{Key: "closing_date", Group: "dates", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "c1", Text: "15 January"}}},
	}})

	got := e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).ok(t, http.StatusOK).JSON(t)

	assert.EqualValues(t, 1, got["kti_version_no"])
	assert.Equal(t, []any{}, got["items"], "an empty list, not null")
	assert.EqualValues(t, 0, got["outstanding_count"])
}

func TestReturnablesRoute_NoGrantOnARestrictedTender_Answers404(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, tid, e.id.UserID, false).Return(access.Grant{}, nil).Times(1)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tenders := svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{})
	api := documentsReturnablesRoute(t, e, svclc.NewGate(tenders))

	got := api.do(e.id, http.MethodGet, "/api/v1/tenders/"+tid.String()+"/returnables", nil)

	got.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(got.Body), "bid_bond", "the refusal reveals nothing of the version")
}

func TestReturnablesRoute_StoredKeyInformationThatIsNotJSON_Answers500(t *testing.T) {
	e := newDocsHTTP(t)
	id := uuid.New()
	sealed, _ := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, documents.KeyTable, id, []byte("not key information"))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, extraction_ref, profile_version, protected)
		VALUES ($1, $2, $3, 1, $4, '7', $5)`, id, e.id.TenantID, e.tender, id.String(), sealed)
	require.NoError(t, err)

	e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestReturnablesRoute_VersionNoAndCompareQuery_AreIgnored(t *testing.T) {
	e := newDocsHTTP(t)
	insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{EvidenceGrade: "B", Fields: []documents.KeyField{
		{Key: "old_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}},
	}})
	insertKey(t, e.id.TenantID, e.tender, 2, keyInfo("15 Jan 2027, noon"))
	cases := []struct {
		name  string
		query string
	}{
		{name: "the first version asked for", query: "?version_no=1"},
		{name: "a comparison asked for", query: "?compare=true"},
		{name: "both together", query: "?version_no=1&compare=true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(e.id, http.MethodGet, e.path("returnables")+tc.query, nil).ok(t, http.StatusOK).JSON(t)

			assert.EqualValues(t, 2, got["kti_version_no"], "the latest version is read")
			assert.Equal(t, map[string]string{"bid_bond": "outstanding", "site_visit": "not_applicable"}, documentsReturnableStatuses(t, got))
			assert.ElementsMatch(t, []string{"kti_version_no", "items", "outstanding_count"}, documentsKeysOf(got), "no comparison answer is added")
		})
	}
}

func documentsMarkPath(tid uuid.UUID, field string) string {
	return "/api/v1/tenders/" + tid.String() + "/returnables/" + field + "/mark"
}

func TestKeyMarkRoute_FieldNeverChangedStatesRevisionZero_Answers200(t *testing.T) {
	e := newDocsHTTP(t)
	tid := documentsKeyTender(t, e, 1)

	got := e.api.do(e.id, http.MethodPut, documentsMarkPath(tid, "bid_bond"),
		map[string]any{"kti_version_no": 1, "field_revision": 0, "status": documents.ReturnableSupplied}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "bid_bond", got["field_key"])
	assert.Equal(t, documents.ReturnableSupplied, got["status"])
	assert.EqualValues(t, 1, got["field_revision"], "the mark raises the revision from zero")
}

func TestKeyMarkRoute_CallerIsNeitherAdminNorTenderBD_Answers403(t *testing.T) {
	e := newDocumentsKeyAccess(t, nil)
	cases := []struct {
		name   string
		caller identity.Identity
	}{
		{name: "a member with no department", caller: identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}},
		{name: "a member of an unrelated department", caller: identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(),
			Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelReviewer}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := documentsKeyTender(t, e.docsHTTP, 1)
			blob, version := documentsKeyBlob(t, tid)
			entries := entryTypes(t, tid)

			got := e.keys.do(tc.caller, http.MethodPut, documentsMarkPath(tid, "bid_bond"),
				map[string]any{"kti_version_no": 1, "field_revision": 0, "status": documents.ReturnableSupplied})

			got.refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
			afterBlob, afterVersion := documentsKeyBlob(t, tid)
			assert.Equal(t, blob, afterBlob, "a refused mark writes nothing")
			assert.Equal(t, version, afterVersion)
			assert.Equal(t, entries, entryTypes(t, tid), "no evidence entry is appended")
		})
	}
}

func TestKeyMarkRoute_KeyInformationMissingOrUnreadable_Refuses(t *testing.T) {
	e := newDocsHTTP(t)
	cases := []struct {
		name   string
		field  string
		seed   func(t *testing.T, tid uuid.UUID)
		status int
		code   string
	}{
		{name: "a Tender with no version and an ordinary key", field: "bid_bond", status: http.StatusNotFound, code: "KEY_INFORMATION_NOT_FOUND",
			seed: func(*testing.T, uuid.UUID) {}},
		{name: "a field the latest version does not hold", field: "no_such_field", status: http.StatusNotFound, code: "RETURNABLE_NOT_FOUND",
			seed: func(t *testing.T, tid uuid.UUID) { insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January")) }},
		{name: "decrypted text that is not Key Information", field: "bid_bond", status: http.StatusInternalServerError, code: "INTERNAL_ERROR",
			seed: func(t *testing.T, tid uuid.UUID) {
				id := uuid.New()
				sealed, _ := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, documents.KeyTable, id, []byte("not key information"))
				_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, extraction_ref, profile_version, protected)
					VALUES ($1, $2, $3, 1, $4, '7', $5)`, id, e.id.TenantID, tid, id.String(), sealed)
				require.NoError(t, err)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := e.versionsEnv.tender(t)
			tc.seed(t, tid)
			entries := entryTypes(t, tid)

			e.api.do(e.id, http.MethodPut, documentsMarkPath(tid, tc.field),
				map[string]any{"kti_version_no": 1, "field_revision": 0, "status": documents.ReturnableSupplied}).refused(t, tc.status, tc.code)

			assert.Equal(t, entries, entryTypes(t, tid), "no evidence entry is appended")
		})
	}
}

func TestKeyMarkRoute_TwoMarksOfOneAddendumAtTheSameRevision_OneWinsOneConflicts(t *testing.T) {
	e := newDocsHTTP(t)
	addendum := insertClientDocument(t, e.id.TenantID, e.tender, documents.RoleAddendum)
	listed := e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, listed, 1)
	body, err := json.Marshal(map[string]any{"field_revision": listed[0]["field_revision"], "status": documents.ReturnableSupplied})
	require.NoError(t, err)

	const callers = 2
	start := make(chan struct{})
	answers := make(chan *apiResponse, callers)
	for range callers {
		go func() {
			<-start
			answers <- e.api.do(e.id, http.MethodPut, e.path("returnables", documents.AddendumKey(addendum), "mark"), body)
		}()
	}
	close(start)
	var won, lost []*apiResponse
	for range callers {
		select {
		case r := <-answers:
			if r.Status == http.StatusOK {
				won = append(won, r)
			} else {
				lost = append(lost, r)
			}
		case <-time.After(time.Minute):
			require.Fail(t, "a mark did not answer")
		}
	}

	require.Len(t, won, 1, "exactly one mark is accepted")
	require.Len(t, lost, 1)
	lost[0].refused(t, http.StatusConflict, "KEY_FIELD_REVISION_CONFLICT")
	assert.Contains(t, string(lost[0].Body), "current_field_revision")
	marks := 0
	for _, entry := range entryTypes(t, e.tender) {
		if entry == documents.EntryReturnableMark {
			marks++
		}
	}
	assert.Equal(t, 1, marks, "only the accepted mark appends evidence")
}
