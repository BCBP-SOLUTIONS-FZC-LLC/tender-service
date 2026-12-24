package documents

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// §7.2.22 step 18: a record takes only clean versions, and blocked wins over pending.
func TestCitable(t *testing.T) {
	mismatch, other := ReasonStagingMismatch, "password_protected"
	clean := Version{ScanState: ScanClean}
	pending := Version{ScanState: ScanPending}
	for name, c := range map[string]struct {
		versions []Version
		want     errcode.Code
	}{
		"none":                    {},
		"clean":                   {versions: []Version{clean, {ScanState: ScanClean, QuarantineReason: &other}}},
		"pending":                 {versions: []Version{clean, pending}, want: errcode.DocumentScanPending},
		"infected":                {versions: []Version{{ScanState: ScanInfected}}, want: errcode.DocumentBlocked},
		"unscannable":             {versions: []Version{{ScanState: ScanUnscannable}}, want: errcode.DocumentBlocked},
		"failed":                  {versions: []Version{{ScanState: ScanFailed}}, want: errcode.DocumentBlocked},
		"mismatched bytes":        {versions: []Version{{ScanState: ScanClean, QuarantineReason: &mismatch}}, want: errcode.DocumentBlocked},
		"blocked wins over order": {versions: []Version{pending, {ScanState: ScanInfected}}, want: errcode.DocumentBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			err := Citable(c.versions...)

			if c.want == (errcode.Code{}) {
				assert.NoError(t, err)
				return
			}
			e, ok := errcode.As(err)
			if assert.True(t, ok, "%v", err) {
				assert.Equal(t, c.want, e.Code)
			}
		})
	}
}

func TestKeyRowID(t *testing.T) {
	tenant, tender, id, original, restored := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	own := ObjectKey(tenant, tender, id)
	tests := []struct {
		name string
		v    Version
		want uuid.UUID
	}{
		{"an original uses its own row", Version{ID: id, TenantID: tenant, TenderID: &tender, ObjectKey: own}, id},
		{"a duplicate uses its original's row", Version{ID: id, TenantID: tenant, TenderID: &tender, DuplicateOfID: &original, ObjectKey: ObjectKey(tenant, tender, original)}, original},
		{"a restored duplicate with its own object uses its own row", Version{ID: id, TenantID: tenant, TenderID: &tender, DuplicateOfID: &original, ObjectKey: own}, id},
		{"a duplicate whose recorded original is another row than its key names uses the named row",
			Version{ID: id, TenantID: tenant, TenderID: &tender, DuplicateOfID: &restored, ObjectKey: ObjectKey(tenant, tender, original)}, original},
		{"a restored or filed version whose object is its own uses its own row, whatever it duplicates",
			Version{ID: id, TenantID: tenant, TenantLevel: true, DuplicateOfID: &original, ObjectKey: "tenants/t/documents/" + id.String()}, id},
		{"a key that names no row is the version's own", Version{ID: id, ObjectKey: "tenants/t/documents/object"}, id},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, tc.v.KeyRowID()) })
	}
}

func TestTenantLevelVersions(t *testing.T) {
	t.Parallel()
	library, prequal := PurposeLibraryItem, PurposeVendorPrequalification
	tender, at, gone := uuid.New(), time.Now(), time.Now()
	archive := "expanded"
	tests := []struct {
		name         string
		v            Version
		announceable bool
		handed       bool
	}{
		{"a Tender version is announced, not handed to ingestion", Version{TenderID: &tender}, true, false},
		{"an announced library item is handed to ingestion", Version{TenantLevel: true, TenantPurpose: &library, AnnouncedAt: &at}, true, true},
		{"a library item not yet announced is announceable only", Version{TenantLevel: true, TenantPurpose: &library}, true, false},
		{"a vendor prequalification document is never announced", Version{TenantLevel: true, TenantPurpose: &prequal, AnnouncedAt: &at}, false, false},
		{"a deleted library item is not announceable", Version{TenantLevel: true, TenantPurpose: &library, DeletedAt: &gone}, false, false},
		{"an archive is not announceable", Version{TenderID: &tender, ArchiveExpansion: &archive}, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.announceable, tc.v.Announceable())
			assert.Equal(t, tc.handed, tc.v.HandedToIngestion())
		})
	}
	assert.True(t, ValidPurpose(PurposeLibraryItem))
	assert.True(t, ValidPurpose(PurposeVendorPrequalification))
	assert.False(t, ValidPurpose("other"))
	tenant, id := uuid.New(), uuid.New()
	assert.Equal(t, "tenants/"+tenant.String()+"/documents/"+id.String(), TenantObjectKey(tenant, id))
}

func TestPurgedEventOmitsTheTenderOfATenantVersion(t *testing.T) {
	t.Parallel()
	tender, id, doc := uuid.New(), uuid.New(), uuid.New()
	assert.Equal(t, tender, PurgedEvent(Version{ID: id, DocumentID: doc, VersionNo: 2, TenderID: &tender})["tender_id"])
	assert.NotContains(t, PurgedEvent(Version{ID: id, DocumentID: doc, VersionNo: 2}), "tender_id")
}
