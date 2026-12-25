package lifecycle

import (
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// tenantExportHandlers serve the export of a departing tenant (§5.2.1.12.4, §5.2.1.14).
type tenantExportHandlers struct {
	Exports *svclc.TenantExports
}

func (h *tenantExportHandlers) userRoutes() []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenant-export", Phase: 2, Handlers: []gin.HandlerFunc{h.parts}},
		{Method: http.MethodGet, Path: "/tenant-export/parts/:part_name/content", Phase: 2, Handlers: []gin.HandlerFunc{h.part}},
	}
}

func (h *tenantExportHandlers) publicRoutes() []web.Route {
	return []web.Route{
		{Method: http.MethodPost, Path: "/tenant-exports/:export_id/parts/:part_name/content", Phase: 2, Handlers: []gin.HandlerFunc{h.byLink}},
	}
}

func (h *tenantExportHandlers) internalRoutes(callers Callers) []web.Route {
	return []web.Route{
		{Method: http.MethodPost, Path: "/tenants/:tenant_id/tenant-exports/:export_id/link", Phase: 2, System: identity.NotificationSystem,
			Callers: []string{callers.NotificationDispatcher}, Handlers: []gin.HandlerFunc{h.link}},
	}
}

func (h *tenantExportHandlers) parts(c *gin.Context) {
	v, err := h.Exports.Parts(c.Request.Context(), web.Caller(c))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"export_id": v.ExportID, "state": v.State, "manifest_sha256": v.ManifestSHA256, "parts": v.Parts})
}

func (h *tenantExportHandlers) part(c *gin.Context) {
	content, err := h.Exports.Part(c.Request.Context(), web.Caller(c), c.Param("part_name"))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	h.stream(c, content, lifecycle.ChannelInterface)
}

type linkDownloadBody struct {
	Token string `json:"token"`
}

func (h *tenantExportHandlers) byLink(c *gin.Context) {
	exportID, err := uuid.Parse(c.Param("export_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.TenantExportNotFound, ""))
		return
	}
	raw, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var body linkDownloadBody
	if err := web.DecodeJSON(raw, &body); err != nil {
		web.AbortWithError(c, err)
		return
	}
	content, err := h.Exports.ByLink(c.Request.Context(), exportID, c.Param("part_name"), body.Token, c.ClientIP())
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	h.stream(c, content, lifecycle.ChannelEmailedLink)
}

// stream writes the part, honouring Range. A call that serves bytes records its range first (§19.6 export step 9).
func (h *tenantExportHandlers) stream(c *gin.Context, content svclc.PartContent, channel string) {
	defer content.Close()
	// The route gives no ETag and no Last-Modified, so no condition can match. http.ServeContent would still act on the
	// conditional headers and serve other bytes than the ones recorded.
	header := c.Request.Header
	if header.Get("If-Range") != "" {
		header.Del("Range")
	}
	for _, name := range []string{"If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		header.Del(name)
	}
	if start, end, ok := lifecycle.ServedRange(c.GetHeader("Range"), content.Size); ok {
		if err := h.Exports.Downloaded(c.Request.Context(), content, channel, start, end); err != nil {
			web.AbortWithError(c, err)
			return
		}
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", `attachment; filename="`+content.Name+`"`)
	http.ServeContent(c.Writer, c.Request, content.Name, time.Time{}, io.NewSectionReader(content.Content, 0, content.Size))
}

func (h *tenantExportHandlers) link(c *gin.Context) {
	tenantID, errTenant := uuid.Parse(c.Param("tenant_id"))
	exportID, errExport := uuid.Parse(c.Param("export_id"))
	if errTenant != nil || errExport != nil {
		web.AbortWithError(c, errcode.New(errcode.TenantExportNotFound, ""))
		return
	}
	key, err := web.OptionalIdempotencyKey(c, nil)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.Exports.Link(c.Request.Context(), tenantID, exportID, key)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"export_id": v.ExportID, "link": v.Link, "expires_at": v.ExpiresAt.UTC().Format(time.RFC3339Nano), "recipient": v.Recipient})
}
