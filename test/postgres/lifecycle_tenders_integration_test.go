//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func tenderAdmin() identity.Identity {
	return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

func insertClient(t *testing.T, tenant uuid.UUID, archived bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch, archived_at)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 0, CASE WHEN $3 THEN now() END)`, id, tenant, archived)
	require.NoError(t, err)
	return id
}

func TestTenderRecordingNamesAnActiveClientAndAnEarlierTender(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	first, _, err := svc.Create(ctx, id, &write.Key{Value: "first", Fingerprint: "1"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	client, archived := insertClient(t, id.TenantID, false), insertClient(t, id.TenantID, true)

	_, _, err = svc.Create(ctx, id, &write.Key{Value: "missing-client", Fingerprint: "2"}, lifecycle.NewTender{Title: "x", ClientID: new(uuid.New())})
	assert.Equal(t, "CLIENT_REFERENCE_INVALID", codeName(t, err), "a client the tenant does not hold")
	_, _, err = svc.Create(ctx, id, &write.Key{Value: "archived", Fingerprint: "3"}, lifecycle.NewTender{Title: "x", ClientID: &archived})
	assert.Equal(t, "CLIENT_ARCHIVED", codeName(t, err))
	_, _, err = svc.Create(ctx, id, &write.Key{Value: "reissue", Fingerprint: "4"}, lifecycle.NewTender{Title: "x", ReissuesTenderID: new(uuid.New())})
	assert.Equal(t, "REISSUED_TENDER_NOT_FOUND", codeName(t, err), "an earlier Tender the caller cannot read")

	got, _, err := svc.Create(ctx, id, &write.Key{Value: "second", Fingerprint: "5"}, lifecycle.NewTender{Title: "Bridge works, reissued",
		ClientID: &client, ReissuesTenderID: &first.ID})
	require.NoError(t, err)
	assert.Equal(t, "Ministry of Works", *got.ClientName, "the detail carries the client's name")
	assert.Equal(t, first.ID, *got.ReissuesTenderID)
}

func TestTenderEditChangesTheNamedFieldsOfAnOpenTender(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	d, _, err := svc.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	client, archived := insertClient(t, id.TenantID, false), insertClient(t, id.TenantID, true)

	_, err = svc.Edit(ctx, id, d.ID, lifecycle.Patch{ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &archived}})
	assert.Equal(t, "CLIENT_ARCHIVED", codeName(t, err), "a patch that names an archived client")
	_, err = svc.Edit(ctx, id, d.ID, lifecycle.Patch{Title: new("Bridge works, phase 2"), RecordVersion: d.RecordVersion + 7})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a stale record version answers the current one")

	got, err := svc.Edit(ctx, id, d.ID, lifecycle.Patch{Title: new("Bridge works, phase 2"), RecordVersion: d.RecordVersion,
		ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &client}})
	require.NoError(t, err)
	assert.Equal(t, "Bridge works, phase 2", got.Title)
	assert.Equal(t, "Ministry of Works", *got.ClientName)

	closeTender(t, d.ID)
	_, err = svc.Edit(ctx, id, d.ID, lifecycle.Patch{Title: new("late"), RecordVersion: got.RecordVersion})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no edit")
}

func TestTenderReadsReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		svc, id := tenderServiceWith(t, f), tenderAdmin()
		ctx := asTenant(id.TenantID)
		client := insertClient(t, id.TenantID, false)
		d, _, err := svc.Create(ctx, id, &write.Key{Value: "first", Fingerprint: "1"}, lifecycle.NewTender{Title: "Bridge works", ClientID: &client})
		require.NoError(t, err)
		_, _, err = svc.Create(ctx, id, &write.Key{Value: "second", Fingerprint: "2"}, lifecycle.NewTender{Title: "Plant"})
		require.NoError(t, err)
		id.Departments = map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}
		insertStage(t, id.TenantID, d.ID, "bid_preparation", true)
		return failureScenario{writes: tenderWrites(t, d.ID), run: func() error {
			if _, err := svc.Get(ctx, id, d.ID); err != nil {
				return err
			}
			page, err := svc.List(ctx, id, portlc.ListFilter{Limit: 1})
			if err != nil {
				return err
			}
			_, err = svc.List(ctx, id, portlc.ListFilter{Limit: 1, AfterReceivedAt: &page.Next.At, AfterID: &page.Next.ID})
			if err != nil {
				return err
			}
			_, err = svc.Stages(ctx, id, d.ID, true, nil, 5)
			return err
		}}
	}, nil, nil)
}

func TestTenderWritesReturnEveryStoreAndPeerFailure(t *testing.T) {
	cases := []struct {
		name string
		run  func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, client uuid.UUID) error
	}{
		{"edit", func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, client uuid.UUID) error {
			_, err := svc.Edit(asTenant(id.TenantID), id, d.ID, lifecycle.Patch{Title: new("Bridge works, phase 2"), RecordVersion: d.RecordVersion,
				ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &client}, EstimatedValue: lifecycle.Field[string]{Set: true, Value: new("1500000.00")},
				EstimatedValueCurrency: lifecycle.Field[string]{Set: true, Value: new("AED")}})
			return err
		}},
		{"bid cost", func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, _ uuid.UUID) error {
			_, err := svc.SetBidCost(asTenant(id.TenantID), id, d.ID, lifecycle.BidCost{RecordVersion: d.RecordVersion, Hours: new("120.50")})
			return err
		}},
		{"acceptance", func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, _ uuid.UUID) error {
			_, _, err := svc.Accept(asTenant(id.TenantID), id, &write.Key{Value: "accept", Fingerprint: "a"}, d.ID, new("Within our sector."))
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
				svc, id := tenderServiceWith(t, f), tenderAdmin()
				client := insertClient(t, id.TenantID, false)
				d, _, err := svc.Create(asTenant(id.TenantID), id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
				require.NoError(t, err)
				return failureScenario{writes: tenderWrites(t, d.ID), run: func() error { return c.run(svc, id, d, client) }}
			}, nil, nil)
		})
	}
}
