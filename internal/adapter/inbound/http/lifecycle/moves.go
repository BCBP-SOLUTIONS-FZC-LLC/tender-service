package lifecycle

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func (h *tenderHandlers) moveRoutes() []web.Route {
	post := func(path string, fn gin.HandlerFunc) web.Route {
		return web.Route{Method: http.MethodPost, Path: "/tenders/:tender_id/" + path, Phase: 1, Handlers: []gin.HandlerFunc{fn}}
	}
	return []web.Route{
		post("hold", h.hold),
		post("resume", h.resume),
		post("counterparty-withdrawal", h.withdrawal),
		post("lapse", h.lapse),
		post("contract-execution", h.contractExecution),
	}
}

type moveFn func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error)

func runMove(c *gin.Context, fn moveFn) {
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
	res, err := fn(c, key, tid, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tender": detailJSON(res.Detail), "engine_calls_pending": res.EngineCallsPending})
}

func (h *tenderHandlers) hold(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Reason                *string `json:"reason"`
			AtCounterpartyRequest bool    `json:"at_counterparty_request"`
		}
		if err := web.DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := web.Fields(web.RequiredNonBlank("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.Hold(c.Request.Context(), web.Caller(c), key, tid, svclc.Hold{Reason: *req.Reason, AtCounterpartyRequest: req.AtCounterpartyRequest})
		return res, err
	})
}

func (h *tenderHandlers) resume(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Reason *string `json:"reason"`
		}
		if err := web.DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := web.Fields(web.RequiredNonBlank("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.Resume(c.Request.Context(), web.Caller(c), key, tid, *req.Reason)
		return res, err
	})
}

func (h *tenderHandlers) withdrawal(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Party          *string `json:"party"`
			Reason         *string `json:"reason"`
			ReasonCategory *string `json:"reason_category"`
		}
		if err := web.DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := web.Fields(web.RequiredNonBlank("party", req.Party, 200), web.RequiredNonBlank("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.CounterpartyWithdrawal(c.Request.Context(), web.Caller(c), key, tid,
			svclc.Withdrawal{Party: *req.Party, Reason: *req.Reason, ReasonCategory: req.ReasonCategory})
		return res, err
	})
}

func (h *tenderHandlers) lapse(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Reason         *string `json:"reason"`
			ReasonCategory *string `json:"reason_category"`
		}
		if err := web.DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := web.Fields(web.Optional("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.ConfirmLapse(c.Request.Context(), web.Caller(c), key, tid, svclc.Lapse{Reason: req.Reason, ReasonCategory: req.ReasonCategory})
		return res, err
	})
}

func (h *tenderHandlers) contractExecution(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			ExecutedOn        *string    `json:"executed_on"`
			DocumentVersionID *uuid.UUID `json:"document_version_id"`
			Note              *string    `json:"note"`
		}
		if err := web.DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		var bad []*errcode.FieldError
		if req.ExecutedOn == nil {
			bad = append(bad, &errcode.FieldError{Field: "executed_on", Message: "is required"})
		} else if _, err := time.Parse(time.DateOnly, *req.ExecutedOn); err != nil {
			bad = append(bad, &errcode.FieldError{Field: "executed_on", Message: "is not a date"})
		}
		if err := web.Fields(append(bad, web.Optional("note", req.Note, 2000))...); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.RecordContractExecution(c.Request.Context(), web.Caller(c), key, tid,
			svclc.ContractExecution{ExecutedOn: *req.ExecutedOn, DocumentVersionID: req.DocumentVersionID, Note: req.Note})
		return res, err
	})
}
