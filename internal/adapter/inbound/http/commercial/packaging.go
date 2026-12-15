package commercial

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

// packageNotFound names the packages of Client Packaging, whose path parameter shares its name with the Package list.
var packageNotFound = map[string]errcode.Code{"tender_id": errcode.TenderNotFound, "package_id": errcode.SubmissionPackageNotFound}

const (
	kindMainOffer    = "main_offer"
	kindRevisedOffer = "revised_offer"
)

type packagingHandlers struct {
	svc *svccomm.Packaging
}

func (h *packagingHandlers) routes() []web.Route {
	rules := "/tenders/:tender_id/packaging-rules"
	base := "/tenders/:tender_id/submission-packages"
	item := base + "/:package_id"
	return []web.Route{
		{Method: http.MethodGet, Path: rules, Phase: 2, Handlers: []gin.HandlerFunc{h.getRules}},
		{Method: http.MethodPut, Path: rules, Phase: 2, Handlers: []gin.HandlerFunc{h.setRules}},
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.request}},
		{Method: http.MethodGet, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodGet, Path: item + "/content", Phase: 2, Handlers: []gin.HandlerFunc{h.download}},
	}
}

func rulesJSON(v svccomm.RulesView) gin.H {
	mech := make([]gin.H, len(v.Mechanics))
	for i, m := range v.Mechanics {
		mech[i] = gin.H{"field_key": m.FieldKey, "value": m.Value, "verification": m.Verification}
	}
	out := gin.H{"rules": nil, "rules_source": v.Source, "submission_mechanics": mech, "record_version": v.RecordVersion}
	if len(v.Rules) > 0 {
		out["rules"] = v.Rules
	}
	if v.Hash != "" {
		out["rules_hash"] = v.Hash
	}
	return out
}

func (h *packagingHandlers) getRules(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	v, err := h.svc.Rules(c.Request.Context(), web.Caller(c), ids[0])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, rulesJSON(v))
}

type rulesBody struct {
	Rules         json.RawMessage `json:"rules"`
	RecordVersion *int64          `json:"record_version"`
}

func (h *packagingHandlers) setRules(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req rulesBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.SetRules(c.Request.Context(), web.Caller(c), ids[0], *req.RecordVersion, req.Rules)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, rulesJSON(v))
}

func packageJSON(p commercial.SubmissionPackage, detail bool) gin.H {
	out := gin.H{
		"id": p.ID, "tender_id": p.TenderID, "kind": p.Kind, "state": p.State, "rules_source": p.RulesSource, "rules_hash": p.RulesHash,
		"artifact_ids": idsOrEmpty(p.ArtifactIDs), "native_file_version_ids": idsOrEmpty(p.NativeFileVersionIDs),
		"created_at": p.CreatedAt, "record_version": p.RecordVersion,
	}
	set := func(key string, v any, ok bool) {
		if ok {
			out[key] = v
		}
	}
	set("envelope", p.Envelope, p.Envelope != nil)
	set("failed_check_count", p.FailedCheckCount, p.FailedCheckCount != nil)
	set("package_hash", p.PackageHash, p.PackageHash != nil)
	set("size_bytes", p.SizeBytes, p.SizeBytes != nil)
	set("failure_reason", p.FailureReason, p.FailureReason != nil)
	set("assembled_at", p.AssembledAt, p.AssembledAt != nil)
	if detail && p.State == commercial.PackageAssembled {
		out["manifest"], out["checks"] = p.Manifest, p.Checks
	}
	return out
}

func idsOrEmpty(ids []uuid.UUID) []uuid.UUID {
	if ids == nil {
		return []uuid.UUID{}
	}
	return ids
}

func (h *packagingHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	cur, err := web.DecodeCursor(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var after *portcomm.PackageCursor
	if cur != nil {
		after = &portcomm.PackageCursor{At: cur.At, ID: cur.ID}
	}
	rows, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(rows))
	for i, p := range rows {
		items[i] = packageJSON(p, false)
	}
	page := gin.H{"items": items}
	if more {
		last := rows[len(rows)-1]
		page["next_cursor"] = web.EncodeCursor(last.CreatedAt, last.ID)
	}
	c.JSON(http.StatusOK, page)
}

type packageBody struct {
	Kind                 *string     `json:"kind"`
	Envelope             *string     `json:"envelope"`
	ArtifactIDs          []uuid.UUID `json:"artifact_ids"`
	NativeFileVersionIDs []uuid.UUID `json:"native_file_version_ids"`
}

func (b packageBody) check() []*errcode.FieldError {
	var bad []*errcode.FieldError
	switch {
	case b.Kind == nil:
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is required"})
	case *b.Kind != kindMainOffer && *b.Kind != kindRevisedOffer:
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "must be main_offer or revised_offer"})
	}
	if b.Envelope != nil && *b.Envelope != "technical" && *b.Envelope != "commercial" {
		bad = append(bad, &errcode.FieldError{Field: "envelope", Message: "must be technical or commercial"})
	}
	if len(b.ArtifactIDs) == 0 {
		bad = append(bad, &errcode.FieldError{Field: "artifact_ids", Message: "must name at least one artifact"})
	}
	return bad
}

func (h *packagingHandlers) request(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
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
	var req packageBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(req.check()...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, _, err := h.svc.Request(c.Request.Context(), web.Caller(c), key, ids[0], svccomm.NewPackage{
		Kind: *req.Kind, Envelope: req.Envelope, ArtifactIDs: req.ArtifactIDs, NativeFileVersionIDs: req.NativeFileVersionIDs,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, packageJSON(p, true))
}

func (h *packagingHandlers) get(c *gin.Context) {
	ids, ok := pathIDsAs(c, packageNotFound, "tender_id", "package_id")
	if !ok {
		return
	}
	p, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, packageJSON(p, true))
}

// byteRange reads a single range of a Range header against the archive size. A header that is not a single byte range is
// ignored, as RFC 9110 allows, and the whole archive is sent.
func byteRange(header string, size int64) (*svccomm.ByteRange, bool) {
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return nil, true
	}
	from, to, ok := strings.Cut(spec, "-")
	if !ok {
		return nil, true
	}
	if from == "" {
		n, err := strconv.ParseInt(to, 10, 64)
		if err != nil || n <= 0 {
			return nil, true
		}
		n = min(n, size)
		return &svccomm.ByteRange{Start: size - n, Length: n}, true
	}
	start, err := strconv.ParseInt(from, 10, 64)
	if err != nil || start < 0 {
		return nil, true
	}
	end := size - 1
	if to != "" {
		if end, err = strconv.ParseInt(to, 10, 64); err != nil || end < start {
			return nil, true
		}
		end = min(end, size-1)
	}
	if start >= size {
		return nil, false
	}
	return &svccomm.ByteRange{Start: start, Length: end - start + 1}, true
}

func (h *packagingHandlers) download(c *gin.Context) {
	ids, ok := pathIDsAs(c, packageNotFound, "tender_id", "package_id")
	if !ok {
		return
	}
	ctx, caller := c.Request.Context(), web.Caller(c)
	meta, err := h.svc.Get(ctx, caller, ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var rng *svccomm.ByteRange
	if header := c.GetHeader("Range"); header != "" && meta.SizeBytes != nil {
		var satisfiable bool
		if rng, satisfiable = byteRange(header, *meta.SizeBytes); !satisfiable {
			c.Header("Content-Range", "bytes */"+strconv.FormatInt(*meta.SizeBytes, 10))
			c.Status(http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}
	d, err := h.svc.Open(ctx, caller, ids[0], ids[1], rng)
	if re := (*svccomm.RangeError)(nil); errors.As(err, &re) {
		c.Header("Content-Range", "bytes */"+strconv.FormatInt(re.Size, 10))
		c.Status(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = d.Body.Close() }()
	c.Header("Content-Disposition", `attachment; filename="`+d.Name+`"`)
	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Length", strconv.FormatInt(d.Length, 10))
	status := http.StatusOK
	if rng != nil {
		status = http.StatusPartialContent
		c.Header("Content-Range", "bytes "+strconv.FormatInt(d.Start, 10)+"-"+strconv.FormatInt(d.Start+d.Length-1, 10)+"/"+strconv.FormatInt(d.Size, 10))
	}
	c.Status(status)
	c.Header("Content-Type", "application/zip")
	_, _ = io.Copy(c.Writer, d.Body)
}
