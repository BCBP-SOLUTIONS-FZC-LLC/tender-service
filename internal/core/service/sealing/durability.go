package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

// The checks of a durability mismatch, as the label of the gauge names them (§13.4).
const (
	CheckMissingObject = "missing_object"
	CheckLockExpired   = "lock_expired"
	CheckChecksum      = "checksum"
	CheckNoEntry       = "no_entry"
)

const (
	durabilityPage = 500
	// durabilityGrace leaves an artifact sealed in the last minute to the next run.
	durabilityGrace = time.Minute
	// orphanAge is how old a sealed object is before an entry must record it (§7.4.14 step 13).
	orphanAge = 24 * time.Hour
	// rehashBuckets is the number of re-hash buckets, so every artifact is read again once in 364 days (§15.2).
	rehashBuckets = 364
	// orphanBatch is the objects of a listing the evidence log is asked about at once.
	orphanBatch = 1000
)

// orphanPrefixes are the sealed prefixes of a tenant under which the orphan count lists objects.
var orphanPrefixes = []string{"artifacts/", "submissions/"}

type DurabilityDeps struct {
	Store   portseal.DurabilityStore
	Sealed  port.SealedObjects
	Listing port.SealedListing
	Metrics port.Metrics
	Log     port.Logger
	// PageSize is the artifacts read at a time; zero is 500 (§4.4.6).
	PageSize int
	// Now is the clock of the re-hash day; zero is time.Now. The grace and age cutoffs compare with stored times and read
	// the host clock.
	Now func() time.Time
}

// Durability checks the sealed objects of one tenant shard against their artifacts and evidence entries (§7.4.14 steps 9
// to 13). It changes no row and no object.
type Durability struct {
	d   DurabilityDeps
	now func() time.Time
}

func NewDurability(d DurabilityDeps) *Durability {
	if d.PageSize <= 0 {
		d.PageSize = durabilityPage
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Durability{d: d, now: time.Now}
}

// DurabilityResult is what a run found: the mismatches by check, the orphan sealed objects, and the artifacts it
// checked and re-hashed.
type DurabilityResult struct {
	Mismatches map[string]int
	Orphans    int
	Artifacts  int
	Records    int
	Rehashed   int
}

func (r *DurabilityResult) add(o DurabilityResult) {
	if r.Mismatches == nil {
		r.Mismatches = map[string]int{}
	}
	for check, n := range o.Mismatches {
		r.Mismatches[check] += n
	}
	r.Orphans += o.Orphans
	r.Artifacts += o.Artifacts
	r.Records += o.Records
	r.Rehashed += o.Rehashed
}

// Run checks every tenant of the shard and pushes the shard's gauges. A tenant whose check fails does not stop the
// others, and the run then reports no success (§7.4.14 step 12).
func (d *Durability) Run(ctx context.Context, shard int) (DurabilityResult, error) {
	tenants, err := d.d.Store.ShardTenants(ctx, shard)
	if err != nil {
		return DurabilityResult{}, err
	}
	total := DurabilityResult{Mismatches: map[string]int{}}
	var failed error
	for _, tenant := range tenants {
		res, err := d.Tenant(ctx, tenant)
		total.add(res)
		failed = errors.Join(failed, err)
	}
	d.d.Metrics.DurabilityRun(shard, total.Mismatches, total.Orphans, failed == nil)
	return total, failed
}

// Tenant checks the tenant's sealed and unattached artifacts and its Submission records, re-hashes today's bucket of
// them, and counts the orphan sealed objects under the tenant's prefixes.
func (d *Durability) Tenant(ctx context.Context, tenantID uuid.UUID) (DurabilityResult, error) {
	run := &durabilityRun{Durability: d, tenant: tenantID, seen: map[durableMismatch]bool{}, res: DurabilityResult{Mismatches: map[string]int{}}}
	err := errors.Join(run.artifacts(ctx), run.rehash(ctx), run.records(ctx), run.orphans(ctx))
	return run.res, err
}

type durableMismatch struct {
	check string
	id    uuid.UUID
}

type durabilityRun struct {
	*Durability
	tenant uuid.UUID
	seen   map[durableMismatch]bool
	res    DurabilityResult
}

// found counts a mismatch once per artifact and check.
func (r *durabilityRun) found(check string, id uuid.UUID) {
	if r.seen[durableMismatch{check, id}] {
		return
	}
	r.seen[durableMismatch{check, id}] = true
	r.res.Mismatches[check]++
	r.d.Log.Warn("durability mismatch", map[string]any{"tenant_id": r.tenant, "artifact_id": id, "check": check})
}

// artifacts confirms each artifact's object exists, is locked past today and carries the checksum its metadata states,
// and that its state has an entry (§7.4.14 steps 10 and 11).
func (r *durabilityRun) artifacts(ctx context.Context) error {
	before := r.now().Add(-durabilityGrace)
	var after *uuid.UUID
	for {
		page, err := r.d.Store.DurableArtifacts(ctx, r.tenant, before, after, r.d.PageSize)
		if err != nil || len(page) == 0 {
			return err
		}
		ids := make([]uuid.UUID, len(page))
		for i, a := range page {
			ids[i] = a.ID
		}
		missing, err := r.d.Store.ArtifactsWithoutEntry(ctx, r.tenant, ids)
		if err != nil {
			return err
		}
		for _, id := range missing {
			r.found(CheckNoEntry, id)
		}
		for _, a := range page {
			if err := r.object(ctx, a.ID, a.ObjectKey); err != nil {
				return err
			}
			r.res.Artifacts++
		}
		if len(page) < r.d.PageSize {
			return nil
		}
		after = &page[len(page)-1].ID
	}
}

// records applies the checks of the artifacts to the tenant's Submission records: the object, its lock and checksum, the
// entry, and the re-hash of today's bucket. A record of a purged Tender is not read.
func (r *durabilityRun) records(ctx context.Context) error {
	before := r.now().Add(-durabilityGrace)
	var after *uuid.UUID
	for {
		page, err := r.d.Store.DurableRecords(ctx, r.tenant, before, after, r.d.PageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		ids := make([]uuid.UUID, len(page))
		for i, rec := range page {
			ids[i] = rec.ID
		}
		missing, err := r.d.Store.ObjectsWithoutEntry(ctx, r.tenant, ids)
		if err != nil {
			return err
		}
		for _, id := range missing {
			r.found(CheckNoEntry, id)
		}
		for _, rec := range page {
			if err := r.object(ctx, rec.ID, rec.ObjectKey); err != nil {
				return err
			}
			r.res.Records++
		}
		if len(page) < r.d.PageSize {
			break
		}
		after = &page[len(page)-1].ID
	}
	return r.rehashRecords(ctx)
}

func (r *durabilityRun) rehashRecords(ctx context.Context) error {
	day := r.d.Now().UTC().YearDay() % rehashBuckets
	var after *uuid.UUID
	for {
		page, err := r.d.Store.RecordsDueForRehash(ctx, r.tenant, day, after, r.d.PageSize)
		if err != nil || len(page) == 0 {
			return err
		}
		for _, rec := range page {
			if err := r.rehashObject(ctx, rec.ID, rec.ObjectKey); err != nil {
				return err
			}
		}
		if len(page) < r.d.PageSize {
			return nil
		}
		after = &page[len(page)-1].ID
	}
}

func (r *durabilityRun) object(ctx context.Context, id uuid.UUID, key string) error {
	info, err := r.d.Sealed.HeadSealed(ctx, key)
	if errors.Is(err, port.ErrObjectMissing) {
		r.found(CheckMissingObject, id)
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Compliance || !info.RetainUntil.After(r.now()) {
		r.found(CheckLockExpired, id)
	}
	if !checksumMatches(info.SHA256, info.Metadata[metaStoredHash]) {
		r.found(CheckChecksum, id)
	}
	return nil
}

// checksumMatches compares the checksum the object store reports, base64 as S3 states it, with the hex SHA-256 the
// object's metadata keeps of its stored bytes.
func checksumMatches(reported, stored string) bool {
	raw, err := base64.StdEncoding.DecodeString(reported)
	return err == nil && stored != "" && hex.EncodeToString(raw) == stored
}

// rehash reads the bytes of the artifacts whose bucket is today's and compares their hash with the metadata's
// (§7.4.14 step 10).
func (r *durabilityRun) rehash(ctx context.Context) error {
	day := r.d.Now().UTC().YearDay() % rehashBuckets
	var after *uuid.UUID
	for {
		page, err := r.d.Store.ArtifactsDueForRehash(ctx, r.tenant, day, after, r.d.PageSize)
		if err != nil || len(page) == 0 {
			return err
		}
		for _, a := range page {
			if err := r.rehashObject(ctx, a.ID, a.ObjectKey); err != nil {
				return err
			}
		}
		if len(page) < r.d.PageSize {
			return nil
		}
		after = &page[len(page)-1].ID
	}
}

func (r *durabilityRun) rehashObject(ctx context.Context, id uuid.UUID, key string) error {
	body, meta, err := r.d.Sealed.GetSealed(ctx, key)
	if errors.Is(err, port.ErrObjectMissing) {
		r.found(CheckMissingObject, id)
		return nil
	}
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != meta[metaStoredHash] {
		r.found(CheckChecksum, id)
	}
	r.res.Rehashed++
	return nil
}

// orphans counts the sealed objects older than 24 hours that no evidence entry records, leaving out the objects of
// purged Tenders (§7.4.14 step 13). It reads no idempotency row.
func (r *durabilityRun) orphans(ctx context.Context) error {
	cutoff := r.now().Add(-orphanAge)
	for _, prefix := range orphanPrefixes {
		batch := map[uuid.UUID]string{}
		var last uuid.UUID
		flush := func() error {
			n, err := r.unrecorded(ctx, batch)
			r.res.Orphans += n
			clear(batch)
			return err
		}
		err := r.d.Listing.ListSealed(ctx, "tenants/"+r.tenant.String()+"/"+prefix, func(o port.SealedObject) error {
			id, ok := objectID(o.Key, r.tenant, prefix)
			if !ok || o.ModifiedAt.After(cutoff) {
				return nil
			}
			if id != last && len(batch) >= orphanBatch {
				if err := flush(); err != nil {
					return err
				}
			}
			last = id
			if _, seen := batch[id]; !seen {
				batch[id] = o.Key
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}

// unrecorded counts the listed objects with no entry, after leaving out those of a purged Tender. Only an object with
// no entry is read for its Tender, so a tenant with no orphan costs no object read.
func (r *durabilityRun) unrecorded(ctx context.Context, objects map[uuid.UUID]string) (int, error) {
	if len(objects) == 0 {
		return 0, nil
	}
	ids := slices.Collect(maps.Keys(objects))
	candidates, err := r.d.Store.ObjectsWithoutEntry(ctx, r.tenant, ids)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	tenderOf := make(map[uuid.UUID]uuid.UUID, len(candidates))
	for _, id := range candidates {
		info, err := r.d.Sealed.HeadSealed(ctx, objects[id])
		if errors.Is(err, port.ErrObjectMissing) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if tender, err := uuid.Parse(info.Metadata[metaTender]); err == nil {
			tenderOf[id] = tender
		} else {
			tenderOf[id] = uuid.Nil
		}
	}
	purged, err := r.d.Store.PurgedTenders(ctx, r.tenant, slices.Collect(maps.Values(tenderOf)))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, tender := range tenderOf {
		if !slices.Contains(purged, tender) {
			n++
		}
	}
	return n, nil
}

// objectID reads the artifact or record id from the key of a sealed object under the tenant's prefix.
func objectID(key string, tenant uuid.UUID, prefix string) (uuid.UUID, bool) {
	rest, ok := strings.CutPrefix(key, "tenants/"+tenant.String()+"/"+prefix)
	if !ok {
		return uuid.Nil, false
	}
	name, _, _ := strings.Cut(rest, "/")
	id, err := uuid.Parse(name)
	return id, err == nil
}
