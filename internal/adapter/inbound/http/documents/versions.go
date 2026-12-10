package documents

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

type versionHandlers struct {
	versions *svcdoc.Versions
}

// versionRoutes lists the routes of version deletion, restore, move and immediate purge (§5.2.2.1.7 to §5.2.2.1.10).
func versionRoutes(s Services) []web.Route {
	h := &versionHandlers{versions: s.Versions}
	version := "/tenders/:tender_id/documents/:document_id/versions/:version_id"
	return []web.Route{
		{Method: http.MethodDelete, Path: version, Phase: 1, Handlers: []gin.HandlerFunc{h.remove}},
		{Method: http.MethodPost, Path: version + "/restore", Phase: 1, Handlers: []gin.HandlerFunc{h.restore}},
		{Method: http.MethodPost, Path: version + "/move", Phase: 1, Handlers: []gin.HandlerFunc{h.move}},
		{Method: http.MethodPost, Path: "/documents/:document_id/versions/:version_id/purge", Phase: 1, Handlers: []gin.HandlerFunc{h.purge}},
	}
}

type versionPath struct{ tender, document, version uuid.UUID }

func readVersionPath(c *gin.Context) (versionPath, bool) {
	var p versionPath
	var ok bool
	if p.tender, ok = pathID(c, "tender_id", errcode.TenderNotFound); !ok {
		return p, false
	}
	if p.document, ok = pathID(c, "document_id", errcode.DocumentVersionNotFound); !ok {
		return p, false
	}
	p.version, ok = pathID(c, "version_id", errcode.DocumentVersionNotFound)
	return p, ok
}

// optionalBody reads a request whose body may be absent. A body that is present must be a JSON object of dst.
func optionalBody(c *gin.Context, dst any) ([]byte, error) {
	if c.Request.ContentLength == 0 {
		return nil, nil
	}
	body, err := web.ReadBody(c)
	if err != nil || len(body) == 0 {
		return nil, err
	}
	return body, web.DecodeJSON(body, dst)
}

// reasonJSON is the OptionalReasonRequest schema.
type reasonJSON struct {
	Reason *string `json:"reason"`
}

func (r reasonJSON) text() (string, error) {
	if r.Reason == nil {
		return "", nil
	}
	if err := web.Fields(web.RequiredNonBlank("reason", r.Reason, 2000)); err != nil {
		return "", err
	}
	return *r.Reason, nil
}

func (h *versionHandlers) remove(c *gin.Context) {
	p, ok := readVersionPath(c)
	if !ok {
		return
	}
	var req reasonJSON
	body, err := optionalBody(c, &req)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	reason, err := req.text()
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, _, err := h.versions.Delete(c.Request.Context(), web.Caller(c), key, p.tender, p.document, p.version, reason)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, versionJSON(v))
}

func (h *versionHandlers) restore(c *gin.Context) {
	p, ok := readVersionPath(c)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, nil)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, _, err := h.versions.Restore(c.Request.Context(), web.Caller(c), key, p.tender, p.document, p.version)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, versionJSON(v))
}

func (h *versionHandlers) move(c *gin.Context) {
	p, ok := readVersionPath(c)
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
		reasonJSON
		TargetTenderID *uuid.UUID `json:"target_tender_id"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	reason, rerr := req.text()
	if rerr == nil && req.TargetTenderID == nil {
		rerr = web.Validation("target_tender_id", "is required")
	}
	if rerr != nil {
		web.AbortWithError(c, rerr)
		return
	}
	moved, _, err := h.versions.Move(c.Request.Context(), web.Caller(c), key, p.tender, p.document, p.version, *req.TargetTenderID, reason)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := versionsJSON([]documents.Version{moved.Source, moved.Target})
	c.JSON(http.StatusOK, gin.H{"source": out[0], "target": out[1]})
}

func (h *versionHandlers) purge(c *gin.Context) {
	did, ok := pathID(c, "document_id", errcode.DocumentVersionNotFound)
	if !ok {
		return
	}
	vid, ok := pathID(c, "version_id", errcode.DocumentVersionNotFound)
	if !ok {
		return
	}
	var req reasonJSON
	body, err := optionalBody(c, &req)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	reason, err := req.text()
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, _, err := h.versions.Purge(c.Request.Context(), web.Caller(c), key, did, vid, reason)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, versionJSON(v))
}

func versionJSON(v documents.Version) gin.H { return versionsJSON([]documents.Version{v})[0] }
