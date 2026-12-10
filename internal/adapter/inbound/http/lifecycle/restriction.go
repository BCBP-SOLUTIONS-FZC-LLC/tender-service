package lifecycle

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const maxRetainedGrants = 100

type restrictionHandlers struct {
	Restriction *svclc.Restriction
}

func (h *restrictionHandlers) routes() []web.Route {
	path := "/tenders/:tender_id/restriction"
	return []web.Route{
		{Method: http.MethodGet, Path: path, Phase: 1, Handlers: []gin.HandlerFunc{h.state}},
		{Method: http.MethodPut, Path: path, Phase: 1, Handlers: []gin.HandlerFunc{h.restrict}},
	}
}

func (h *restrictionHandlers) state(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	s, err := h.Restriction.State(c.Request.Context(), web.Caller(c), tid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	shared := make([]gin.H, len(s.Shared))
	for i, d := range s.Shared {
		shared[i] = gin.H{"department_id": d.ID, "name": d.Name, "relation": d.Relation}
	}
	holders := make([]gin.H, len(s.Holders))
	for i, ho := range s.Holders {
		holders[i] = gin.H{"step_id": ho.StepID, "stage_id": ho.StageID, "node_key": ho.NodeKey, "user_id": ho.UserID, "has_grant": ho.HasGrant}
	}
	c.JSON(http.StatusOK, gin.H{
		"restricted": s.Restricted, "shared_departments": shared, "open_step_holders": holders, "open_step_holders_complete": s.Complete,
	})
}

func (h *restrictionHandlers) restrict(c *gin.Context) {
	tid, ok := tenderID(c)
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
		RetainedGrants []struct {
			UserID      *uuid.UUID `json:"user_id"`
			AccessLevel *string    `json:"access_level"`
			Reason      *string    `json:"reason"`
			ExpiresAt   *time.Time `json:"expires_at"`
		} `json:"retained_grants"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if len(req.RetainedGrants) > maxRetainedGrants {
		bad = append(bad, &errcode.FieldError{Field: "retained_grants", Message: "holds more than 100 grants"})
	}
	retained := make([]lifecycle.AccessGrant, 0, len(req.RetainedGrants))
	listed := map[uuid.UUID]bool{}
	for _, g := range req.RetainedGrants {
		level := access.LevelNone
		if g.AccessLevel != nil {
			level = access.ParseLevel(*g.AccessLevel)
		}
		if g.UserID == nil || level == access.LevelNone {
			bad = append(bad, &errcode.FieldError{Field: "retained_grants", Message: "each grant needs a user_id and an access_level"})
			break
		}
		if listed[*g.UserID] {
			bad = append(bad, &errcode.FieldError{Field: "retained_grants", Message: "lists user " + g.UserID.String() + " more than once"})
			break
		}
		listed[*g.UserID] = true
		if fe := web.Optional("reason", g.Reason, 500); fe != nil {
			bad = append(bad, fe)
		}
		retained = append(retained, lifecycle.AccessGrant{UserID: *g.UserID, Level: level, Reason: g.Reason, ExpiresAt: g.ExpiresAt})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	res, _, err := h.Restriction.Restrict(c.Request.Context(), web.Caller(c), key, tid, retained)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	grants := make([]gin.H, len(res.Grants))
	for i, o := range res.Grants {
		g := gin.H{"user_id": o.UserID, "status": "granted"}
		if !o.Granted {
			g["status"], g["error_code"] = "failed", o.ErrorCode
		}
		grants[i] = g
	}
	c.JSON(http.StatusOK, gin.H{
		"tender": detailJSON(res.Tender), "grants": grants, "holders_without_grant": res.HoldersWithoutGrant,
		"open_step_holders_complete": res.OpenStepHoldersComplete,
	})
}
