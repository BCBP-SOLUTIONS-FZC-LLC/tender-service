//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// saKeys wraps one fixed data key, so the export opens only for the row it was wrapped for.
type saKeys struct{}

var saDataKey = bytes.Repeat([]byte{5}, 32)

func (saKeys) DataKey(_ context.Context, _ uuid.UUID, table string, row uuid.UUID) ([]byte, string, int, error) {
	return saDataKey, "wrapped/" + table + "/" + row.String(), 1, nil
}

func (saKeys) UnwrapDataKey(_ context.Context, _ uuid.UUID, table string, row uuid.UUID, wrapped string) ([]byte, error) {
	if wrapped != "wrapped/"+table+"/"+row.String() {
		return nil, context.DeadlineExceeded
	}
	return saDataKey, nil
}

func (saKeys) WrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, int, error) {
	return "", 0, nil
}

// saGrants gives the requester a view grant on the Tenders it names and none on the others.
type saGrants struct{ allowed map[uuid.UUID]bool }

func (saGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{}, nil
}

func (g saGrants) BatchCheck(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	out := make([]access.Grant, len(pairs))
	for i, p := range pairs {
		if g.allowed[p.TenderID] {
			out[i] = access.Grant{Level: access.LevelView}
		}
	}
	return out, nil
}

func TestSubjectAccessJobBuildsServesAndExpiresTheExport(t *testing.T) {
	ctx := context.Background()
	e := newErEnv(t, nil)
	prv := newPrvEnv(t)
	prv.id.TenantID, prv.ctx = e.tenant, asTenant(e.tenant)
	subject := uuid.New()
	restricted := uuid.New()
	_, err := e.db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Secret', now())`, restricted, e.tenant)
	require.NoError(t, err)
	_, err = e.db.Exec(ctx, `UPDATE tender SET restricted = true WHERE id = $1`, restricted)
	require.NoError(t, err)

	// The person authored a text on an open Tender and on a restricted one, and uploaded a version to each.
	e.insertPostBid(t, subject, "my open question")
	secret := uuid.New()
	_, err = e.db.Exec(ctx, `INSERT INTO post_bid_item (id, tenant_id, tender_id, kind, recorded_by_subject_id, recorded_at, protected) VALUES ($1, $2, $3, 'query', $4, now(), $5)`,
		secret, e.tenant, restricted, subject, erSeal("my secret question"))
	require.NoError(t, err)
	_, err = e.db.Exec(ctx, `INSERT INTO drafting_preference (id, tenant_id, user_id, capability, automation) VALUES ($1, $2, $3, 'summarise', true)`, uuid.New(), e.tenant, subject)
	require.NoError(t, err)
	// An entry the person acted in, so the export lists it by actor.
	own := identity.Identity{TenantID: e.tenant, UserID: subject, Roles: []string{identity.RoleTenantAdmin}}
	_, _, err = prv.svc.RequestSubjectAccess(prv.ctx, own, prv.key(), lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SELF"})
	require.NoError(t, err)
	// A request filed for the person by a Tenant Admin who holds no grant on the restricted Tender.
	filed, _, err := prv.svc.RequestSubjectAccess(prv.ctx, prv.id, prv.key(), lifecycle.SubjectAccessInput{UserID: subject, Reference: "SAR-9"})
	require.NoError(t, err)

	objects := &memObjects{objects: map[string][]byte{}, uploads: map[string]map[int32][]byte{}}
	removal := &purgeObjects{}
	pool := tenantPool(t, postgres.RoleLoop)
	tx, store, crypto := postgres.NewTransactor(pool), pglc.NewStore(pool), e.crypto
	job := svclc.NewSubjectAccess(svclc.SubjectAccessDeps{
		Tx: tx, Store: store, Grants: saGrants{allowed: map[uuid.UUID]bool{}}, Crypto: crypto, Keys: saKeys{}, Objects: objects, Removal: removal,
		Evidence: pgevidence.NewLog(), Log: nopLog{}, Requests: 10, Days: 30,
	})

	_, err = job.RunOnce(ctx)

	require.NoError(t, err)
	var state, key string
	var expires, completed, dbNow = new(string), new(string), new(string)
	require.NoError(t, e.db.QueryRow(ctx, `SELECT state::text, export_object_key, export_expires_at::text, completed_at::text, now()::text FROM privacy_request WHERE id = $1`, filed.ID).
		Scan(&state, &key, expires, completed, dbNow))
	assert.Equal(t, "completed", state)
	assert.Equal(t, lifecycle.ExportObjectKeyOf(e.tenant, filed.ID), key)
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM privacy_request WHERE id = $1 AND export_expires_at = completed_at + interval '30 days'`, filed.ID),
		"the expiry is the configured days after the database's completion time")
	assert.Equal(t, 2, e.count(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'SubjectAccessCompleted'`, e.tenant),
		"each of the tenant's two requests completes in the tenant chain")
	assert.NotContains(t, string(objects.objects[key]), "my open question", "the export is stored encrypted")

	exports := svclc.NewSubjectExports(svclc.SubjectExportDeps{Tx: tx, Store: store, Keys: saKeys{}, Objects: objects})
	body, err := exports.Download(ctx, prv.id, filed.ID)
	require.NoError(t, err)
	var doc struct {
		SubjectID uuid.UUID `json:"subject_id"`
		Entries   []struct {
			EntryType string `json:"entry_type"`
		} `json:"evidence_entries"`
		Texts []struct {
			Kind string          `json:"kind"`
			Text json.RawMessage `json:"text"`
		} `json:"texts"`
		Preferences []struct {
			Capability string `json:"capability"`
		} `json:"drafting_preferences"`
		Withheld []struct {
			TenderID uuid.UUID `json:"tender_id"`
			Kind     string    `json:"kind"`
			Count    int       `json:"count"`
			Withheld bool      `json:"withheld"`
		} `json:"withheld"`
	}
	require.NoError(t, json.Unmarshal(body, &doc))
	assert.Equal(t, subject, doc.SubjectID)
	require.Len(t, doc.Texts, 1, "the text of the restricted Tender is withheld from a requester without a grant")
	assert.JSONEq(t, `"my open question"`, string(doc.Texts[0].Text))
	require.Len(t, doc.Withheld, 1)
	assert.Equal(t, restricted, doc.Withheld[0].TenderID)
	assert.Equal(t, 1, doc.Withheld[0].Count)
	assert.True(t, doc.Withheld[0].Withheld)
	require.Len(t, doc.Preferences, 1)
	require.Len(t, doc.Entries, 1, "the entry the person acted in")
	assert.Equal(t, "SubjectAccessRequested", doc.Entries[0].EntryType)

	// The expiry sweep removes the object and marks the request expired.
	_, err = e.db.Exec(ctx, `UPDATE privacy_request SET export_expires_at = completed_at WHERE id = $1`, filed.ID)
	require.NoError(t, err)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	state, _ = "", ""
	require.NoError(t, e.db.QueryRow(ctx, `SELECT state::text FROM privacy_request WHERE id = $1`, filed.ID).Scan(&state))
	assert.Equal(t, "expired", state)
	assert.True(t, removal.has(key), "the export object is deleted")
	_, err = exports.Download(ctx, prv.id, filed.ID)
	require.Error(t, err, "an expired export is no longer served")
}
