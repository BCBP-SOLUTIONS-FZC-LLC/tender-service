package authoring

import (
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

type fileHandlers struct {
	svc *svcauth.Authoring
}

func (h *fileHandlers) routes() []web.Route {
	d := "/tenders/:tender_id/deliverables/:deliverable_id"
	return []web.Route{
		{Method: http.MethodPost, Path: d + "/file-upload-urls", Phase: 1, Handlers: []gin.HandlerFunc{h.uploadURL}},
		{Method: http.MethodPut, Path: d + "/file", Phase: 1, Handlers: []gin.HandlerFunc{h.confirm}},
	}
}

func (h *fileHandlers) uploadURL(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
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
		SectionID *uuid.UUID `json:"section_id"`
		FileName  *string    `json:"file_name"`
		MediaType *string    `json:"media_type"`
		SizeBytes *int64     `json:"size_bytes"`
		SHA256    *string    `json:"sha256"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Required("file_name", req.FileName, 255), web.Required("media_type", req.MediaType, 255), checksum(req.SHA256)}
	if req.SizeBytes == nil || *req.SizeBytes < 1 {
		bad = append(bad, &errcode.FieldError{Field: "size_bytes", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	u, err := h.svc.FileUploadURL(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.FileUpload{
		SectionID: req.SectionID, FileName: *req.FileName, MediaType: *req.MediaType, SizeBytes: *req.SizeBytes, SHA256: *req.SHA256,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, gin.H{
		"upload_id": u.ID, "url": u.Put.URL, "method": http.MethodPut, "headers": u.Put.Headers,
		"expires_at": u.ExpiresAt.UTC().Format(time.RFC3339Nano), "max_bytes": u.MaxBytes,
	})
}

func checksum(s *string) *errcode.FieldError {
	if s == nil || !sha256Hex.MatchString(*s) {
		return &errcode.FieldError{Field: "sha256", Message: "is 64 lowercase hex characters"}
	}
	return nil
}

func (h *fileHandlers) confirm(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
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
		UploadID             *uuid.UUID `json:"upload_id"`
		SectionID            *uuid.UUID `json:"section_id"`
		SHA256               *string    `json:"sha256"`
		CausedByCommentID    *uuid.UUID `json:"caused_by_comment_id"`
		SectionRecordVersion *int64     `json:"section_record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{checksum(req.SHA256)}
	if req.UploadID == nil {
		bad = append(bad, &errcode.FieldError{Field: "upload_id", Message: "is required"})
	}
	if req.SectionRecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "section_record_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	got, _, err := h.svc.ConfirmFile(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.FileConfirm{
		UploadID: *req.UploadID, SectionID: req.SectionID, SHA256: *req.SHA256, CausedByCommentID: req.CausedByCommentID,
		SectionRecordVersion: *req.SectionRecordVersion,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, versionJSON(svcauth.VersionView{ContentVersion: got.Version, SectionState: got.SectionState, DeliverableState: got.DeliverableState}))
}
