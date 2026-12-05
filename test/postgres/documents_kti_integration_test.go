//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
