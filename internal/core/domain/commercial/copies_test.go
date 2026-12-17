package commercial

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopyStateStep(t *testing.T) {
	cases := []struct {
		name  string
		state CopyState
		epoch int
		want  EpochStep
	}{
		{"the first event of an empty copy sets both epochs", CopyState{}, 3, EpochFirst},
		{"an event of the wanted epoch is written", CopyState{RestoreEpoch: 2, WantedEpoch: 2}, 2, EpochCurrent},
		{"an event of the wanted epoch is written while a resynchronisation is due", CopyState{RestoreEpoch: 1, WantedEpoch: 2}, 2, EpochCurrent},
		{"an event above the wanted epoch raises it", CopyState{RestoreEpoch: 2, WantedEpoch: 2}, 3, EpochRaise},
		{"an event below the wanted epoch changes nothing", CopyState{RestoreEpoch: 1, WantedEpoch: 2}, 1, EpochIgnore},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, c.state.Step(c.epoch))
		})
	}
}

func TestParseCopyRecordClient(t *testing.T) {
	epoch, got, err := ParseCopyRecord(EventClientChanged, []byte(`{"client_id":"0197a3c2-0000-7000-8000-000000000001",
		"record_version":4,"restore_epoch":2,"name":"Port Authority","kind":"owner","sector":"marine","region":"AE-DU","packaging_rules":{"copies":2},
		"archived_at":"2026-12-01T08:00:00Z"}`))

	require.NoError(t, err)
	assert.Equal(t, 2, epoch)
	require.NotNil(t, got.Client)
	assert.Equal(t, uuid.MustParse("0197a3c2-0000-7000-8000-000000000001"), got.Client.ID)
	assert.Equal(t, int64(4), got.Client.RecordVersion)
	assert.Equal(t, "Port Authority", got.Client.Name)
	assert.Equal(t, "owner", got.Client.Kind)
	assert.Equal(t, new("marine"), got.Client.Sector)
	assert.Equal(t, new("AE-DU"), got.Client.Region)
	assert.JSONEq(t, `{"copies":2}`, string(got.Client.PackagingRules))
	require.NotNil(t, got.Client.ArchivedAt)
	assert.Equal(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), got.Client.ArchivedAt.UTC())
}

func TestParseCopyRecordClientWithNullRulesHasNone(t *testing.T) {
	_, got, err := ParseCopyRecord(EventClientChanged, []byte(`{"client_id":"0197a3c2-0000-7000-8000-000000000001",
		"record_version":1,"restore_epoch":1,"name":"A","kind":"consultant","sector":null,"packaging_rules":null}`))

	require.NoError(t, err)
	assert.Nil(t, got.Client.PackagingRules)
	assert.Nil(t, got.Client.Sector)
	assert.Nil(t, got.Client.Region)
	assert.Nil(t, got.Client.ArchivedAt)
}

func TestParseCopyRecordVendor(t *testing.T) {
	doc := uuid.New()
	epoch, got, err := ParseCopyRecord(EventVendorChanged, []byte(`{"vendor_id":"0197a3c2-0000-7000-8000-000000000002",
		"record_version":7,"restore_epoch":3,"name":"Gulf Steel","client_approvals":{"c1":"approved"},
		"prequalified_until":"2027-06-30","prequalification_document_ids":["`+doc.String()+`"]}`))

	require.NoError(t, err)
	assert.Equal(t, 3, epoch)
	require.NotNil(t, got.Vendor)
	assert.Equal(t, int64(7), got.Vendor.RecordVersion)
	assert.Equal(t, map[string]string{"c1": "approved"}, got.Vendor.ClientApprovals)
	require.NotNil(t, got.Vendor.PrequalifiedUntil)
	assert.Equal(t, "2027-06-30", got.Vendor.PrequalifiedUntil.Format(time.DateOnly))
	assert.Equal(t, []uuid.UUID{doc}, got.Vendor.PrequalificationDocumentIDs)
}

func TestParseCopyRecordLibraryVersion(t *testing.T) {
	client := uuid.New()
	epoch, got, err := ParseCopyRecord(EventLibraryItemVersioned, []byte(`{"item_id":"0197a3c2-0000-7000-8000-000000000003",
		"version_id":"0197a3c2-0000-7000-8000-000000000004","version_no":2,"restore_epoch":5,"kind":"standing_qualification",
		"client_id":"`+client.String()+`","valid_until":"2027-01-31","document_version_ids":[],"retired":true}`))

	require.NoError(t, err)
	assert.Equal(t, 5, epoch)
	require.NotNil(t, got.Library)
	assert.Equal(t, uuid.MustParse("0197a3c2-0000-7000-8000-000000000004"), got.Library.ID)
	assert.Equal(t, uuid.MustParse("0197a3c2-0000-7000-8000-000000000003"), got.Library.ItemID)
	assert.Equal(t, 2, got.Library.VersionNo)
	assert.Equal(t, &client, got.Library.ClientID)
	assert.Equal(t, "2027-01-31", got.Library.ValidUntil.Format(time.DateOnly))
	assert.Nil(t, got.Library.ReviewBy)
	assert.True(t, got.Library.Retired)
}

func TestParseCopyRecordRefusals(t *testing.T) {
	_, _, err := ParseCopyRecord("CompanyContactChanged", []byte(`{}`))
	assert.ErrorIs(t, err, ErrUnknownCopyType)

	_, _, err = ParseCopyRecord(EventVendorChanged, []byte(`not json`))
	assert.Error(t, err)

	_, _, err = ParseCopyRecord(EventVendorChanged, []byte(`{"vendor_id":"0197a3c2-0000-7000-8000-000000000002","record_version":1,
		"restore_epoch":0,"name":"A","client_approvals":{},"prequalification_document_ids":[]}`))
	assert.Error(t, err, "an epoch starts at one")
}

func TestCopyRecordDocumentVersionIDs(t *testing.T) {
	a, b := uuid.New(), uuid.New()

	assert.Equal(t, []uuid.UUID{a}, CopyRecord{Vendor: &VendorCopy{PrequalificationDocumentIDs: []uuid.UUID{a}}}.DocumentVersionIDs(),
		"a vendor names its prequalification documents")
	assert.Equal(t, []uuid.UUID{a, b}, CopyRecord{Library: &LibraryVersionCopy{DocumentVersionIDs: []uuid.UUID{a, b}}}.DocumentVersionIDs(),
		"a library version names the documents behind it")
	assert.Empty(t, CopyRecord{Client: &ClientCopy{}}.DocumentVersionIDs(), "a client names no document")
}
