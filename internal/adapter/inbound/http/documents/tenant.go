package documents

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

// Callers are the mesh principals admitted to the module's internal routes (§12.9).
type Callers struct {
	CompanyRecords string
	// MailIntake is the Email Intake Service (§16.14).
	MailIntake string
}

// tenantHandlers serve the tenant-level document routes of §5.2.2.3, all release phase 2.
type tenantHandlers struct {
	docs *svcdoc.Documents
}

func (h *tenantHandlers) routes(callers Callers) web.Routes {
	return web.Routes{
		User: []web.Route{
			{Method: http.MethodPost, Path: "/tenant-documents/upload-urls", Phase: 2, Handlers: []gin.HandlerFunc{h.uploadURLs}},
			{Method: http.MethodPost, Path: "/tenant-documents", Phase: 2, Handlers: []gin.HandlerFunc{h.record}},
		},
		Internal: []web.Route{
			{Method: http.MethodGet, Path: "/tenants/:tenant_id/document-versions/:version_id", Phase: 2,
				Callers: []string{callers.CompanyRecords}, Handlers: []gin.HandlerFunc{h.version}},
		},
	}
}

func (h *tenantHandlers) uploadURLs(c *gin.Context) {
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	files, err := parseFiles(body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	slots, err := h.docs.TenantUploadURLs(c.Request.Context(), web.Caller(c), files)
	respondSlots(c, slots, err)
}

func (h *tenantHandlers) record(c *gin.Context) {
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Items []struct {
			uploadJSON
			UploadID *uuid.UUID `json:"upload_id"`
			Purpose  *string    `json:"purpose"`
		} `json:"items"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	switch {
	case len(req.Items) == 0:
		web.AbortWithError(c, web.Validation("items", "holds at least 1 item"))
		return
	case len(req.Items) > documents.MaxBatch:
		web.AbortWithError(c, errcode.New(errcode.UploadBatchTooLarge, ""))
		return
	}
	items := make([]documents.Recording, len(req.Items))
	var bad []*errcode.FieldError
	for i, d := range req.Items {
		field := fmt.Sprintf("items[%d].", i)
		u, fe := d.upload(field, false)
		bad = append(bad, fe...)
		if d.UploadID == nil {
			bad = append(bad, &errcode.FieldError{Field: field + "upload_id", Message: "is required"})
		}
		if d.Purpose == nil || !documents.ValidPurpose(*d.Purpose) {
			bad = append(bad, &errcode.FieldError{Field: field + "purpose", Message: "is not library_item or vendor_prequalification"})
		}
		if len(fe) == 0 && d.UploadID != nil && d.Purpose != nil && documents.ValidPurpose(*d.Purpose) {
			items[i] = documents.Recording{UploadID: *d.UploadID, Upload: u, Purpose: *d.Purpose}
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	versions, _, err := h.docs.TenantRecord(c.Request.Context(), web.Caller(c), key, items)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := make([]gin.H, len(versions))
	for i, v := range versions {
		out[i] = gin.H{"id": v.ID, "tenant_purpose": v.TenantPurpose, "duplicate_of_version_id": v.DuplicateOfID}
	}
	c.JSON(http.StatusCreated, gin.H{"items": out})
}

func (h *tenantHandlers) version(c *gin.Context) {
	vid, err := uuid.Parse(c.Param("version_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.DocumentNotFound, ""))
		return
	}
	v, err := h.docs.TenantVersion(c.Request.Context(), web.Caller(c).TenantID, vid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id": v.ID, "tenant_purpose": v.Purpose, "name": v.Name, "media_type": v.MediaType, "size_bytes": v.SizeBytes,
		"content_hash": v.ContentHash, "ingest_state": v.IngestState, "scan_state": v.ScanState, "deleted": v.Deleted,
		"received_at": v.ReceivedAt.UTC().Format(time.RFC3339Nano),
	})
}
