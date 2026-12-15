//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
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
	e.insertClarification(t, &subject, `{"question":"my register question"}`)
	secretRegister := uuid.New()
	_, err = e.db.Exec(ctx, `INSERT INTO clarification_item (id, tenant_id, tender_id, raised_by_department_id, round, protected, authored_by_subject_id)
		VALUES ($1, $2, $3, $4, 1, $5, $6)`, secretRegister, e.tenant, restricted, uuid.New(), erSeal(`{"question":"secret register question"}`), subject)
	require.NoError(t, err)
	e.insertClarification(t, nil, `{"question":"no author"}`)
	_, err = e.db.Exec(ctx, `INSERT INTO drafting_preference (id, tenant_id, user_id, capability, automation) VALUES ($1, $2, $3, 'summarise', true)`, uuid.New(), e.tenant, subject)
	require.NoError(t, err)
	// An entry the person acted in, so the export lists it by actor.
	own := identity.Identity{TenantID: e.tenant, UserID: subject, Roles: []string{identity.RoleTenantAdmin}}
	_, _, err = prv.svc.RequestSubjectAccess(prv.ctx, own, prv.key(), lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SELF"})
	require.NoError(t, err)
	// A request filed for the person by a Tenant Admin who holds no grant on the restricted Tender.
	filed, _, err := prv.svc.RequestSubjectAccess(prv.ctx, prv.id, prv.key(), lifecycle.SubjectAccessInput{UserID: subject, Reference: "SAR-9"})
	require.NoError(t, err)

	// Entries the person acted in, in the partition of the database's current month and in the next one. The export clock is
	// set from the database's own time, so the walk covers both months.
	var dbMonth, dbNowT time.Time
	require.NoError(t, e.db.QueryRow(ctx, `SELECT date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC', now()`).Scan(&dbMonth, &dbNowT))
	dbMonth = dbMonth.UTC()
	early, late := dbMonth.AddDate(0, 0, 1), dbMonth.AddDate(0, 1, 1)
	for _, at := range []time.Time{late, early} {
		require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(asTenant(e.tenant), func(ctx context.Context) error {
			_, err := pgevidence.NewLog().Append(ctx, evidence.Draft{
				ID: uuid.Must(uuid.NewV7()), TenantID: e.tenant, ChainKey: e.tenant, OccurredAt: at, EntryType: "GapMoved",
				Actor:   evidence.Actor{Kind: evidence.ActorPerson, SubjectID: subject},
				Payload: map[string]any{"gap_id": uuid.New(), "from_state": "open", "to_state": "answered", "actor_id": subject},
			})
			return err
		}))
	}

	objects := &memObjects{objects: map[string][]byte{}, uploads: map[string]map[int32][]byte{}}
	removal := &purgeObjects{}
	pool := tenantPool(t, postgres.RoleLoop)
	tx, store, crypto := postgres.NewTransactor(pool), pglc.NewStore(pool), e.crypto
	job := svclc.NewSubjectAccess(svclc.SubjectAccessDeps{
		Tx: tx, Store: store, Grants: saGrants{allowed: map[uuid.UUID]bool{}}, Crypto: crypto, Keys: saKeys{}, Objects: objects, Removal: removal,
		Evidence: pgevidence.NewLog(), Log: nopLog{}, Requests: 10, Days: 30,
		Now: func() time.Time { return dbNowT.AddDate(0, 2, 0) },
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
			EntryType  string `json:"entry_type"`
			OccurredAt string `json:"occurred_at"`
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
	texts := map[string]string{}
	for _, x := range doc.Texts {
		texts[x.Kind] = string(x.Text)
	}
	require.Len(t, doc.Texts, 2, "the texts of the restricted Tender are withheld from a requester without a grant")
	assert.JSONEq(t, `"my open question"`, texts["post_bid_item"])
	assert.JSONEq(t, `{"question":"my register question"}`, texts["clarification_item"], "the Register item the person created is listed")
	require.Len(t, doc.Withheld, 2)
	for _, w := range doc.Withheld {
		assert.Equal(t, restricted, w.TenderID)
		assert.Equal(t, 1, w.Count)
		assert.True(t, w.Withheld)
	}
	assert.Equal(t, "clarification_item", doc.Withheld[0].Kind)
	assert.Equal(t, "post_bid_item", doc.Withheld[1].Kind)
	require.Len(t, doc.Preferences, 1)
	require.Len(t, doc.Entries, 3, "the entry the person acted in and one in each of two partitions")
	var times []time.Time
	for _, x := range doc.Entries {
		at, err := time.Parse(evidence.OccurredAtLayout, x.OccurredAt)
		require.NoError(t, err)
		times = append(times, at)
	}
	assert.True(t, slices.IsSortedFunc(times, func(a, b time.Time) int { return a.Compare(b) }), "partition ranges are read oldest first")
	assert.True(t, times[0].Equal(early) || times[1].Equal(early), "the entry of the database's month is in the export")
	assert.True(t, times[2].Equal(late), "the entry of the next month comes last")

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
