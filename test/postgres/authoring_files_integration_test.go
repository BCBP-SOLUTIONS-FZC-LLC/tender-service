//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// fileDeliverable inserts a receipt-and-file Deliverable of the Stage with one mandatory Section that declares no tier.
func (e *authoringEnv) fileDeliverable(t *testing.T) (deliverable, section uuid.UUID) {
	t.Helper()
	deliverable, section = uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, native_file, owning_department_id) VALUES ($1, $2, $3, $4, 'bond', 'Bid bond', 'v7', 'not_generatable', true, $5)`,
		deliverable, e.id.TenantID, e.tender, e.stage, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers)
		VALUES ($1, $2, $3, $4, 1, 'Bid bond', '{}')`, section, e.id.TenantID, deliverable, e.tender)
	require.NoError(t, err)
	return deliverable, section
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestFileVersionUploadAndConfirm(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, section := e.fileDeliverable(t)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	body := []byte("%PDF bid bond")
	key := &write.Key{Value: "upload-1", Fingerprint: "u"}

	in := svcauth.FileUpload{FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: int64(len(body)), SHA256: hexSum(body)}
	u, err := e.svc.FileUploadURL(e.ctx, member, key, e.tender, deliverable, in)
	require.NoError(t, err)
	assert.True(t, strings.Contains(u.Put.URL, section.String()), "the object lives under the Section")
	again, err := e.svc.FileUploadURL(e.ctx, member, key, e.tender, deliverable, in)
	require.NoError(t, err)
	assert.Equal(t, u.ID, again.ID, "the same key replays the upload from its stored record (§7.3.7 step 4)")

	confirm := func(sum string) (svcauth.Submitted, error) {
		got, _, err := e.svc.ConfirmFile(e.ctx, member, &write.Key{Value: "confirm-" + sum, Fingerprint: sum}, e.tender, deliverable,
			svcauth.FileConfirm{UploadID: u.ID, SHA256: sum, SectionRecordVersion: 1})
		return got, err
	}
	_, err = confirm(hexSum(body))
	assert.Equal(t, "UPLOAD_NOT_FOUND", codeName(t, err), "nothing was uploaded yet (§7.3.7 step 5)")
	e.objects.put(authoring.FileObjectKey(e.id.TenantID, section, u.ID), []byte("%PDF tampered"))
	_, err = confirm(hexSum(body))
	assert.Equal(t, "UPLOAD_HASH_MISMATCH", codeName(t, err))
	e.objects.put(authoring.FileObjectKey(e.id.TenantID, section, u.ID), body)

	got, err := confirm(hexSum(body))
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionApproved, got.SectionState, "a Section declaring no tier is approved by its filed version (§7.3.7 step 7)")
	assert.Equal(t, authoring.Tier(0), got.TierReached)
	assert.Equal(t, authoring.DeliverableApproved, got.DeliverableState, "every mandatory Section filed approves the Deliverable (§7.3.7 step 8)")
	require.NotNil(t, got.Version.FileName)
	assert.Equal(t, "bond.pdf", *got.Version.FileName)
	assert.Equal(t, hexSum(body), got.Version.ContentHash)

	var isFile bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' ->> 'is_file')::boolean FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSubmitted'`, e.tender.String()).Scan(&isFile))
	assert.True(t, isFile)
}

func TestFileUploadRefusals(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, _ := e.fileDeliverable(t)
	upload := func(id identity.Identity, deliverableID uuid.UUID, section *uuid.UUID, size int64) error {
		_, err := e.svc.FileUploadURL(e.ctx, id, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, e.tender, deliverableID,
			svcauth.FileUpload{SectionID: section, FileName: "a.pdf", MediaType: "application/pdf", SizeBytes: size, SHA256: hexSum([]byte("a"))})
		return err
	}
	method := e.section(t, "method")
	assert.Equal(t, "FILE_UPLOAD_NOT_ALLOWED", codeName(t, upload(e.preparator, e.deliverable, &method, 1)),
		"a Section that declares a tier on a Deliverable with Sections takes no file (§7.3.7 step 1)")
	assert.Equal(t, "UPLOAD_TOO_LARGE", codeName(t, upload(e.preparator, deliverable, nil, 1<<40)))
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelApprover}}
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, upload(outsider, deliverable, nil, 1)), "a member of the owning department (§7.3.7 step 2)")
}

func TestFileVersionWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAuthoringEnv(t)
	deliverable, section := e.fileDeliverable(t)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	body := []byte("%PDF bid bond")
	f := newArmedFaults(t)
	svc := e.failing(f)

	var uploaded svcauth.UploadURL
	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		var err error
		uploaded, err = svc.FileUploadURL(e.ctx, member, &write.Key{Value: fmt.Sprintf("upload-%d", attempt), Fingerprint: "u"}, e.tender, deliverable,
			svcauth.FileUpload{FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: int64(len(body)), SHA256: hexSum(body)})
		return err
	})
	assert.Contains(t, failed, "Objects.PresignPut")
	e.objects.put(authoring.FileObjectKey(e.id.TenantID, section, uploaded.ID), body)

	failed = failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := svc.ConfirmFile(e.ctx, member, &write.Key{Value: fmt.Sprintf("confirm-%d", attempt), Fingerprint: "c"}, e.tender, deliverable,
			svcauth.FileConfirm{UploadID: uploaded.ID, SHA256: hexSum(body), SectionRecordVersion: 1})
		return err
	})
	assert.Contains(t, failed, "Objects.Head")
	assert.Contains(t, failed, "Evidence.Append")
	assert.Contains(t, failed, "Outbox.Enqueue")
	var approved string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state FROM section WHERE id = $1`, section).Scan(&approved))
	assert.Equal(t, "approved", approved, "the run no failure reached filed the version")
}
