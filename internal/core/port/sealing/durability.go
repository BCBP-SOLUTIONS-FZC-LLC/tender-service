package sealing

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// DurableArtifact is a sealed or unattached artifact with the key of its sealed object.
type DurableArtifact struct {
	ID        uuid.UUID
	ObjectKey string
}

// DurableRecord is a sealed Submission record with the key of its sealed object.
type DurableRecord struct {
	ID        uuid.UUID
	ObjectKey string
}

// DurabilityStore is what the durability reconciler reads (§4.4.6, §7.4.14 steps 9 to 13). Every read but the shard's
// tenants binds the tenant it names.
type DurabilityStore interface {
	// ShardTenants names the tenants of the shard that hold a sealed or unattached artifact.
	ShardTenants(ctx context.Context, shard int) ([]uuid.UUID, error)
	// DurableArtifacts reads a page of the tenant's sealed and unattached artifacts sealed before the cutoff, by keyset on id.
	DurableArtifacts(ctx context.Context, tenantID uuid.UUID, sealedBefore time.Time, after *uuid.UUID, limit int) ([]DurableArtifact, error)
	// ArtifactsDueForRehash reads a page of the artifacts whose re-hash bucket is the day's, by keyset on id. The day is
	// the UTC day of the year modulo 364 (§7.4.14 step 10).
	ArtifactsDueForRehash(ctx context.Context, tenantID uuid.UUID, day int, after *uuid.UUID, limit int) ([]DurableArtifact, error)
	// DurableRecords reads a page of the tenant's Submission records sealed before the cutoff, by keyset on id. A record of
	// a Tender with a TenderPurged entry in the tenant chain is left out.
	DurableRecords(ctx context.Context, tenantID uuid.UUID, sealedBefore time.Time, after *uuid.UUID, limit int) ([]DurableRecord, error)
	// RecordsDueForRehash reads a page of the Submission records whose re-hash bucket is the day's, by keyset on id, leaving
	// out the records of a purged Tender.
	RecordsDueForRehash(ctx context.Context, tenantID uuid.UUID, day int, after *uuid.UUID, limit int) ([]DurableRecord, error)
	// ArtifactsWithoutEntry names the artifacts among the ids whose chain holds no entry that records their state.
	ArtifactsWithoutEntry(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// ObjectsWithoutEntry names the object ids among the ids that no evidence entry records.
	ObjectsWithoutEntry(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// PurgedTenders names the Tenders among the ids with a TenderPurged entry in the tenant chain.
	PurgedTenders(ctx context.Context, tenantID uuid.UUID, tenders []uuid.UUID) ([]uuid.UUID, error)
}
